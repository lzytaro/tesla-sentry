package storage

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

var validVolumeLabelRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,11}$`)

// TFPartitionInfo describes a partition on a removable TF/SD/USB block device.
type TFPartitionInfo struct {
	Device     string `json:"device"`
	SizeBytes  uint64 `json:"size_bytes"`
	FSType     string `json:"fs_type,omitempty"`
	MountPoint string `json:"mount_point,omitempty"`
}

// TFDiskInfo describes one detected safe removable TF/SD or USB disk.
type TFDiskInfo struct {
	Device          string            `json:"device"`
	Name            string            `json:"name"`
	Kind            string            `json:"kind"`
	Model           string            `json:"model,omitempty"`
	SizeBytes       uint64            `json:"size_bytes"`
	Partitions      []TFPartitionInfo `json:"partitions"`
	TargetPartition string            `json:"target_partition"`
	MountedAt       string            `json:"mounted_at,omitempty"`
	FSType          string            `json:"fs_type,omitempty"`
	HasTeslaCam     bool              `json:"has_teslacam"`
	InUseByGadget   bool              `json:"in_use_by_gadget"`
	gadgetLUNPath   string
}

// TFInventory reports removable storage disks and formatting capability on the host.
type TFInventory struct {
	Supported   bool            `json:"supported"`
	StorageRoot string          `json:"storage_root"`
	RootMounted bool            `json:"root_mounted"`
	AvailableFS []string        `json:"available_fs"`
	Tools       map[string]bool `json:"tools"`
	Disks       []TFDiskInfo    `json:"disks"`
	Hint        string          `json:"hint,omitempty"`
}

// FormatRequest defines parameters for safely formatting a removable TF card for TeslaCam.
type FormatRequest struct {
	Device         string `json:"device"`
	FSType         string `json:"fs_type"`
	Label          string `json:"label"`
	Confirm        string `json:"confirm"`
	SkipFinalMount bool   `json:"skip_final_mount,omitempty"`
}

// FormatResult summarizes a completed TF card format + TeslaCam initialization.
type FormatResult struct {
	OK        bool     `json:"ok"`
	Device    string   `json:"device"`
	Partition string   `json:"partition"`
	FSType    string   `json:"fs_type"`
	Label     string   `json:"label"`
	MountedAt string   `json:"mounted_at"`
	Steps     []string `json:"steps"`
}

// MountRequest mounts an existing removable TF card read-only at StorageRoot.
type MountRequest struct {
	Device string `json:"device"`
}

// MountResult summarizes mounting a TF card partition to StorageRoot.
type MountResult struct {
	OK          bool   `json:"ok"`
	Device      string `json:"device"`
	Partition   string `json:"partition"`
	MountedAt   string `json:"mounted_at"`
	HasTeslaCam bool   `json:"has_teslacam"`
	Message     string `json:"message"`
}

type mountEntry struct {
	Device     string
	MountPoint string
	FSType     string
}

type cmdRunnerFunc func(ctx context.Context, stdin string, name string, args ...string) (string, error)

// TFManager safely enumerates, mounts, and formats removable TF/SD/USB disks while
// strictly protecting internal eMMC and root/system disks.
type TFManager struct {
	storageRoot    string
	dataDir        string
	sysBlockDir    string
	devDir         string
	procMountsPath string
	gadgetLUNGlob  string
	goos           string
	lookPath       func(string) (string, error)
	runCmd         cmdRunnerFunc
	logFn          func(ctx context.Context, level, category, msg string)

	mu sync.Mutex
}

// NewTFManager constructs a TFManager for the gateway's storage root.
func NewTFManager(storageRoot, dataDir string, logFn func(ctx context.Context, level, category, msg string)) *TFManager {
	return &TFManager{
		storageRoot:    strings.TrimSpace(storageRoot),
		dataDir:        strings.TrimSpace(dataDir),
		sysBlockDir:    "/sys/block",
		devDir:         "/dev",
		procMountsPath: "/proc/mounts",
		gadgetLUNGlob:  "/sys/kernel/config/usb_gadget/*/functions/mass_storage*/lun.*/file",
		goos:           runtime.GOOS,
		lookPath:       exec.LookPath,
		runCmd:         defaultRunCmd,
		logFn:          logFn,
	}
}

func (m *TFManager) devPrefix() string {
	if strings.TrimSpace(m.devDir) == "" {
		return "/dev"
	}
	return filepath.Clean(m.devDir)
}

func defaultRunCmd(ctx context.Context, stdin string, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return strings.TrimSpace(out.String()), err
}

// isPathMounted reports whether targetPath appears as a mount point in /proc/mounts.
func isPathMounted(targetPath string) bool {
	if runtime.GOOS != "linux" {
		return false
	}
	mounts := parseProcMounts("/proc/mounts")
	return isMountedInList(targetPath, mounts)
}

func isMountedInList(targetPath string, mounts []mountEntry) bool {
	cleanTarget := filepath.Clean(strings.TrimSpace(targetPath))
	if cleanTarget == "" || cleanTarget == "." {
		return false
	}
	for _, m := range mounts {
		if filepath.Clean(m.MountPoint) == cleanTarget {
			return true
		}
	}
	return false
}

func parseProcMounts(path string) []mountEntry {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	var out []mountEntry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 3 {
			continue
		}
		out = append(out, mountEntry{
			Device:     unescapeMountField(fields[0]),
			MountPoint: unescapeMountField(fields[1]),
			FSType:     fields[2],
		})
	}
	return out
}

func unescapeMountField(s string) string {
	return strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`).Replace(s)
}

