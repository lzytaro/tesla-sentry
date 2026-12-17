package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	defaultSnapshotMount = "/mnt/teslacam-snap"
	defaultKeepRecent    = 18              // Latest 18 RecentClips (3 min for 6-camera HW4, ~550 MiB)
	defaultKeepPerEvent  = 18              // Latest 18 clips per Sentry/Saved event (3 min around trigger)
	defaultMaxCacheBytes = 4600 << 20      // ~4.5 GiB cap for internal eMMC snapshot cache
	minDiskFreeReserve   = 2 << 30         // Always preserve at least 2 GiB free on system partition
	defaultSettleAge     = 8 * time.Second // Skip actively-writing clips
)

// GadgetStatus describes the live Linux USB Mass Storage Gadget and snapshot sync state.
type GadgetStatus struct {
	Supported       bool       `json:"supported"`
	Active          bool       `json:"active"`
	GadgetName      string     `json:"gadget_name,omitempty"`
	UDC             string     `json:"udc,omitempty"`
	UDCState        string     `json:"udc_state,omitempty"`
	UDCSpeed        string     `json:"udc_speed,omitempty"`
	BackingDevice   string     `json:"backing_device,omitempty"`
	CacheDir        string     `json:"cache_dir,omitempty"`
	CacheUsedBytes  int64      `json:"cache_used_bytes"`
	CacheLimitBytes int64      `json:"cache_limit_bytes"`
	LastSyncAt      *time.Time `json:"last_sync_at,omitempty"`
	LastSyncCopied  int        `json:"last_sync_copied"`
	LastSyncError   string     `json:"last_sync_error,omitempty"`
	Message         string     `json:"message,omitempty"`
}

// SyncResult summarizes one read-only snapshot sync cycle.
type SyncResult struct {
	CopiedFiles    int   `json:"copied_files"`
	CacheUsedBytes int64 `json:"cache_used_bytes"`
}

// GadgetManager natively manages Linux configfs USB Mass Storage emulation (exposing the TF card
// to Tesla) and zero-disruption read-only snapshot synchronization into StorageRoot.
type GadgetManager struct {
	tf            *TFManager
	storageRoot   string
	snapshotMount string
	gadgetRootDir string
	udcDir        string
	goos          string
	keepRecent    int
	keepPerEvent  int
	maxCacheBytes int64
	settleAge     time.Duration
	rebindDelay   time.Duration
	runCmd        cmdRunnerFunc
	logFn         func(ctx context.Context, level, category, msg string)

	mu             sync.Mutex
	lastSyncAt     *time.Time
	lastSyncCopied int
	lastSyncError  string
	pausedByUser   bool
	stuckUDCCount  int
	lastUDCHealAt  time.Time
}

// NewGadgetManager constructs a USB Gadget & read-only snapshot sync manager.
func NewGadgetManager(tf *TFManager, storageRoot string, logFn func(ctx context.Context, level, category, msg string)) *GadgetManager {
	return &GadgetManager{
		tf:            tf,
		storageRoot:   strings.TrimSpace(storageRoot),
		snapshotMount: defaultSnapshotMount,
		gadgetRootDir: "/sys/kernel/config/usb_gadget",
		udcDir:        "/sys/class/udc",
		goos:          runtime.GOOS,
		keepRecent:    defaultKeepRecent,
		keepPerEvent:  defaultKeepPerEvent,
		maxCacheBytes: defaultMaxCacheBytes,
		settleAge:     defaultSettleAge,
		rebindDelay:   2 * time.Second,
		runCmd:        defaultRunCmd,
		logFn:         logFn,
	}
}

