package storage

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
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
		"/sbin/mkfs.vfat -F 32 -s 64 -S 512 -n TESLADRIVE",
		"mount -o ro ",
	} {
		if !strings.Contains(joined, mustContain) {
			t.Fatalf("expected command pipeline to contain %q, got:\n%s", mustContain, joined)
		}
	}
}

func TestWriteCleanSinglePartitionMBRWipesGPTAndEncodesStandardPartitions(t *testing.T) {
	const imgSize = 8 * 1024 * 1024 // 8 MiB = 16384 sectors
	tmp := t.TempDir()

	for _, tc := range []struct {
		fsType   string
		wantType byte
	}{
		{"vfat", 0x0c},
		{"exfat", 0x07},
	} {
		t.Run(tc.fsType, func(t *testing.T) {
			imgPath := filepath.Join(tmp, "card-"+tc.fsType+".img")
			raw := bytes.Repeat([]byte{0xEE}, imgSize)
			// Plant stale Primary GPT at LBA 1, stale superblock at LBA 2048 (1 MiB), and Backup GPT at last LBA!
			copy(raw[512:520], []byte("EFI PART"))
			copy(raw[1024*1024:1024*1024+8], []byte("EXFAT   "))
			copy(raw[imgSize-512:imgSize-504], []byte("EFI PART"))
			if err := os.WriteFile(imgPath, raw, 0o644); err != nil {
				t.Fatal(err)
			}

			if err := writeCleanSinglePartitionMBR(imgPath, imgSize, tc.fsType); err != nil {
				t.Fatalf("writeCleanSinglePartitionMBR failed: %v", err)
			}

			after, err := os.ReadFile(imgPath)
			if err != nil {
				t.Fatal(err)
			}

			// 1. Primary GPT (LBA 1..33), old partition 1 superblock (LBA 2048), and Backup GPT (last LBA) MUST be zeroed!
			for i := 512; i < 1024*1024; i++ {
				if after[i] != 0 {
					t.Fatalf("stale byte at offset %d (LBA %d) not wiped: 0x%02x", i, i/512, after[i])
				}
			}
			for i := 1024 * 1024; i < 2*1024*1024; i++ {
				if after[i] != 0 {
					t.Fatalf("stale partition superblock byte at offset %d not wiped: 0x%02x", i, after[i])
				}
			}
			for i := imgSize - 1024*1024; i < imgSize; i++ {
				if after[i] != 0 {
					t.Fatalf("stale backup GPT byte at offset %d not wiped: 0x%02x", i, after[i])
				}
			}

			// 2. Verify MBR signature, non-zero disk signature, and Partition #1 geometry.
			if after[510] != 0x55 || after[511] != 0xaa {
				t.Fatalf("missing 0x55AA MBR signature: %02x %02x", after[510], after[511])
			}
			if sig := binary.LittleEndian.Uint32(after[440:444]); sig == 0 {
				t.Fatalf("expected non-zero 32-bit disk signature at 0x1B8")
			}
			p1 := after[446:462]
			if p1[0] != 0x00 {
				t.Fatalf("expected status 0x00, got 0x%02x", p1[0])
			}
			// LBA 2048 start CHS on 255H/63S = [32, 33, 0] (0x20, 0x21, 0x00)
			if p1[1] != 0x20 || p1[2] != 0x21 || p1[3] != 0x00 {
				t.Fatalf("unexpected start CHS for LBA 2048: %02x %02x %02x", p1[1], p1[2], p1[3])
			}
			if p1[4] != tc.wantType {
				t.Fatalf("expected partition type 0x%02x, got 0x%02x", tc.wantType, p1[4])
			}
			startLBA := binary.LittleEndian.Uint32(p1[8:12])
			countLBA := binary.LittleEndian.Uint32(p1[12:16])
			if startLBA != 2048 || countLBA != (imgSize/512)-2048 {
				t.Fatalf("unexpected LBA range: start=%d count=%d", startLBA, countLBA)
			}
			// Partitions 2..4 must be all zero
			for i := 462; i < 510; i++ {
				if after[i] != 0 {
					t.Fatalf("expected partition entries 2..4 to be zero, byte %d = 0x%02x", i, after[i])
				}
			}
		})
	}
}