// Inventory lists safely removable TF/SD/USB disks and available formatting tools.
func (m *TFManager) Inventory(ctx context.Context) TFInventory {
	inv := TFInventory{
		Supported:   m.goos == "linux",
		StorageRoot: m.storageRoot,
		AvailableFS: []string{},
		Tools:       map[string]bool{},
		Disks:       []TFDiskInfo{},
	}
	if m.goos != "linux" {
		inv.Hint = "当前运行在非 Linux 环境（本地开发模式），TF 卡硬件管理仅在 OpenWrt / Linux 网关上启用。"
		return inv
	}

	mounts := parseProcMounts(m.procMountsPath)
	inv.RootMounted = isMountedInList(m.storageRoot, mounts)

	_, hasMkfsVfat := m.findTool("mkfs.vfat", "mkfs.fat")
	_, hasMkfsExfat := m.findTool("mkfs.exfat", "mkexfatfs")
	_, hasSfdisk := m.findTool("sfdisk")
	_, hasFdisk := m.findTool("fdisk")
	_, hasMount := m.findTool("mount")

	inv.Tools["mkfs_vfat"] = hasMkfsVfat
	inv.Tools["mkfs_exfat"] = hasMkfsExfat
	inv.Tools["sfdisk"] = hasSfdisk
	inv.Tools["fdisk"] = hasFdisk
	inv.Tools["mount"] = hasMount

	if hasMkfsVfat {
		inv.AvailableFS = append(inv.AvailableFS, "vfat")
	}
	if hasMkfsExfat {
		inv.AvailableFS = append(inv.AvailableFS, "exfat")
	}

	disks := m.listRemovableDisks(mounts)
	inv.Disks = disks

	if len(disks) == 0 {
		inv.Hint = "未检测到外置 TF / SD 卡或 USB 存储设备。请确认内存卡已完全插紧，或在车机端检查读卡器状态。"
	} else if len(inv.AvailableFS) == 0 {
		inv.Hint = "系统缺少格式化工具（mkfs.vfat / mkfs.exfat），请在 OpenWrt 中安装：opkg update && opkg install dosfstools exfat-mkfs kmod-fs-vfat kmod-fs-exfat"
	}
	return inv
}

func (m *TFManager) findTool(names ...string) (string, bool) {
	for _, n := range names {
		if p, err := m.lookPath(n); err == nil && p != "" {
			return p, true
		}
	}
	return "", false
}

