package archive

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"syscall"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

var capacityErrors = []error{errFull, syscall.ENOSPC, syscall.EDQUOT}

// Only capacity errors may suspend a configured recorder at startup.
// Bad keys, damaged archives and lock conflicts must still fail validation.
func capacityError(err error) bool {
	if err == nil {
		return false
	}
	for _, target := range capacityErrors {
		if errors.Is(err, target) {
			return true
		}
	}
	var sqlErr *sqlite.Error
	return errors.As(err, &sqlErr) && sqlErr.Code()&0xff == sqlite3.SQLITE_FULL
}

// SQLite can report failure to create or extend the WAL sidecars as an
// I/O error instead of SQLITE_FULL. Require independent evidence of ENOSPC.
func storageCapacityError(err error, root string) bool {
	if capacityError(err) {
		return true
	}
	var sqlErr *sqlite.Error
	if !errors.As(err, &sqlErr) {
		return false
	}
	switch sqlErr.Code() {
	case sqlite3.SQLITE_IOERR_SHMSIZE, sqlite3.SQLITE_IOERR_SHMOPEN, sqlite3.SQLITE_CANTOPEN, sqlite3.SQLITE_IOERR_WRITE, sqlite3.SQLITE_IOERR_TRUNCATE:
		free, errFree := diskFree(root)
		return errFree == nil && free == 0
	}
	return false
}

func checkPrivate(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || (!info.IsDir() && !info.Mode().IsRegular()) || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return errors.New("archive path must be private to its owner")
	}
	return nil
}

// The worker periodically measures the dedicated directory. Admissions only
// read the worker's stop flag and the filesystem's current available space.
type diskBudget struct {
	root           string
	limit, reserve int64
	blocked        atomic.Bool
	bytes          atomic.Int64
	measured       time.Time
}

func (d *diskBudget) headroom(n int64) error {
	if d == nil {
		return nil
	}
	free, err := diskFree(d.root)
	if err != nil {
		return err
	}
	if free < d.reserve+n {
		return errFull
	}
	return nil
}

func (d *diskBudget) check(n int64) (err error) {
	if d == nil {
		return nil
	}
	defer func() { d.blocked.Store(err != nil) }()
	if err = d.headroom(n); err != nil {
		return err
	}
	if time.Since(d.measured) > 15*time.Second || d.bytes.Load()+n > d.limit {
		size, errSize := diskUsage(d.root)
		if errSize != nil {
			return errSize
		}
		d.bytes.Store(size)
		d.measured = time.Now()
	}
	if d.bytes.Load()+n > d.limit {
		return errFull
	}
	return nil
}

func diskUsage(path string) (int64, error) {
	var size int64
	err := filepath.WalkDir(path, func(_ string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		size += info.Size()
		return nil
	})
	return size, err
}
