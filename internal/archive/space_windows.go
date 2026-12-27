package archive

import (
	"os"

	"golang.org/x/sys/windows"
)

func syncData(file *os.File) error { return file.Sync() }

func diskFree(path string) (int64, error) {
	dir, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	var available uint64
	err = windows.GetDiskFreeSpaceEx(dir, &available, nil, nil)
	return int64(available), err
}