func (m *TFManager) listRemovableDisks(mounts []mountEntry) []TFDiskInfo {
	entries, err := os.ReadDir(m.sysBlockDir)
	if err != nil {
		return []TFDiskInfo{}
	}

	protected := m.protectedBlockDisks(mounts)
	gadgetLUNs := m.readGadgetLUNs()

	var disks []TFDiskInfo
	for _, ent := range entries {
		name := ent.Name()
		if !isCandidateDiskName(name) {
			continue
		}
		if protected[name] {
			continue
		}

		sysPath := filepath.Join(m.sysBlockDir, name)
		sizeBytes := readSectorsBytes(filepath.Join(sysPath, "size"))
		if sizeBytes == 0 {
			continue
		}

		kind := ""
		model := ""
		if strings.HasPrefix(name, "mmcblk") {
			// CRITICAL: Protect internal eMMC! External TF/microSD cards report type "SD" (or "SDIO"),
			// while soldered internal eMMC flash reports "MMC".
			devType := strings.ToUpper(readTrimmed(filepath.Join(sysPath, "device", "type")))
			if devType == "" || devType == "MMC" {
				continue
			}
			kind = "TF / SD 卡"
			model = readTrimmed(filepath.Join(sysPath, "device", "name"))
		} else if strings.HasPrefix(name, "sd") {
			removable := readTrimmed(filepath.Join(sysPath, "removable"))
			if removable != "1" {
				continue
			}
			kind = "USB 存储设备"
			vendor := readTrimmed(filepath.Join(sysPath, "device", "vendor"))
			mod := readTrimmed(filepath.Join(sysPath, "device", "model"))
			model = strings.TrimSpace(vendor + " " + mod)
		}

		devPath := filepath.Join(m.devPrefix(), name)
		parts := m.discoverPartitions(sysPath, name, mounts)

		targetPart := devPath
		if len(parts) > 0 {
			targetPart = parts[0].Device
		}

		mountedAt := ""
		fsType := ""
		// Prefer mountpoint matching storageRoot if present.
		for _, mt := range mounts {
			if mt.Device == devPath || strings.HasPrefix(mt.Device, devPath+"p") || (strings.HasPrefix(name, "sd") && strings.HasPrefix(mt.Device, devPath)) {
				if filepath.Clean(mt.MountPoint) == filepath.Clean(m.storageRoot) {
					mountedAt = mt.MountPoint
					fsType = mt.FSType
					targetPart = mt.Device
					break
				}
				if mountedAt == "" {
					mountedAt = mt.MountPoint
					fsType = mt.FSType
					targetPart = mt.Device
				}
			}
		}

		hasTeslaCam := false
		if mountedAt != "" {
			if info, err := os.Stat(filepath.Join(mountedAt, "TeslaCam")); err == nil && info.IsDir() {
				hasTeslaCam = true
			}
		}

		inGadget := false
		lunPath := ""
		for lp, backing := range gadgetLUNs {
			if backing == devPath || strings.HasPrefix(backing, devPath+"p") || (strings.HasPrefix(name, "sd") && strings.HasPrefix(backing, devPath)) {
				inGadget = true
				lunPath = lp
				break
			}
		}

		disks = append(disks, TFDiskInfo{
			Device:          devPath,
			Name:            name,
			Kind:            kind,
			Model:           model,
			SizeBytes:       sizeBytes,
			Partitions:      parts,
			TargetPartition: targetPart,
			MountedAt:       mountedAt,
			FSType:          fsType,
			HasTeslaCam:     hasTeslaCam,
			InUseByGadget:   inGadget,
			gadgetLUNPath:   lunPath,
		})
	}

	sort.Slice(disks, func(i, j int) bool {
		return disks[i].Name < disks[j].Name
	})
	return disks
}

func isCandidateDiskName(name string) bool {
	if strings.HasPrefix(name, "mmcblk") {
		if strings.Contains(name, "boot") || strings.Contains(name, "rpmb") {
			return false
		}
		// Must be whole disk (mmcblk0, mmcblk1), not a partition (mmcblk1p1)
		return !strings.Contains(name, "p")
	}
	if strings.HasPrefix(name, "sd") {
		// Whole disk sda, sdb... (no trailing digits)
		rest := strings.TrimPrefix(name, "sd")
		if rest == "" {
			return false
		}
		for _, r := range rest {
			if r < 'a' || r > 'z' {
				return false
			}
		}
		return true
	}
	return false
}

func (m *TFManager) protectedBlockDisks(mounts []mountEntry) map[string]bool {
	protected := map[string]bool{}
	criticalPrefixes := []string{"/", "/rom", "/overlay", "/boot", "/etc", "/usr", "/mnt/mu300-disk"}
	if m.dataDir != "" {
		criticalPrefixes = append(criticalPrefixes, filepath.Clean(m.dataDir))
	}

	markDevice := func(dev string) {
		base := baseDiskName(dev)
		if base != "" {
			protected[base] = true
		}
	}

	isCriticalMount := func(mp string) bool {
		cleanMP := filepath.Clean(mp)
		for _, p := range criticalPrefixes {
			cp := filepath.Clean(p)
			if cleanMP == cp {
				return true
			}
			// If a critical path (e.g. /etc/tesla-sentry/data) resides inside this mount (and mount != /)
			if cp != "/" && cleanMP != "/" && strings.HasPrefix(cp, cleanMP+"/") {
				return true
			}
		}
		return false
	}

	for _, mt := range mounts {
		if !isCriticalMount(mt.MountPoint) {
			continue
		}
		if strings.HasPrefix(mt.Device, "/dev/loop") {
			loopName := filepath.Base(mt.Device)
			backing := readTrimmed(filepath.Join(m.sysBlockDir, loopName, "loop", "backing_file"))
			if backing != "" {
				// Find which mount hosts backing_file and protect its underlying disk.
				bestMP := ""
				bestDev := ""
				for _, cand := range mounts {
					if !strings.HasPrefix(cand.Device, "/dev/") || strings.HasPrefix(cand.Device, "/dev/loop") {
						continue
					}
					cmp := filepath.Clean(cand.MountPoint)
					if backing == cmp || strings.HasPrefix(backing, strings.TrimRight(cmp, "/")+"/") {
						if len(cmp) > len(bestMP) {
							bestMP = cmp
							bestDev = cand.Device
						}
					}
				}
				if bestDev != "" {
					markDevice(bestDev)
				}
			}
			continue
		}
		if strings.HasPrefix(mt.Device, "/dev/") {
			markDevice(mt.Device)
		}
	}
	return protected
}

