package storage

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setupFakeSysfs(t *testing.T) (sysBlock string, procMounts string, storageRoot string) {
	t.Helper()
	tmp := t.TempDir()
	sysBlock = filepath.Join(tmp, "sys", "block")
	storageRoot = filepath.Join(tmp, "mnt", "teslacam-ro")

	writeFile := func(rel, content string) {
		p := filepath.Join(sysBlock, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Internal eMMC (mmcblk0, type=MMC) -> MUST BE EXCLUDED!
	writeFile("mmcblk0/size", "30777344\n")
	writeFile("mmcblk0/device/type", "MMC\n")
	writeFile("mmcblk0/device/name", "BGND3R\n")
	writeFile("mmcblk0/mmcblk0p1/size", "20000000\n")

	// 2. Loop rootfs backing on /mnt/mu300-disk -> protects mmcblk0 too
	writeFile("loop0/size", "24576000\n")
	writeFile("loop0/loop/backing_file", "/mnt/mu300-disk/rootfs.img\n")

	// 3. External TF/microSD card (mmcblk1, type=SD, 64GB) -> SAFE & INCLUDED!
	writeFile("mmcblk1/size", "124735488\n")
	writeFile("mmcblk1/device/type", "SD\n")
	writeFile("mmcblk1/device/name", "SA64G\n")
	writeFile("mmcblk1/mmcblk1p1/size", "124733440\n")

	// 4. Non-removable SCSI disk (sda, removable=0) -> MUST BE EXCLUDED!
	writeFile("sda/size", "100000000\n")
	writeFile("sda/removable", "0\n")

	// 5. Removable USB drive (sdb, removable=1) -> SAFE & INCLUDED!
	writeFile("sdb/size", "62521344\n")
	writeFile("sdb/removable", "1\n")
	writeFile("sdb/device/vendor", "SanDisk\n")
	writeFile("sdb/device/model", "Ultra\n")

	procMounts = filepath.Join(tmp, "proc_mounts")
	mountsTxt := strings.Join([]string{
		"/dev/loop0 / ext4 rw,relatime 0 0",
		"/dev/mmcblk0p1 /mnt/mu300-disk ext4 rw,relatime 0 0",
		"/dev/mmcblk1p1 /mnt/sd-old vfat rw,relatime 0 0",
	}, "\n") + "\n"
	if err := os.WriteFile(procMounts, []byte(mountsTxt), 0o644); err != nil {
		t.Fatal(err)
	}
	return sysBlock, procMounts, storageRoot
}

func TestTFInventoryExcludesInternalEMMCAndSystemDisks(t *testing.T) {
	sysBlock, procMounts, storageRoot := setupFakeSysfs(t)
	mgr := &TFManager{
		storageRoot:    storageRoot,
		sysBlockDir:    sysBlock,
		procMountsPath: procMounts,
		goos:           "linux",
		lookPath: func(name string) (string, error) {
			switch name {
			case "mkfs.vfat", "mkfs.exfat", "sfdisk", "mount":
				return "/sbin/" + name, nil
			default:
				return "", os.ErrNotExist
			}
		},
	}

	inv := mgr.Inventory(context.Background())
	if !inv.Supported {
		t.Fatalf("expected Supported=true")
	}
	if len(inv.Disks) != 2 {
		t.Fatalf("expected exactly 2 safe removable disks (mmcblk1 + sdb), got %d: %+v", len(inv.Disks), inv.Disks)
	}
	for _, d := range inv.Disks {
		if d.Name == "mmcblk0" || d.Name == "sda" || d.Name == "loop0" {
			t.Fatalf("system/eMMC disk leaked into safe list: %+v", d)
		}
	}
	if inv.Disks[0].Device != "/dev/mmcblk1" || inv.Disks[0].Model != "SA64G" || inv.Disks[0].MountedAt != "/mnt/sd-old" {
		t.Fatalf("unexpected mmcblk1 info: %+v", inv.Disks[0])
	}
	if inv.Disks[1].Device != "/dev/sdb" || inv.Disks[1].Model != "SanDisk Ultra" {
		t.Fatalf("unexpected sdb info: %+v", inv.Disks[1])
	}
}

func TestTFFormatValidationAndSafePipeline(t *testing.T) {
	sysBlock, procMounts, storageRoot := setupFakeSysfs(t)
	var cmds []string
	mgr := &TFManager{
		storageRoot:    storageRoot,
		sysBlockDir:    sysBlock,
		procMountsPath: procMounts,
		goos:           "linux",
		lookPath: func(name string) (string, error) {
			switch name {
			case "mkfs.vfat", "sfdisk", "mount":
				return "/sbin/" + name, nil
			default:
				return "", os.ErrNotExist
			}
		},
		runCmd: func(ctx context.Context, stdin, name string, args ...string) (string, error) {
			cmds = append(cmds, name+" "+strings.Join(args, " "))
			return "", nil
		},
	}

	// 1. Reject wrong confirm word
	if _, err := mgr.Format(context.Background(), FormatRequest{
		Device:  "/dev/mmcblk1",
		FSType:  "vfat",
		Confirm: "yes",
	}); err == nil {
		t.Fatalf("expected error for invalid confirm token")
	}

	// 2. Reject internal eMMC even with valid confirm token!
	if _, err := mgr.Format(context.Background(), FormatRequest{
		Device:  "/dev/mmcblk0",
		FSType:  "vfat",
		Confirm: "FORMAT",
	}); err == nil {
		t.Fatalf("expected internal eMMC /dev/mmcblk0 to be rejected")
	}

	// 3. Reject invalid label
	if _, err := mgr.Format(context.Background(), FormatRequest{
		Device:  "/dev/mmcblk1",
		FSType:  "vfat",
		Label:   "BAD LABEL;rm -rf",
		Confirm: "FORMAT",
	}); err == nil {
		t.Fatalf("expected invalid volume label to be rejected")
	}

	// 4. Valid format of /dev/mmcblk1 runs full safe pipeline
	res, err := mgr.Format(context.Background(), FormatRequest{
		Device:  "/dev/mmcblk1",
		FSType:  "vfat",
		Label:   "TESLADRIVE",
		Confirm: "FORMAT",
	})
	if err != nil {
		t.Fatalf("expected format to succeed, got %v", err)
	}
	if !res.OK || res.MountedAt != storageRoot || res.Label != "TESLADRIVE" {
		t.Fatalf("unexpected format result: %+v", res)
	}
	joined := strings.Join(cmds, "\n")
	for _, mustContain := range []string{
		"umount /mnt/sd-old",
		"/sbin/sfdisk --wipe always /dev/mmcblk1",
		"/sbin/mkfs.vfat -F 32 -n TESLADRIVE",
		"mount -o ro ",
	} {
		if !strings.Contains(joined, mustContain) {
			t.Fatalf("expected command pipeline to contain %q, got:\n%s", mustContain, joined)
		}
	}
}
