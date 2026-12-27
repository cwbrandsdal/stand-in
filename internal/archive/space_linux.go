package archive

import (
	"os"

	"golang.org/x/sys/unix"
)

// The caller keeps the file open until the group has been published.
func syncData(file *os.File) error {
	return unix.Fdatasync(int(file.Fd()))
}

func diskFree(path string) (int64, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return 0, err
	}
	return int64(stat.Bavail) * int64(stat.Bsize), nil
}
