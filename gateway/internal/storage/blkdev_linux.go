//go:build linux

package storage

import (
	"os"
	"syscall"
)

const (
	ioctlBLKRRPART = 0x125f
	ioctlBLKFLSBUF = 0x1261
)

func flushBlockDeviceBuffers(devPath string) error {
	f, err := os.OpenFile(devPath, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), uintptr(ioctlBLKFLSBUF), 0)
	if errno != 0 {
		return errno
	}
	return nil
}

func rereadPartitionTable(devPath string) error {
	f, err := os.OpenFile(devPath, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), uintptr(ioctlBLKFLSBUF), 0)
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), uintptr(ioctlBLKRRPART), 0)
	if errno != 0 {
		return errno
	}
	return nil
}

func ensureBlockDeviceNode(devPath string, major, minor uint32) error {
	if _, err := os.Stat(devPath); err == nil {
		return nil
	}
	dev := uint64(minor&0xff) | (uint64(major&0xfff) << 8) | (uint64(minor&^0xff) << 12) | (uint64(major&^0xfff) << 32)
	mode := uint32(syscall.S_IFBLK | 0o660)
	return syscall.Mknod(devPath, mode, int(dev))
}