// Status returns current USB Gadget attachment, UDC link speed/state, and snapshot sync stats.
func (g *GadgetManager) Status(ctx context.Context) GadgetStatus {
	st := GadgetStatus{
		CacheDir:        g.storageRoot,
		CacheLimitBytes: g.maxCacheBytes,
	}
	if g.goos != "linux" {
		st.Message = "当前非 Linux 环境，USB 模拟 U 盘仅在 OpenWrt / Linux 网关上可用"
		return st
	}

	udc := g.detectUDC()
	gadgetDir, gadgetName := g.detectGadgetDir()
	st.Supported = udc != "" && gadgetDir != ""
	st.UDC = udc
	st.GadgetName = gadgetName

	if udc != "" {
		st.UDCState = readTrimmed(filepath.Join(g.udcDir, udc, "state"))
		st.UDCSpeed = readTrimmed(filepath.Join(g.udcDir, udc, "current_speed"))
	}

	if gadgetDir != "" {
		lunFile := readTrimmed(filepath.Join(gadgetDir, "functions", "mass_storage.0", "lun.0", "file"))
		linked := g.findMassStorageLink(gadgetDir) != ""
		if linked && lunFile != "" {
			st.Active = true
			st.BackingDevice = lunFile
		}
	}

	g.mu.Lock()
	if g.lastSyncAt != nil {
		t := *g.lastSyncAt
		st.LastSyncAt = &t
	}
	st.LastSyncCopied = g.lastSyncCopied
	st.LastSyncError = g.lastSyncError
	paused := g.pausedByUser
	g.mu.Unlock()

	st.CacheUsedBytes = dirSizeBytes(g.storageRoot)

	switch {
	case !st.Supported:
		st.Message = "未检测到 Linux configfs USB Gadget 或 UDC 控制器"
	case st.Active:
		speedLabel := st.UDCSpeed
		if speedLabel == "" {
			speedLabel = "未连接车机"
		}
		st.Message = fmt.Sprintf("已将 %s 模拟为特斯拉 U 盘（%s）", st.BackingDevice, speedLabel)
	case paused:
		st.Message = "已手动暂停车机 USB 模拟"
	default:
		st.Message = "尚未启用车机 USB 模拟 U 盘，插入 TF 卡后可一键开启"
	}
	return st
}

// EnsureAttachedAuto automatically attaches the first safe removable TF card on boot if
// not paused by user and not already attached.
func (g *GadgetManager) EnsureAttachedAuto(ctx context.Context) (bool, error) {
	if g.goos != "linux" {
		return false, nil
	}
	g.mu.Lock()
	paused := g.pausedByUser
	g.mu.Unlock()
	if paused {
		return false, nil
	}

	st := g.Status(ctx)
	if !st.Supported {
		return false, nil
	}
	if st.Active && st.BackingDevice != "" {
		// Self-heal UDC stuck in half-enumerated state ("default"/"addressed") after boot or USB reset:
		// on UNISOC dwc3, a short disconnect can leave the controller un-enumerated until cleanly rebound.
		g.mu.Lock()
		if st.UDCState == "configured" {
			g.stuckUDCCount = 0
			g.mu.Unlock()
			return true, nil
		}
		if st.UDCState == "default" || st.UDCState == "addressed" {
			g.stuckUDCCount++
			shouldHeal := g.stuckUDCCount >= 2 && (g.lastUDCHealAt.IsZero() || time.Since(g.lastUDCHealAt) >= 2*time.Minute)
			if shouldHeal {
				g.stuckUDCCount = 0
				g.lastUDCHealAt = time.Now()
				_ = g.rebindUDCLocked(ctx, st.UDCState)
			}
		} else {
			g.stuckUDCCount = 0
		}
		g.mu.Unlock()
		return true, nil
	}
	if g.tf == nil {
		return false, nil
	}
	inv := g.tf.Inventory(ctx)
	if len(inv.Disks) == 0 {
		return false, nil
	}
	// Prefer SD/TF card first.
	target := inv.Disks[0].Device
	for _, d := range inv.Disks {
		if strings.HasPrefix(d.Name, "mmcblk") {
			target = d.Device
			break
		}
	}
	if _, err := g.attachWithOptions(ctx, target, false); err != nil {
		return false, err
	}
	return true, nil
}

// Attach exposes a safe removable TF/SD/USB device via Linux configfs mass_storage.0
// alongside existing gadget functions (preserving NCM/ACM/ADB), forcing a clean UDC + LUN
// rebind and block-cache flush so Tesla immediately enumerates any freshly formatted volume.
func (g *GadgetManager) Attach(ctx context.Context, device string) (GadgetStatus, error) {
	return g.attachWithOptions(ctx, device, true)
}