func baseDiskName(devPath string) string {
	name := filepath.Base(strings.TrimSpace(devPath))
	if strings.HasPrefix(name, "mmcblk") {
		if idx := strings.Index(name, "p"); idx > 0 {
			return name[:idx]
		}
		return name
	}
	if strings.HasPrefix(name, "sd") || strings.HasPrefix(name, "vd") || strings.HasPrefix(name, "hd") {
		return strings.TrimRight(name, "0123456789")
	}
	return ""
}

func (m *TFManager) discoverPartitions(sysDiskPath, diskName string, mounts []mountEntry) []TFPartitionInfo {
	entries, err := os.ReadDir(sysDiskPath)
	if err != nil {
		return []TFPartitionInfo{}
	}
	var parts []TFPartitionInfo
	for _, ent := range entries {
		pname := ent.Name()
		if !strings.HasPrefix(pname, diskName) || pname == diskName {
			continue
		}
		if strings.Contains(pname, "boot") || strings.Contains(pname, "rpmb") {
			continue
		}
		pSize := readSectorsBytes(filepath.Join(sysDiskPath, pname, "size"))
		pDev := filepath.Join(m.devPrefix(), pname)
		info := TFPartitionInfo{
			Device:    pDev,
			SizeBytes: pSize,
		}
		for _, mt := range mounts {
			if mt.Device == pDev {
				info.FSType = mt.FSType
				info.MountPoint = mt.MountPoint
				break
			}
		}
		parts = append(parts, info)
	}
	sort.Slice(parts, func(i, j int) bool {
		return parts[i].Device < parts[j].Device
	})
	return parts
}

func (m *TFManager) readGadgetLUNs() map[string]string {
	out := map[string]string{}
	if m.gadgetLUNGlob == "" {
		return out
	}
	matches, err := filepath.Glob(m.gadgetLUNGlob)
	if err != nil {
		return out
	}
	for _, p := range matches {
		if val := readTrimmed(p); val != "" {
			out[p] = val
		}
	}
	return out
}