func TestTFFormatRealDiskExfatFallbackAndSkipFinalMountForGadget(t *testing.T) {
	sysBlock, procMounts, storageRoot := setupFakeSysfs(t)
	tmp := filepath.Dir(filepath.Dir(sysBlock))
	fakeDev := filepath.Join(tmp, "dev")
	if err := os.MkdirAll(fakeDev, 0o755); err != nil {
		t.Fatal(err)
	}

	const imgSize = 8 * 1024 * 1024
	wholeDisk := filepath.Join(fakeDev, "mmcblk1")
	part1 := filepath.Join(fakeDev, "mmcblk1p1")
	if err := os.WriteFile(wholeDisk, make([]byte, imgSize), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(part1, make([]byte, imgSize-1024*1024), 0o644); err != nil {
		t.Fatal(err)
	}
	// Update sysfs size to match 8 MiB test image and update procMounts to use fakeDev.
	_ = os.WriteFile(filepath.Join(sysBlock, "mmcblk1", "size"), []byte("16384\n"), 0o644)
	_ = os.WriteFile(procMounts, []byte("/dev/mmcblk0p1 /mnt/mu300-disk ext4 rw 0 0\n"), 0o644)

	var cmds []string
	mgr := &TFManager{
		storageRoot:    storageRoot,
		sysBlockDir:    sysBlock,
		devDir:         fakeDev,
		procMountsPath: procMounts,
		goos:           "linux",
		lookPath: func(name string) (string, error) {
			// Notice: NO sfdisk and NO fdisk installed (typical minimal OpenWrt F50!)
			switch name {
			case "mkfs.exfat", "mount", "blockdev":
				return "/sbin/" + name, nil
			default:
				return "", os.ErrNotExist
			}
		},
		runCmd: func(ctx context.Context, stdin, name string, args ...string) (string, error) {
			cmdLine := name + " " + strings.Join(args, " ")
			cmds = append(cmds, cmdLine)
			// Simulate OpenWrt exfat-utils mkfs.exfat which rejects -L and requires -n!
			if name == "/sbin/mkfs.exfat" && len(args) > 0 && args[0] == "-L" {
				return "unknown option -- L", errors.New("exit status 1")
			}
			return "", nil
		},
	}

	res, err := mgr.Format(context.Background(), FormatRequest{
		Device:         wholeDisk,
		FSType:         "exfat",
		Label:          "TESLADRIVE",
		Confirm:        "FORMAT",
		SkipFinalMount: true,
	})
	if err != nil {
		t.Fatalf("Format failed: %v", err)
	}
	if !res.OK || res.Partition != part1 || res.MountedAt != "" {
		t.Fatalf("expected partition=%s and MountedAt empty (SkipFinalMount), got %+v", part1, res)
	}

	// Verify MBR on wholeDisk has 0x07 (exFAT) and 0x55AA even with NO sfdisk/fdisk installed!
	mbrBytes, err := os.ReadFile(wholeDisk)
	if err != nil {
		t.Fatal(err)
	}
	if mbrBytes[450] != 0x07 || mbrBytes[510] != 0x55 || mbrBytes[511] != 0xaa {
		t.Fatalf("expected native Go MBR with type 0x07, got type=0x%02x sig=%02x%02x", mbrBytes[450], mbrBytes[510], mbrBytes[511])
	}

	joined := strings.Join(cmds, "\n")
	if !strings.Contains(joined, "/sbin/mkfs.exfat -n TESLADRIVE "+part1) {
		t.Fatalf("expected mkfs.exfat fallback to -n on partition %s, got:\n%s", part1, joined)
	}
	if strings.Contains(joined, "mount -o ro") {
		t.Fatalf("expected no final read-only Linux mount when SkipFinalMount=true, got:\n%s", joined)
	}
}