func (g *GadgetManager) attachWithOptions(ctx context.Context, device string, forceRebind bool) (GadgetStatus, error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.goos != "linux" {
		return GadgetStatus{}, errors.New("当前系统不支持 USB Mass Storage Gadget")
	}

	gadgetDir, _ := g.detectGadgetDir()
	if gadgetDir == "" {
		return GadgetStatus{}, errors.New("未找到 /sys/kernel/config/usb_gadget 设备目录")
	}
	udc := g.detectUDC()
	if udc == "" {
		return GadgetStatus{}, errors.New("未检测到可用的 USB Device Controller (UDC)")
	}

	// Validate device strictly against TFManager's safe removable allowlist.
	targetDev := strings.TrimSpace(device)
	if g.tf == nil {
		return GadgetStatus{}, errors.New("TF 卡管理器未初始化")
	}
	inv := g.tf.Inventory(ctx)
	if targetDev == "" && len(inv.Disks) > 0 {
		targetDev = inv.Disks[0].Device
	}
	disk, _, ok := findSafeTarget(inv.Disks, targetDev)
	if !ok {
		return GadgetStatus{}, errors.New("未找到可安全暴露给车机的外置 TF / USB 设备")
	}
	// Always expose whole disk (e.g. /dev/mmcblk1) to Tesla USB host so Tesla sees the MBR partition table.
	exposeDev := disk.Device

	g.pausedByUser = false

	funcDir := filepath.Join(gadgetDir, "functions", "mass_storage.0")
	lunDir := filepath.Join(funcDir, "lun.0")
	// Idempotent check (auto-attach background loop only): skip UDC rebind if already healthy and writable.
	if !forceRebind &&
		g.findMassStorageLink(gadgetDir) != "" &&
		readTrimmed(filepath.Join(lunDir, "file")) == exposeDev &&
		readTrimmed(filepath.Join(lunDir, "ro")) != "1" &&
		readTrimmed(filepath.Join(lunDir, "cdrom")) != "1" {
		return g.statusUnlocked(), nil
	}

	cfgDir := g.detectConfigDir(gadgetDir)
	if cfgDir == "" {
		return GadgetStatus{}, errors.New("未找到 USB Gadget 配置目录 configs/c.1")
	}

	// Ensure Linux isn't holding any direct mount on this block device before exposing to Tesla.
	mounts := parseProcMounts(g.tf.procMountsPath)
	for _, mt := range mounts {
		sameDisk := mt.Device == exposeDev ||
			strings.HasPrefix(mt.Device, exposeDev+"p") ||
			(strings.HasPrefix(disk.Name, "sd") && strings.HasPrefix(mt.Device, exposeDev))
		if sameDisk {
			if out, err := g.runCmd(ctx, "", "umount", mt.MountPoint); err != nil {
				_, err2 := g.runCmd(ctx, "", "umount", "-l", mt.MountPoint)
				if err2 != nil {
					return GadgetStatus{}, fmt.Errorf("卸载本地挂载点 %s 失败：%v %s", mt.MountPoint, err, out)
				}
			}
		}
	}
	_, _ = g.runCmd(ctx, "", "umount", g.snapshotMount)

	if err := os.MkdirAll(lunDir, 0o755); err != nil {
		return GadgetStatus{}, fmt.Errorf("创建 mass_storage.0 失败（内核可能缺少 CONFIG_USB_CONFIGFS_MASS_STORAGE）：%w", err)
	}

	udcPath := filepath.Join(gadgetDir, "UDC")
	currentUDC := readTrimmed(udcPath)
	if currentUDC != "" {
		udc = currentUDC
	}

	// CRITICAL ORDER FOR LINUX f_mass_storage:
	// 1. Unbind UDC and clear lun.0/file FIRST so kernel closes curlun->filp (otherwise writing
	//    ro=0 / cdrom=0 fails silently with -EBUSY if factory firmware booted in virtual CD-ROM mode!).
	_ = os.WriteFile(udcPath, []byte("\n"), 0o644)
	_ = os.WriteFile(filepath.Join(lunDir, "file"), []byte("\n"), 0o644)

	// 2. Flush both partition and whole-disk kernel buffer caches so f_mass_storage never serves
	//    stale pre-format cached sectors from the whole-disk block address_space!
	g.tf.flushDiskCaches(ctx, exposeDev, expectedFirstPartition(exposeDev))

	// 3. Configure writable removable USB disk attributes while lun.0/file is closed.
	_ = os.WriteFile(filepath.Join(lunDir, "cdrom"), []byte("0\n"), 0o644)
	_ = os.WriteFile(filepath.Join(lunDir, "ro"), []byte("0\n"), 0o644)
	_ = os.WriteFile(filepath.Join(lunDir, "removable"), []byte("1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(lunDir, "nofua"), []byte("0\n"), 0o644)
	_ = os.WriteFile(filepath.Join(lunDir, "inquiry_string"), []byte("TeslaCam\n"), 0o644)
	if err := os.WriteFile(filepath.Join(lunDir, "file"), []byte(exposeDev+"\n"), 0o644); err != nil {
		_ = os.WriteFile(udcPath, []byte(udc+"\n"), 0o644)
		return GadgetStatus{}, fmt.Errorf("绑定 LUN 设备 %s 失败：%w", exposeDev, err)
	}

	linkPath := g.findMassStorageLink(gadgetDir)
	if linkPath == "" {
		linkPath = g.nextFunctionLinkPath(cfgDir)
		if err := os.Symlink(funcDir, linkPath); err != nil {
			_ = os.WriteFile(udcPath, []byte(udc+"\n"), 0o644)
			return GadgetStatus{}, fmt.Errorf("关联 mass_storage.0 到配置失败：%w", err)
		}
	}
	delay := g.rebindDelay
	if delay <= 0 {
		delay = 2 * time.Second
	}
	time.Sleep(delay)
	if err := os.WriteFile(udcPath, []byte(udc+"\n"), 0o644); err != nil {
		return GadgetStatus{}, fmt.Errorf("重新绑定 USB 控制器 %s 失败：%w", udc, err)
	}

	if g.logFn != nil {
		g.logFn(ctx, "info", "storage", fmt.Sprintf("已通过 USB Mass Storage Gadget 将 %s 暴露给车机（%s）", exposeDev, udc))
	}
	return g.statusUnlocked(), nil
}

// ClearSnapshotCache removes cached clip copies from storageRoot/TeslaCam after formatting the backing TF card.
func (g *GadgetManager) ClearSnapshotCache() {
	if g.storageRoot == "" {
		return
	}
	for _, sub := range []string{"RecentClips", "SavedClips", "SentryClips"} {
		dir := filepath.Join(g.storageRoot, "TeslaCam", sub)
		_ = os.RemoveAll(dir)
		_ = os.MkdirAll(dir, 0o755)
	}
}

func (g *GadgetManager) rebindUDCLocked(ctx context.Context, prevState string) error {
	gadgetDir, _ := g.detectGadgetDir()
	if gadgetDir == "" {
		return errors.New("gadget dir not found")
	}
	udcPath := filepath.Join(gadgetDir, "UDC")
	udc := readTrimmed(udcPath)
	if udc == "" {
		udc = g.detectUDC()
	}
	if udc == "" {
		return errors.New("udc not found")
	}
	_ = os.WriteFile(udcPath, []byte("\n"), 0o644)
	delay := g.rebindDelay
	if delay <= 0 {
		delay = 2 * time.Second
	}
	time.Sleep(delay)
	if err := os.WriteFile(udcPath, []byte(udc+"\n"), 0o644); err != nil {
		return err
	}
	if g.logFn != nil {
		g.logFn(ctx, "warn", "storage", fmt.Sprintf("检测到车机 USB 处于未完成枚举状态（%s），已自动重连 USB 控制器 %s", prevState, udc))
	}
	return nil
}

// Detach unlinks mass_storage.0 from the USB gadget and rebinds UDC (keeping NCM/ADB intact).
func (g *GadgetManager) Detach(ctx context.Context, userPaused bool) (GadgetStatus, error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if userPaused {
		g.pausedByUser = true
	}
	if g.goos != "linux" {
		return GadgetStatus{}, errors.New("当前系统不支持 USB Mass Storage Gadget")
	}

	gadgetDir, _ := g.detectGadgetDir()
	if gadgetDir == "" {
		return g.statusUnlocked(), nil
	}
	linkPath := g.findMassStorageLink(gadgetDir)
	if linkPath == "" {
		return g.statusUnlocked(), nil
	}

	udcPath := filepath.Join(gadgetDir, "UDC")
	udc := readTrimmed(udcPath)
	if udc == "" {
		udc = g.detectUDC()
	}

	_ = os.WriteFile(udcPath, []byte("\n"), 0o644)
	_ = os.Remove(linkPath)
	_ = os.WriteFile(filepath.Join(gadgetDir, "functions", "mass_storage.0", "lun.0", "file"), []byte("\n"), 0o644)
	time.Sleep(250 * time.Millisecond)
	if udc != "" {
		_ = os.WriteFile(udcPath, []byte(udc+"\n"), 0o644)
	}

	if g.logFn != nil {
		g.logFn(ctx, "info", "storage", "已暂停车机 USB 模拟 U 盘挂载")
	}
	return g.statusUnlocked(), nil
}

// SyncSnapshotOnce briefly mounts the backing TF card strictly read-only at snapshotMount,
// copies settled RecentClips / SentryClips / SavedClips into storageRoot (preserving timestamps
// and enforcing cache limits), and immediately unmounts snapshotMount.
func (g *GadgetManager) SyncSnapshotOnce(ctx context.Context) (SyncResult, error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.goos != "linux" || g.storageRoot == "" {
		return SyncResult{}, nil
	}

	gadgetDir, _ := g.detectGadgetDir()
	if gadgetDir == "" {
		return SyncResult{}, nil
	}
	backingDev := readTrimmed(filepath.Join(gadgetDir, "functions", "mass_storage.0", "lun.0", "file"))
	if backingDev == "" {
		return SyncResult{}, nil
	}

	if err := os.MkdirAll(g.snapshotMount, 0o755); err != nil {
		g.recordSyncLocked(0, err)
		return SyncResult{}, err
	}
	for _, sub := range []string{"RecentClips", "SavedClips", "SentryClips"} {
		if err := os.MkdirAll(filepath.Join(g.storageRoot, "TeslaCam", sub), 0o755); err != nil {
			g.recordSyncLocked(0, err)
			return SyncResult{}, err
		}
	}

	_, _ = g.runCmd(ctx, "", "umount", g.snapshotMount)
	mounted := false
	candidates := []string{backingDev, expectedFirstPartition(backingDev)}
	var lastMountErr error
	for _, cand := range candidates {
		if _, err := os.Stat(cand); err != nil {
			continue
		}
		if out, err := g.runCmd(ctx, "", "mount", "-o", "ro", cand, g.snapshotMount); err == nil {
			mounted = true
			break
		} else {
			lastMountErr = fmt.Errorf("mount %s: %v %s", cand, err, out)
		}
	}
	if !mounted {
		if lastMountErr != nil {
			g.recordSyncLocked(0, lastMountErr)
		}
		return SyncResult{}, lastMountErr
	}
	defer func() {
		_, _ = g.runCmd(context.Background(), "", "umount", g.snapshotMount)
	}()

	copied, err := g.copyFromMountedSnapshot(ctx, g.snapshotMount)
	used := g.pruneCacheLocked()
	g.recordSyncLocked(copied, err)
	return SyncResult{CopiedFiles: copied, CacheUsedBytes: used}, err
}

func (g *GadgetManager) effectiveMaxCacheBytes() int64 {
	limit := g.maxCacheBytes
	if limit <= 0 {
		return 0
	}
	if total, free, err := diskUsage(g.storageRoot); err == nil && total > 4<<30 {
		currentCache := dirSizeBytes(g.storageRoot)
		avail := currentCache + int64(free) - minDiskFreeReserve
		if avail > 512<<20 && avail < limit {
			limit = avail
		}
	}
	return limit
}

func (g *GadgetManager) copyFromMountedSnapshot(ctx context.Context, snapRoot string) (int, error) {
	srcTC := filepath.Join(snapRoot, "TeslaCam")
	if info, err := os.Stat(srcTC); err != nil || !info.IsDir() {
		return 0, nil
	}
	dstTC := filepath.Join(g.storageRoot, "TeslaCam")
	now := time.Now()
	copied := 0
	budget := g.effectiveMaxCacheBytes()
	usedBudget := int64(0)

	type fileEntry struct {
		name    string
		path    string
		size    int64
		modTime time.Time
	}

	// 1. RecentClips: select newest settled .mp4 files within budget, prune stale ones first, then copy missing.
	srcRecent := filepath.Join(srcTC, "RecentClips")
	dstRecent := filepath.Join(dstTC, "RecentClips")
	if entries, err := os.ReadDir(srcRecent); err == nil {
		var mp4s []fileEntry
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".mp4") {
				continue
			}
			info, err := e.Info()
			if err != nil || info.Size() <= 1024 {
				continue
			}
			if g.settleAge > 0 && now.Sub(info.ModTime()) < g.settleAge {
				continue
			}
			mp4s = append(mp4s, fileEntry{
				name:    e.Name(),
				path:    filepath.Join(srcRecent, e.Name()),
				size:    info.Size(),
				modTime: info.ModTime(),
			})
		}
		sort.Slice(mp4s, func(i, j int) bool {
			if !mp4s[i].modTime.Equal(mp4s[j].modTime) {
				return mp4s[i].modTime.After(mp4s[j].modTime)
			}
			return mp4s[i].name > mp4s[j].name
		})
		keepRecent := g.keepRecent
		if keepRecent <= 0 {
			keepRecent = defaultKeepRecent
		}
		if len(mp4s) > keepRecent {
			mp4s = mp4s[:keepRecent]
		}

		var selectedRecent []fileEntry
		keepSet := make(map[string]bool, len(mp4s))
		for _, fe := range mp4s {
			if budget > 0 && usedBudget+fe.size > budget && len(selectedRecent) > 0 {
				break
			}
			selectedRecent = append(selectedRecent, fe)
			keepSet[fe.name] = true
			usedBudget += fe.size
		}

		if existing, err := os.ReadDir(dstRecent); err == nil {
			for _, e := range existing {
				if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".mp4") && !keepSet[e.Name()] {
					_ = os.Remove(filepath.Join(dstRecent, e.Name()))
				}
			}
		}
		for _, fe := range selectedRecent {
			if ctx.Err() != nil {
				return copied, ctx.Err()
			}
			dstPath := filepath.Join(dstRecent, fe.name)
			ok, err := copyIfChangedAtomic(fe.path, dstPath, fe.size, fe.modTime)
			if err == nil && ok {
				copied++
			}
		}
	}

	// 2. SentryClips & SavedClips: plan newest events within cache budget BEFORE copying so we never
	// copy an older folder only to immediately prune it (eliminates cache thrashing & playback 404s).
	keepPerEvent := g.keepPerEvent
	if keepPerEvent <= 0 {
		keepPerEvent = defaultKeepPerEvent
	}

	type eventCandidate struct {
		sub   string
		name  string
		files []fileEntry
		bytes int64
	}
	var candidates []eventCandidate

	for _, sub := range []string{"SentryClips", "SavedClips"} {
		srcSub := filepath.Join(srcTC, sub)
		evEntries, err := os.ReadDir(srcSub)
		if err != nil {
			continue
		}
		for _, ev := range evEntries {
			if !ev.IsDir() {
				continue
			}
			srcEvDir := filepath.Join(srcSub, ev.Name())
			files, err := os.ReadDir(srcEvDir)
			if err != nil {
				continue
			}
			var metaFiles []fileEntry
			var mp4Files []fileEntry
			for _, f := range files {
				if f.IsDir() {
					continue
				}
				lower := strings.ToLower(f.Name())
				if !strings.HasSuffix(lower, ".mp4") && lower != "event.json" && lower != "thumb.png" {
					continue
				}
				info, err := f.Info()
				if err != nil || info.Size() <= 0 {
					continue
				}
				fe := fileEntry{
					name:    f.Name(),
					path:    filepath.Join(srcEvDir, f.Name()),
					size:    info.Size(),
					modTime: info.ModTime(),
				}
				if strings.HasSuffix(lower, ".mp4") {
					if g.settleAge > 0 && now.Sub(info.ModTime()) < g.settleAge {
						continue
					}
					mp4Files = append(mp4Files, fe)
				} else {
					metaFiles = append(metaFiles, fe)
				}
			}
			if len(mp4Files) == 0 && len(metaFiles) == 0 {
				continue
			}
			// Keep newest trigger-window clips (Tesla places the trigger near the end of the 10-min folder).
			sort.Slice(mp4Files, func(i, j int) bool {
				return mp4Files[i].name > mp4Files[j].name
			})
			if len(mp4Files) > keepPerEvent {
				mp4Files = mp4Files[:keepPerEvent]
			}
			allFiles := append(metaFiles, mp4Files...)
			var totalBytes int64
			for _, fe := range allFiles {
				totalBytes += fe.size
			}
			candidates = append(candidates, eventCandidate{
				sub:   sub,
				name:  ev.Name(),
				files: allFiles,
				bytes: totalBytes,
			})
		}
	}

	// Sort newest events first; break ties by prioritizing SentryClips over SavedClips.
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].name != candidates[j].name {
			return candidates[i].name > candidates[j].name
		}
		return candidates[i].sub == "SentryClips" && candidates[j].sub != "SentryClips"
	})
	if len(candidates) > 20 {
		candidates = candidates[:20]
	}

	selectedBySub := map[string]map[string]map[string]bool{
		"SentryClips": {},
		"SavedClips":  {},
	}
	var selectedEvents []eventCandidate
	for _, cand := range candidates {
		if budget > 0 && usedBudget+cand.bytes > budget {
			continue
		}
		usedBudget += cand.bytes
		selectedEvents = append(selectedEvents, cand)
		fset := make(map[string]bool, len(cand.files))
		for _, fe := range cand.files {
			fset[fe.name] = true
		}
		selectedBySub[cand.sub][cand.name] = fset
	}

	// Prune stale event directories & out-of-window clips FIRST so disk space is freed before copying.
	for _, sub := range []string{"SentryClips", "SavedClips"} {
		dstSub := filepath.Join(dstTC, sub)
		existingDirs, err := os.ReadDir(dstSub)
		if err != nil {
			continue
		}
		for _, ed := range existingDirs {
			if !ed.IsDir() {
				continue
			}
			keepFiles, ok := selectedBySub[sub][ed.Name()]
			evDirPath := filepath.Join(dstSub, ed.Name())
			if !ok {
				_ = os.RemoveAll(evDirPath)
				continue
			}
			if subFiles, err := os.ReadDir(evDirPath); err == nil {
				for _, sf := range subFiles {
					if !sf.IsDir() && !keepFiles[sf.Name()] {
						_ = os.Remove(filepath.Join(evDirPath, sf.Name()))
					}
				}
			}
		}
	}

	// Copy selected event files (already-cached files with identical size are skipped instantly).
	for _, ev := range selectedEvents {
		if ctx.Err() != nil {
			return copied, ctx.Err()
		}
		dstEvDir := filepath.Join(dstTC, ev.sub, ev.name)
		_ = os.MkdirAll(dstEvDir, 0o755)
		for _, fe := range ev.files {
			if ctx.Err() != nil {
				return copied, ctx.Err()
			}
			ok, err := copyIfChangedAtomic(fe.path, filepath.Join(dstEvDir, fe.name), fe.size, fe.modTime)
			if err == nil && ok {
				copied++
			}
		}
	}

	return copied, nil
}

