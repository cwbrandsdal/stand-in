//go:build !linux && !windows

package archive

import (
	"errors"
	"os"
)

func syncData(file *os.File) error { return file.Sync() }

func diskFree(string) (int64, error) {
	return 0, errors.New("archive free-space guard requires Linux or Windows")
}
