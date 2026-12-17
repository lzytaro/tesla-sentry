//go:build !linux

package storage

func flushBlockDeviceBuffers(_ string) error {
	return nil
}

func rereadPartitionTable(_ string) error {
	return nil
}

func ensureBlockDeviceNode(_ string, _, _ uint32) error {
	return nil
}