func copyIfChangedAtomic(src, dst string, srcSize int64, srcMod time.Time) (bool, error) {
	isMP4 := strings.HasSuffix(strings.ToLower(dst), ".mp4")
	if info, err := os.Stat(dst); err == nil && info.Size() == srcSize {
		if !isMP4 || IsFastStart(dst) {
			return false, nil
		}
	}

	tmp := dst + ".tmp"
	var copyErr error
	if isMP4 {
		copyErr = CopyMP4FastStart(src, tmp)
	} else {
		in, err := os.Open(src)
		if err != nil {
			return false, err
		}
		copyErr = copyPlain(in, tmp)
		_ = in.Close()
	}
	if copyErr != nil {
		_ = os.Remove(tmp)
		return false, copyErr
	}
	_ = os.Chtimes(tmp, srcMod, srcMod)
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return false, err
	}
	return true, nil
}

func (g *GadgetManager) pruneCacheLocked() int64 {
	used := dirSizeBytes(g.storageRoot)
	limit := g.effectiveMaxCacheBytes()
	if limit <= 0 || used <= limit {
		return used
	}
	// Prune oldest SavedClips first, then oldest SentryClips.
	for _, sub := range []string{"SavedClips", "SentryClips"} {
		subDir := filepath.Join(g.storageRoot, "TeslaCam", sub)
		entries, err := os.ReadDir(subDir)
		if err != nil {
			continue
		}
		sort.Slice(entries, func(i, j int) bool {
			return entries[i].Name() < entries[j].Name() // oldest first
		})
		for _, e := range entries {
			if used <= limit {
				return used
			}
			if !e.IsDir() {
				continue
			}
			_ = os.RemoveAll(filepath.Join(subDir, e.Name()))
			used = dirSizeBytes(g.storageRoot)
		}
	}
	return used
}

