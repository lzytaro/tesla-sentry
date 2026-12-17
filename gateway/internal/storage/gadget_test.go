package storage

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func setupFakeGadgetEnv(t *testing.T) (*GadgetManager, string, string, string) {
	t.Helper()
	sysBlock, procMounts, storageRoot := setupFakeSysfs(t)
	tmp := filepath.Dir(filepath.Dir(sysBlock))

	gadgetRoot := filepath.Join(tmp, "sys", "kernel", "config", "usb_gadget")
	gDir := filepath.Join(gadgetRoot, "linux")
	cfgDir := filepath.Join(gDir, "configs", "c.1")
	funcDir := filepath.Join(gDir, "functions")
	for _, d := range []string{
		cfgDir,
		filepath.Join(funcDir, "ncm.usb0"),
		filepath.Join(funcDir, "acm.GS0"),
		filepath.Join(funcDir, "ffs.adb"),
		filepath.Join(funcDir, "mass_storage.0", "lun.0"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.Symlink(filepath.Join(funcDir, "ncm.usb0"), filepath.Join(cfgDir, "f1"))
	_ = os.Symlink(filepath.Join(funcDir, "acm.GS0"), filepath.Join(cfgDir, "f2"))
	_ = os.Symlink(filepath.Join(funcDir, "ffs.adb"), filepath.Join(cfgDir, "f3"))
	_ = os.WriteFile(filepath.Join(gDir, "UDC"), []byte("25100000.dwc3\n"), 0o644)

	udcDir := filepath.Join(tmp, "sys", "class", "udc")
	dwcDir := filepath.Join(udcDir, "25100000.dwc3")
	if err := os.MkdirAll(dwcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dwcDir, "state"), []byte("configured\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dwcDir, "current_speed"), []byte("super-speed\n"), 0o644)

	tf := &TFManager{
		storageRoot:    storageRoot,
		sysBlockDir:    sysBlock,
		procMountsPath: procMounts,
		goos:           "linux",
		lookPath:       func(string) (string, error) { return "", os.ErrNotExist },
		runCmd:         func(ctx context.Context, stdin, name string, args ...string) (string, error) { return "", nil },
	}
	snapMount := filepath.Join(tmp, "mnt", "teslacam-snap")
	gm := &GadgetManager{
		tf:            tf,
		storageRoot:   storageRoot,
		snapshotMount: snapMount,
		gadgetRootDir: gadgetRoot,
		udcDir:        udcDir,
		goos:          "linux",
		keepRecent:    2,
		maxCacheBytes: 10 << 20,
		settleAge:     8 * time.Second,
		rebindDelay:   10 * time.Millisecond,
		runCmd:        func(ctx context.Context, stdin, name string, args ...string) (string, error) { return "", nil },
	}
	return gm, gDir, snapMount, storageRoot
}

func TestGadgetAttachDetachAndEMMCProtection(t *testing.T) {
	gm, gDir, _, _ := setupFakeGadgetEnv(t)

	// 1. Internal eMMC (/dev/mmcblk0) must be rejected
	if _, err := gm.Attach(context.Background(), "/dev/mmcblk0"); err == nil {
		t.Fatalf("expected internal eMMC /dev/mmcblk0 to be rejected")
	}

	// 2. Attach safe TF card (/dev/mmcblk1)
	st, err := gm.Attach(context.Background(), "/dev/mmcblk1")
	if err != nil {
		t.Fatalf("Attach /dev/mmcblk1 failed: %v", err)
	}
	if !st.Active || st.BackingDevice != "/dev/mmcblk1" || st.UDCSpeed != "super-speed" {
		t.Fatalf("unexpected gadget status after attach: %+v", st)
	}
	if got := readTrimmed(filepath.Join(gDir, "functions", "mass_storage.0", "lun.0", "file")); got != "/dev/mmcblk1" {
		t.Fatalf("expected LUN file /dev/mmcblk1, got %q", got)
	}
	if _, err := os.Lstat(filepath.Join(gDir, "configs", "c.1", "f4")); err != nil {
		t.Fatalf("expected f4 symlink to mass_storage.0: %v", err)
	}

	// 3. Detach pauses auto-attach
	st2, err := gm.Detach(context.Background(), true)
	if err != nil {
		t.Fatalf("Detach failed: %v", err)
	}
	if st2.Active {
		t.Fatalf("expected Active=false after detach")
	}
	attached, err := gm.EnsureAttachedAuto(context.Background())
	if err != nil || attached {
		t.Fatalf("expected EnsureAttachedAuto to stay paused after user Detach, got attached=%v err=%v", attached, err)
	}
}

func TestGadgetSnapshotSyncCopiesSettledAndPrunes(t *testing.T) {
	gm, gDir, snapMount, storageRoot := setupFakeGadgetEnv(t)

	// Attach /dev/mmcblk1 first and point LUN to a real temp file so os.Stat(cand) passes.
	fakeBlock := filepath.Join(filepath.Dir(snapMount), "fake_mmcblk1")
	if err := os.MkdirAll(filepath.Dir(fakeBlock), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakeBlock, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(gDir, "functions", "mass_storage.0", "lun.0", "file"), []byte(fakeBlock+"\n"), 0o644)

	// Populate fake snapshot mount with RecentClips (3 old + 1 actively writing), SentryClips, and EncryptedClips.
	for _, d := range []string{
		filepath.Join(snapMount, "TeslaCam", "RecentClips"),
		filepath.Join(snapMount, "TeslaCam", "SentryClips", "2026-12-02_00-20-00"),
		filepath.Join(snapMount, "TeslaCam", "EncryptedClips"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	writeClip := func(path string, age time.Duration) {
		payload := strings.Repeat("A", 2048)
		if err := os.WriteFile(path, []byte(payload), 0o644); err != nil {
			t.Fatal(err)
		}
		mt := time.Now().Add(-age)
		_ = os.Chtimes(path, mt, mt)
	}
	writeClip(filepath.Join(snapMount, "TeslaCam", "RecentClips", "2026-12-02_00-10-00-front.mp4"), 10*time.Minute)
	writeClip(filepath.Join(snapMount, "TeslaCam", "RecentClips", "2026-12-02_00-15-00-front.mp4"), 5*time.Minute)
	writeClip(filepath.Join(snapMount, "TeslaCam", "RecentClips", "2026-12-02_00-19-00-front.mp4"), 1*time.Minute)
	writeClip(filepath.Join(snapMount, "TeslaCam", "RecentClips", "2026-12-02_00-20-00-writing.mp4"), 2*time.Second) // too fresh -> skip
	writeClip(filepath.Join(snapMount, "TeslaCam", "SentryClips", "2026-12-02_00-20-00", "2026-12-02_00-20-00-front.mp4"), 2*time.Minute)
	_ = os.WriteFile(filepath.Join(snapMount, "TeslaCam", "SentryClips", "2026-12-02_00-20-00", "event.json"), []byte(`{"reason":"sentry"}`), 0o644)
	writeClip(filepath.Join(snapMount, "TeslaCam", "EncryptedClips", "secret.mp4"), 2*time.Minute) // must be ignored

	res, err := gm.SyncSnapshotOnce(context.Background())
	if err != nil {
		t.Fatalf("SyncSnapshotOnce failed: %v", err)
	}
	// Expect 2 newest settled RecentClips (keepRecent=2) + 1 Sentry mp4 + 1 event.json = 4 copied files
	if res.CopiedFiles != 4 {
		t.Fatalf("expected 4 copied files, got %d", res.CopiedFiles)
	}

	recentEntries, _ := os.ReadDir(filepath.Join(storageRoot, "TeslaCam", "RecentClips"))
	if len(recentEntries) != 2 {
		t.Fatalf("expected 2 pruned RecentClips, got %d", len(recentEntries))
	}
	if _, err := os.Stat(filepath.Join(storageRoot, "TeslaCam", "EncryptedClips")); err == nil {
		t.Fatalf("EncryptedClips must not be copied")
	}

	// Running sync a second time with no changes should copy 0 files (idempotent!)
	res2, err := gm.SyncSnapshotOnce(context.Background())
	if err != nil || res2.CopiedFiles != 0 {
		t.Fatalf("expected 0 copied files on repeat sync, got %d err=%v", res2.CopiedFiles, err)
	}
}

func TestGadgetSnapshotSyncBudgetedNoThrashing(t *testing.T) {
	gm, gDir, snapMount, storageRoot := setupFakeGadgetEnv(t)
	// Tight budget: fits RecentClips (2KB) + 1 Sentry event (4KB), NOT 2 Sentry events (8KB).
	gm.maxCacheBytes = 8 * 1024
	gm.keepRecent = 1
	gm.keepPerEvent = 2

	fakeBlock := filepath.Join(filepath.Dir(snapMount), "fake_mmcblk1")
	_ = os.MkdirAll(filepath.Dir(fakeBlock), 0o755)
	_ = os.WriteFile(fakeBlock, []byte("x"), 0o644)
	_ = os.WriteFile(filepath.Join(gDir, "functions", "mass_storage.0", "lun.0", "file"), []byte(fakeBlock+"\n"), 0o644)

	for _, d := range []string{
		filepath.Join(snapMount, "TeslaCam", "RecentClips"),
		filepath.Join(snapMount, "TeslaCam", "SentryClips", "2026-12-02_08-30-00"),
		filepath.Join(snapMount, "TeslaCam", "SentryClips", "2026-12-02_08-50-00"),
	} {
		_ = os.MkdirAll(d, 0o755)
	}
	writeSized := func(path string, sz int, age time.Duration) {
		_ = os.WriteFile(path, []byte(strings.Repeat("B", sz)), 0o644)
		mt := time.Now().Add(-age)
		_ = os.Chtimes(path, mt, mt)
	}
	writeSized(filepath.Join(snapMount, "TeslaCam", "RecentClips", "2026-12-02_08-51-00-front.mp4"), 2048, 2*time.Minute)
	writeSized(filepath.Join(snapMount, "TeslaCam", "SentryClips", "2026-12-02_08-30-00", "2026-12-02_08-29-00-front.mp4"), 4096, 20*time.Minute)
	writeSized(filepath.Join(snapMount, "TeslaCam", "SentryClips", "2026-12-02_08-50-00", "2026-12-02_08-49-00-front.mp4"), 4096, 3*time.Minute)

	res1, err := gm.SyncSnapshotOnce(context.Background())
	if err != nil {
		t.Fatalf("first sync err: %v", err)
	}
	if res1.CopiedFiles != 2 {
		t.Fatalf("expected only 2 files copied within budget (1 recent + 1 newest sentry), got %d", res1.CopiedFiles)
	}
	// Newest sentry event must be present; older out-of-budget event must NOT have been copied.
	if _, err := os.Stat(filepath.Join(storageRoot, "TeslaCam", "SentryClips", "2026-12-02_08-50-00")); err != nil {
		t.Fatalf("expected newest sentry event to be cached: %v", err)
	}
	if _, err := os.Stat(filepath.Join(storageRoot, "TeslaCam", "SentryClips", "2026-12-02_08-30-00")); err == nil {
		t.Fatalf("expected older over-budget sentry event NOT to be copied")
	}
	// Second sync MUST be a 0-copy no-op (no thrashing!).
	res2, err := gm.SyncSnapshotOnce(context.Background())
	if err != nil || res2.CopiedFiles != 0 {
		t.Fatalf("expected 0 copied files on second sync (no cache thrashing), got %d err=%v", res2.CopiedFiles, err)
	}
}

func TestInferCarTimezoneFromFilenameAndModTime(t *testing.T) {
	tmp := t.TempDir()
	recentDir := filepath.Join(tmp, "TeslaCam", "RecentClips")
	if err := os.MkdirAll(recentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Real China Model Y example: car local wall-clock 08:36:56 (+08:00) == 00:36:56 UTC,
	// clip finishes 60s later so filesystem UTC ModTime is 00:37:56 UTC.
	p := filepath.Join(recentDir, "2026-12-02_08-36-56-front.mp4")
	mp4Head := []byte{0, 0, 0, 0x18, 'f', 't', 'y', 'p', 'm', 'p', '4', '2', 0, 0, 0, 0, 'm', 'p', '4', '2', 'i', 's', 'o', 'm'}
	if err := os.WriteFile(p, mp4Head, 0o644); err != nil {
		t.Fatal(err)
	}
	modUTC := time.Date(2026, 12, 2, 0, 37, 56, 0, time.UTC)
	_ = os.Chtimes(p, modUTC, modUTC)

	src := NewLocalDirSource(tmp, "local_dir", 0, 85)
	files, err := src.Scan(context.Background())
	if err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
	if len(files) != 1 {
		t.Fatalf("expected 1 clip, got %d", len(files))
	}
	wantUTC := time.Date(2026, 12, 2, 0, 36, 56, 0, time.UTC)
	if !files[0].StartAt.UTC().Equal(wantUTC) {
		t.Fatalf("expected StartAt UTC %s (Beijing 08:36:56), got %s", wantUTC.Format(time.RFC3339), files[0].StartAt.UTC().Format(time.RFC3339))
	}
}

func TestGadgetAutoHealsStuckDefaultUDCState(t *testing.T) {
	gm, gDir, _, _ := setupFakeGadgetEnv(t)
	healed := false
	gm.logFn = func(_ context.Context, _, _, msg string) {
		if strings.Contains(msg, "已自动重连") {
			healed = true
		}
	}

	// Attach once normally
	if _, err := gm.Attach(context.Background(), "/dev/mmcblk1"); err != nil {
		t.Fatalf("Attach failed: %v", err)
	}
	// Simulate UNISOC dwc3 stuck in "default" state after reboot
	_ = os.WriteFile(filepath.Join(gm.udcDir, "25100000.dwc3", "state"), []byte("default\n"), 0o644)

	// 1st check increments counter without immediate heal
	if ok, err := gm.EnsureAttachedAuto(context.Background()); err != nil || !ok {
		t.Fatalf("1st check failed: ok=%v err=%v", ok, err)
	}
	if healed {
		t.Fatalf("should wait for 2 consecutive stuck checks before rebinding UDC")
	}
	// 2nd consecutive stuck check triggers automatic UDC rebind
	if ok, err := gm.EnsureAttachedAuto(context.Background()); err != nil || !ok {
		t.Fatalf("2nd check failed: ok=%v err=%v", ok, err)
	}
	if !healed {
		t.Fatalf("expected automatic UDC heal on 2nd consecutive default state")
	}
	if got := readTrimmed(filepath.Join(gDir, "UDC")); got != "25100000.dwc3" {
		t.Fatalf("expected UDC rebound to 25100000.dwc3, got %q", got)
	}
}

func TestGadgetAttachClearsFactoryReadOnlyCDROMAndCache(t *testing.T) {
	gm, gDir, _, storageRoot := setupFakeGadgetEnv(t)
	lunDir := filepath.Join(gDir, "functions", "mass_storage.0", "lun.0")
	cfgDir := filepath.Join(gDir, "configs", "c.1")

	// Simulate ZTE F50 factory boot state: mass_storage.0 already linked with virtual CD-ROM ro=1, cdrom=1
	// or already pointing to /dev/mmcblk1 with stale ro=1 after reformat.
	_ = os.Symlink(filepath.Join(gDir, "functions", "mass_storage.0"), filepath.Join(cfgDir, "f4"))
	_ = os.WriteFile(filepath.Join(lunDir, "cdrom"), []byte("1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(lunDir, "ro"), []byte("1\n"), 0o644)
	_ = os.WriteFile(filepath.Join(lunDir, "file"), []byte("/dev/mmcblk1\n"), 0o644)

	st, err := gm.Attach(context.Background(), "/dev/mmcblk1")
	if err != nil {
		t.Fatalf("Attach failed: %v", err)
	}
	if !st.Active || st.BackingDevice != "/dev/mmcblk1" {
		t.Fatalf("expected Active=true backing /dev/mmcblk1, got %+v", st)
	}
	if got := readTrimmed(filepath.Join(lunDir, "cdrom")); got != "0" {
		t.Fatalf("expected cdrom=0, got %q", got)
	}
	if got := readTrimmed(filepath.Join(lunDir, "ro")); got != "0" {
		t.Fatalf("expected ro=0, got %q", got)
	}
	if got := readTrimmed(filepath.Join(lunDir, "nofua")); got != "0" {
		t.Fatalf("expected nofua=0, got %q", got)
	}

	// Verify ClearSnapshotCache removes stale cached clips after formatting.
	staleClip := filepath.Join(storageRoot, "TeslaCam", "RecentClips", "old.mp4")
	if err := os.MkdirAll(filepath.Dir(staleClip), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staleClip, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	gm.ClearSnapshotCache()
	if _, err := os.Stat(staleClip); err == nil {
		t.Fatalf("expected stale cached clip to be removed by ClearSnapshotCache")
	}
}
