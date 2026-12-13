//go:build !unix

package storage

func hostDiskUsage(_ string) (freeBytes, totalBytes uint64) {
	return 0, 0
}