func (g *GadgetManager) recordSyncLocked(copied int, err error) {
	now := time.Now().UTC()
	g.lastSyncAt = &now
	g.lastSyncCopied = copied
	if err != nil {
		g.lastSyncError = err.Error()
	} else {
		g.lastSyncError = ""
	}
}

func (g *GadgetManager) statusUnlocked() GadgetStatus {
	udc := g.detectUDC()
	gadgetDir, gadgetName := g.detectGadgetDir()
	st := GadgetStatus{
		Supported:       g.goos == "linux" && udc != "" && gadgetDir != "",
		GadgetName:      gadgetName,
		UDC:             udc,
		CacheDir:        g.storageRoot,
		CacheLimitBytes: g.maxCacheBytes,
		CacheUsedBytes:  dirSizeBytes(g.storageRoot),
		LastSyncCopied:  g.lastSyncCopied,
		LastSyncError:   g.lastSyncError,
	}
	if udc != "" {
		st.UDCState = readTrimmed(filepath.Join(g.udcDir, udc, "state"))
		st.UDCSpeed = readTrimmed(filepath.Join(g.udcDir, udc, "current_speed"))
	}
	if gadgetDir != "" {
		lunFile := readTrimmed(filepath.Join(gadgetDir, "functions", "mass_storage.0", "lun.0", "file"))
		if g.findMassStorageLink(gadgetDir) != "" && lunFile != "" {
			st.Active = true
			st.BackingDevice = lunFile
		}
	}
	if g.lastSyncAt != nil {
		t := *g.lastSyncAt
		st.LastSyncAt = &t
	}
	return st
}