func readTrimmed(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func readSectorsBytes(path string) uint64 {
	s := readTrimmed(path)
	if s == "" {
		return 0
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0
	}
	return n * 512
}

// MountReadOnly mounts a detected removable TF card partition read-only onto storageRoot.
func (m *TFManager) MountReadOnly(ctx context.Context, req MountRequest) (MountResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.goos != "linux" {
		return MountResult{}, errors.New("当前系统不支持 Linux 磁盘挂载")
	}
	if m.storageRoot == "" {
		return MountResult{}, errors.New("未配置存储挂载目录 storage_root")
	}

	mounts := parseProcMounts(m.procMountsPath)
	disks := m.listRemovableDisks(mounts)
	disk, targetPart, ok := findSafeTarget(disks, strings.TrimSpace(req.Device))
	if !ok {
		return MountResult{}, errors.New("未找到可安全操作的 TF / USB 设备，已拒绝操作以保护系统盘")
	}

	if err := os.MkdirAll(m.storageRoot, 0o755); err != nil {
		return MountResult{}, fmt.Errorf("创建挂载目录失败：%w", err)
	}

	// Unmount storageRoot first if already mounted on something else.
	if isMountedInList(m.storageRoot, mounts) {
		if out, err := m.runCmd(ctx, "", "umount", m.storageRoot); err != nil {
			return MountResult{}, fmt.Errorf("卸载原有挂载失败：%v（%s）", err, out)
		}
	}

	if out, err := m.runCmd(ctx, "", "mount", "-o", "ro", targetPart, m.storageRoot); err != nil {
		return MountResult{}, fmt.Errorf("只读挂载 %s 失败（可能尚未格式化为 FAT32/exFAT）：%v %s", targetPart, err, out)
	}

	hasTC := false
	if info, err := os.Stat(filepath.Join(m.storageRoot, "TeslaCam")); err == nil && info.IsDir() {
		hasTC = true
	}

	msg := fmt.Sprintf("已只读挂载 %s 到 %s", targetPart, m.storageRoot)
	if !hasTC {
		msg += "（未发现 TeslaCam 目录，可执行格式化初始化）"
	}
	if m.logFn != nil {
		m.logFn(ctx, "info", "storage", msg)
	}
	return MountResult{
		OK:          true,
		Device:      disk.Device,
		Partition:   targetPart,
		MountedAt:   m.storageRoot,
		HasTeslaCam: hasTC,
		Message:     msg,
	}, nil
}

// Format safely wipes, formats (FAT32/exFAT), initializes TeslaCam directories,
// and mounts the removable TF card read-only onto storageRoot.
func (m *TFManager) Format(ctx context.Context, req FormatRequest) (FormatResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.goos != "linux" {
		return FormatResult{}, errors.New("当前系统不支持格式化 TF 卡（仅 OpenWrt / Linux 可用）")
	}
	if strings.TrimSpace(req.Confirm) != "FORMAT" {
		return FormatResult{}, errors.New("二次确认口令无效，请输入 FORMAT 以确认格式化")
	}

	label := strings.ToUpper(strings.TrimSpace(req.Label))
	if label == "" {
		label = "TESLADRIVE"
	}
	if !validVolumeLabelRe.MatchString(label) {
		return FormatResult{}, errors.New("卷标仅支持 1~11 位字母、数字、下划线或短横线")
	}

	fsType := strings.ToLower(strings.TrimSpace(req.FSType))
	if fsType == "" || fsType == "fat32" {
		fsType = "vfat"
	}
	if fsType != "vfat" && fsType != "exfat" {
		return FormatResult{}, errors.New("文件系统仅支持 vfat (FAT32) 或 exfat (exFAT)")
	}

	var mkfsBin string
	var mkfsCandidates func(part string, diskBytes uint64) [][]string
	if fsType == "exfat" {
		if p, ok := m.findTool("mkfs.exfat"); ok {
			mkfsBin = p
			// Support both exfatprogs (-L / -n) and OpenWrt exfat-utils (-n only).
			mkfsCandidates = func(part string, _ uint64) [][]string {
				return [][]string{
					{"-L", label, part},
					{"-n", label, part},
				}
			}
		} else if p, ok := m.findTool("mkexfatfs"); ok {
			mkfsBin = p
			mkfsCandidates = func(part string, _ uint64) [][]string {
				return [][]string{{"-n", label, part}}
			}
		} else {
			return FormatResult{}, errors.New("缺少 exFAT 格式化工具，请在 F50 安装：opkg update && opkg install exfat-mkfs kmod-fs-exfat")
		}
	} else {
		if p, ok := m.findTool("mkfs.vfat", "mkfs.fat"); ok {
			mkfsBin = p
			mkfsCandidates = func(part string, diskBytes uint64) [][]string {
				// Use 32 KiB clusters (-s 64 -S 512) on >32GB (64GB+) cards for fast, standard Tesla MCU mounting,
				// with automatic fallbacks for smaller cards or minimal BusyBox mkfs.vfat applets.
				if diskBytes > 34_000_000_000 {
					return [][]string{
						{"-F", "32", "-s", "64", "-S", "512", "-n", label, part},
						{"-F", "32", "-n", label, part},
						{"-n", label, part},
					}
				}
				return [][]string{
					{"-F", "32", "-n", label, part},
					{"-n", label, part},
				}
			}
		} else {
			return FormatResult{}, errors.New("缺少 FAT32 格式化工具，请在 F50 安装：opkg update && opkg install dosfstools kmod-fs-vfat")
		}
	}

	mounts := parseProcMounts(m.procMountsPath)
	disks := m.listRemovableDisks(mounts)
	disk, _, ok := findSafeTarget(disks, strings.TrimSpace(req.Device))
	if !ok {
		return FormatResult{}, errors.New("未找到可安全格式化的外置 TF / USB 设备，已拒绝操作以保护系统盘")
	}

	var steps []string
	addStep := func(s string) {
		steps = append(steps, s)
	}

	// Step 1: Detach USB gadget LUN if pointing to this disk.
	if disk.InUseByGadget && disk.gadgetLUNPath != "" {
		if err := os.WriteFile(disk.gadgetLUNPath, []byte("\n"), 0o644); err != nil {
			return FormatResult{}, fmt.Errorf("分离 USB Gadget LUN 失败：%w", err)
		}
		_, _ = m.runCmd(ctx, "", "sync")
		addStep("已暂时分离车机 USB Gadget 挂载")
	}

	// Step 2: Unmount all mounted partitions belonging to this disk (and storageRoot if needed).
	unmountedAny := false
	for _, mt := range mounts {
		sameDisk := mt.Device == disk.Device ||
			strings.HasPrefix(mt.Device, disk.Device+"p") ||
			(strings.HasPrefix(disk.Name, "sd") && strings.HasPrefix(mt.Device, disk.Device)) ||
			(m.storageRoot != "" && filepath.Clean(mt.MountPoint) == filepath.Clean(m.storageRoot))
		if !sameDisk {
			continue
		}
		if out, err := m.runCmd(ctx, "", "umount", mt.MountPoint); err != nil {
			return FormatResult{}, fmt.Errorf("卸载 %s（%s）失败，设备正忙：%v %s", mt.Device, mt.MountPoint, err, out)
		}
		unmountedAny = true
	}
	if unmountedAny {
		addStep("已安全卸载该卡原有挂载点")
	}

	// Step 3: Deterministically wipe stale MBR/GPT headers (both primary LBA 1..33 and backup GPT at disk end)
	// and write a clean 1-MiB-aligned single primary MBR partition (0x0C for FAT32, 0x07 for exFAT).
	expectedPart := expectedFirstPartition(disk.Device)
	targetPart := expectedPart
	partTypeCode := "0c"
	if fsType == "exfat" {
		partTypeCode = "07"
	}

	if _, statErr := os.Stat(disk.Device); statErr == nil {
		if err := writeCleanSinglePartitionMBR(disk.Device, disk.SizeBytes, fsType); err != nil {
			return FormatResult{}, fmt.Errorf("重建 MBR 分区表失败：%w", err)
		}
		addStep("已清除残留 GPT/旧引导签名并写入 1MiB 对齐标准 MBR 单分区表")

		_ = rereadPartitionTable(disk.Device)
		if bdBin, ok := m.findTool("blockdev"); ok {
			_, _ = m.runCmd(ctx, "", bdBin, "--rereadpt", disk.Device)
		}
		if ppBin, ok := m.findTool("partprobe"); ok {
			_, _ = m.runCmd(ctx, "", ppBin, disk.Device)
		}

		partReady := false
		partSysDevPath := filepath.Join(m.sysBlockDir, disk.Name, filepath.Base(expectedPart), "dev")
		for i := 0; i < 16; i++ {
			if _, err := os.Stat(expectedPart); err == nil {
				partReady = true
				break
			}
			if maj, min, ok := parseSysDevMajorMinor(readTrimmed(partSysDevPath)); ok {
				_ = ensureBlockDeviceNode(expectedPart, maj, min)
				if _, err := os.Stat(expectedPart); err == nil {
					partReady = true
					break
				}
			}
			if i == 3 {
				if mdevBin, ok := m.findTool("mdev"); ok {
					_, _ = m.runCmd(ctx, "", mdevBin, "-s")
				}
			}
			time.Sleep(250 * time.Millisecond)
		}
		// Never silently format whole-disk superfloppy after writing an MBR (which would overwrite LBA 0!).
		if !partReady {
			return FormatResult{}, fmt.Errorf("内核尚未生成分区节点 %s（设备可能仍被占用），请先暂停车机 USB 模拟后重试", expectedPart)
		}
	} else {
		// Mock/test fallback when /dev node is synthetic in unit tests.
		targetPart = disk.Device
		if sfdiskBin, ok := m.findTool("sfdisk"); ok {
			script := fmt.Sprintf("label: dos\n,,%s\n", partTypeCode)
			if _, err := m.runCmd(ctx, script, sfdiskBin, "--wipe", "always", disk.Device); err == nil {
				addStep("已通过 sfdisk 重建 MBR 单分区表")
				if _, err := os.Stat(expectedPart); err == nil {
					targetPart = expectedPart
				}
			}
		}
	}

	// Step 4: Format filesystem (FAT32 or exFAT) on the partition device.
	var lastMkfsOut string
	var lastMkfsErr error
	for _, args := range mkfsCandidates(targetPart, disk.SizeBytes) {
		out, err := m.runCmd(ctx, "", mkfsBin, args...)
		if err == nil {
			lastMkfsErr = nil
			break
		}
		lastMkfsOut = out
		lastMkfsErr = err
	}
	if lastMkfsErr != nil {
		return FormatResult{}, fmt.Errorf("格式化 %s（%s）失败：%v %s", targetPart, fsType, lastMkfsErr, lastMkfsOut)
	}
	addStep(fmt.Sprintf("已将 %s 格式化为 %s（卷标 %s）", targetPart, strings.ToUpper(fsType), label))

	// Step 5: Temporarily mount read-write and create standard TeslaCam directory tree.
	tmpMount, err := os.MkdirTemp("", "shaoying-tf-init-*")
	if err != nil {
		return FormatResult{}, fmt.Errorf("创建临时挂载点失败：%w", err)
	}
	defer os.RemoveAll(tmpMount)

	if out, err := m.mountNewFilesystem(ctx, targetPart, tmpMount, fsType); err != nil {
		return FormatResult{}, fmt.Errorf("挂载新分区初始化目录失败（请确认内核已安装 kmod-fs-%s 驱动）：%v %s", fsType, err, out)
	}
	for _, sub := range []string{"RecentClips", "SavedClips", "SentryClips"} {
		if err := os.MkdirAll(filepath.Join(tmpMount, "TeslaCam", sub), 0o755); err != nil {
			_, _ = m.runCmd(ctx, "", "umount", tmpMount)
			return FormatResult{}, fmt.Errorf("创建 TeslaCam/%s 失败：%w", sub, err)
		}
	}
	_, _ = m.runCmd(ctx, "", "sync")
	if out, err := m.runCmd(ctx, "", "umount", tmpMount); err != nil {
		return FormatResult{}, fmt.Errorf("卸载临时初始化目录失败：%v %s", err, out)
	}
	// Flush both partition & whole-disk kernel block buffers so Linux USB f_mass_storage
	// never serves stale pre-format cached sectors from the whole-disk block address_space!
	m.flushDiskCaches(ctx, disk.Device, targetPart)
	addStep("已初始化 TeslaCam/RecentClips、SavedClips、SentryClips 目录并刷新块缓存")

	// Step 6: In direct read-only mode, mount onto storageRoot; in usb_gadget mode (SkipFinalMount=true),
	// keep the block device completely unmounted on Linux so it can be cleanly exposed to Tesla!
	mountedAt := ""
	if !req.SkipFinalMount && m.storageRoot != "" {
		if err := os.MkdirAll(m.storageRoot, 0o755); err != nil {
			return FormatResult{}, fmt.Errorf("创建 %s 失败：%w", m.storageRoot, err)
		}
		if out, err := m.runCmd(ctx, "", "mount", "-o", "ro", targetPart, m.storageRoot); err != nil {
			return FormatResult{}, fmt.Errorf("只读挂载到 %s 失败：%v %s", m.storageRoot, err, out)
		}
		mountedAt = m.storageRoot
		addStep(fmt.Sprintf("已以只读安全模式挂载到 %s", m.storageRoot))
	}

	if m.logFn != nil {
		m.logFn(ctx, "info", "storage", fmt.Sprintf("已完成 TF 卡 %s 格式化（%s / %s）并初始化 TeslaCam 目录", targetPart, strings.ToUpper(fsType), label))
	}

	return FormatResult{
		OK:        true,
		Device:    disk.Device,
		Partition: targetPart,
		FSType:    fsType,
		Label:     label,
		MountedAt: mountedAt,
		Steps:     steps,
	}, nil
}

func findSafeTarget(disks []TFDiskInfo, requested string) (TFDiskInfo, string, bool) {
	if requested == "" {
		return TFDiskInfo{}, "", false
	}
	for _, d := range disks {
		if d.Device == requested {
			return d, d.TargetPartition, true
		}
		for _, p := range d.Partitions {
			if p.Device == requested {
				return d, p.Device, true
			}
		}
	}
	return TFDiskInfo{}, "", false
}

func expectedFirstPartition(diskDev string) string {
	if strings.HasPrefix(filepath.Base(diskDev), "mmcblk") {
		return diskDev + "p1"
	}
	return diskDev + "1"
}

func (m *TFManager) mountNewFilesystem(ctx context.Context, part, mountPoint, fsType string) (string, error) {
	out, err := m.runCmd(ctx, "", "mount", "-t", fsType, part, mountPoint)
	if err == nil {
		return out, nil
	}
	if mpBin, ok := m.findTool("modprobe"); ok {
		_, _ = m.runCmd(ctx, "", mpBin, fsType)
	}
	if out2, err2 := m.runCmd(ctx, "", "mount", part, mountPoint); err2 == nil {
		return out2, nil
	}
	return out, err
}

func (m *TFManager) flushDiskCaches(ctx context.Context, wholeDisk, partDev string) {
	_, _ = m.runCmd(ctx, "", "sync")
	if partDev != "" && partDev != wholeDisk {
		_ = flushBlockDeviceBuffers(partDev)
	}
	if wholeDisk != "" {
		_ = flushBlockDeviceBuffers(wholeDisk)
	}
	if bdBin, ok := m.findTool("blockdev"); ok {
		if partDev != "" && partDev != wholeDisk {
			_, _ = m.runCmd(ctx, "", bdBin, "--flushbufs", partDev)
		}
		if wholeDisk != "" {
			_, _ = m.runCmd(ctx, "", bdBin, "--flushbufs", wholeDisk)
		}
	}
}

func parseSysDevMajorMinor(raw string) (uint32, uint32, bool) {
	parts := strings.Split(strings.TrimSpace(raw), ":")
	if len(parts) != 2 {
		return 0, 0, false
	}
	maj, err1 := strconv.ParseUint(parts[0], 10, 32)
	min, err2 := strconv.ParseUint(parts[1], 10, 32)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return uint32(maj), uint32(min), true
}

// writeCleanSinglePartitionMBR wipes stale primary/backup GPT tables and old superblocks,
// then writes a standard 512-byte DOS MBR with a single 1-MiB-aligned primary partition
// (type 0x0C FAT32 LBA for vfat, or 0x07 exFAT/NTFS for exfat) for maximum Tesla compatibility.
func writeCleanSinglePartitionMBR(devPath string, diskSizeBytes uint64, fsType string) error {
	f, err := os.OpenFile(devPath, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()

	if diskSizeBytes == 0 {
		if info, statErr := f.Stat(); statErr == nil && info.Size() > 0 {
			diskSizeBytes = uint64(info.Size())
		}
	}
	const (
		sectorSize = 512
		oneMiB     = 1024 * 1024
		startLBA   = uint32(2048) // 1 MiB alignment
	)
	totalSectors := diskSizeBytes / sectorSize
	if totalSectors <= uint64(startLBA)+2048 {
		return fmt.Errorf("设备容量过小（%d 扇区），无法创建 1MiB 对齐分区", totalSectors)
	}

	zeroMiB := make([]byte, oneMiB)
	// 1. Wipe [0 .. 1 MiB): destroys old MBR/superfloppy VBR + Primary GPT Header & Partition Array (LBA 1..33).
	if _, err := f.WriteAt(zeroMiB, 0); err != nil {
		return err
	}
	// 2. Wipe [1 MiB .. 2 MiB): destroys any stale filesystem superblock at Partition 1 start (LBA 2048).
	if diskSizeBytes >= 2*oneMiB {
		_, _ = f.WriteAt(zeroMiB, oneMiB)
	}
	// 3. Wipe trailing 1 MiB: destroys Backup GPT Partition Array & Backup GPT Header at disk end!
	if diskSizeBytes >= 4*oneMiB {
		_, _ = f.WriteAt(zeroMiB, int64(diskSizeBytes-oneMiB))
	}

	remSectors := totalSectors - uint64(startLBA)
	var countLBA uint32
	if remSectors > 0xffffffff {
		countLBA = 0xffffffff
	} else {
		countLBA = uint32(remSectors)
	}

	partType := byte(0x0c) // W95 FAT32 (LBA)
	if fsType == "exfat" {
		partType = 0x07 // HPFS/NTFS/exFAT
	}

	var mbr [sectorSize]byte
	// Non-zero 32-bit NT Disk Signature at 0x1B8 so Linux PARTUUID and Tesla automounter identify the disk cleanly.
	diskSig := uint32(time.Now().UnixNano()) | 0x54530001
	binary.LittleEndian.PutUint32(mbr[440:444], diskSig)

	// Partition Entry #1 at 0x1BE (446..461)
	startCHS := encodeMBRCHS(startLBA)
	endCHS := encodeMBRCHS(startLBA + countLBA - 1)
	mbr[446] = 0x00 // Non-bootable removable media data partition
	copy(mbr[447:450], startCHS[:])
	mbr[450] = partType
	copy(mbr[451:454], endCHS[:])
	binary.LittleEndian.PutUint32(mbr[454:458], startLBA)
	binary.LittleEndian.PutUint32(mbr[458:462], countLBA)

	// Boot sector signature
	mbr[510] = 0x55
	mbr[511] = 0xaa

	if _, err := f.WriteAt(mbr[:], 0); err != nil {
		return err
	}
	return f.Sync()
}

func encodeMBRCHS(lba uint32) [3]byte {
	const (
		heads   = 255
		sectors = 63
	)
	cyl := lba / (heads * sectors)
	if cyl >= 1023 {
		return [3]byte{0xfe, 0xff, 0xff}
	}
	rem := lba % (heads * sectors)
	head := rem / sectors
	sec := (rem % sectors) + 1
	return [3]byte{
		byte(head),
		byte((sec & 0x3f) | ((cyl >> 2) & 0xc0)),
		byte(cyl & 0xff),
	}
}