func (g *GadgetManager) detectUDC() string {
	entries, err := os.ReadDir(g.udcDir)
	if err != nil || len(entries) == 0 {
		return ""
	}
	// Prefer a UDC that is currently configured/connected (e.g. 25100000.dwc3 over idle musb).
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	for _, n := range names {
		st := readTrimmed(filepath.Join(g.udcDir, n, "state"))
		if st == "configured" || st == "addressed" {
			return n
		}
	}
	for _, n := range names {
		if strings.Contains(n, "dwc3") {
			return n
		}
	}
	return names[0]
}

func (g *GadgetManager) detectGadgetDir() (string, string) {
	entries, err := os.ReadDir(g.gadgetRootDir)
	if err != nil || len(entries) == 0 {
		return "", ""
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	if len(names) == 0 {
		return "", ""
	}
	sort.Strings(names)
	// Prefer the gadget currently bound to a UDC (e.g. "linux" on MU300/F50).
	for _, n := range names {
		p := filepath.Join(g.gadgetRootDir, n)
		if readTrimmed(filepath.Join(p, "UDC")) != "" {
			return p, n
		}
	}
	return filepath.Join(g.gadgetRootDir, names[0]), names[0]
}

func (g *GadgetManager) detectConfigDir(gadgetDir string) string {
	c1 := filepath.Join(gadgetDir, "configs", "c.1")
	if info, err := os.Stat(c1); err == nil && info.IsDir() {
		return c1
	}
	entries, err := os.ReadDir(filepath.Join(gadgetDir, "configs"))
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if e.IsDir() {
			return filepath.Join(gadgetDir, "configs", e.Name())
		}
	}
	return ""
}

func (g *GadgetManager) findMassStorageLink(gadgetDir string) string {
	cfgDir := g.detectConfigDir(gadgetDir)
	if cfgDir == "" {
		return ""
	}
	entries, err := os.ReadDir(cfgDir)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		p := filepath.Join(cfgDir, e.Name())
		target, err := os.Readlink(p)
		if err == nil && strings.Contains(target, "mass_storage.0") {
			return p
		}
	}
	return ""
}

func (g *GadgetManager) nextFunctionLinkPath(cfgDir string) string {
	for i := 1; i <= 16; i++ {
		cand := filepath.Join(cfgDir, fmt.Sprintf("f%d", i))
		if _, err := os.Lstat(cand); errors.Is(err, os.ErrNotExist) {
			return cand
		}
	}
	return filepath.Join(cfgDir, "mass_storage.0")
}

func dirSizeBytes(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}
