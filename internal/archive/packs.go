package archive

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"github.com/google/uuid"
)

const packLimit = 64 << 20

type location struct {
	pack        string
	offset      int64
	size, plain int
}

// packs are append-only. The database stores the last committed boundary.
// Readers never follow a reference beyond a completed, synced append.
type packWriter struct {
	dir      string
	keys     *Keys
	name     string
	size     int64
	file     *os.File
	buf      *bufio.Writer
	fresh    bool
	resolved string
	packID   int64
}

func syncDirectory(dir string) error {
	// Windows has no portable directory fsync. File.Sync still flushes the
	// pack itself. Deploy durable writers on a filesystem with directory sync.
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

func (w *packWriter) close() error {
	if w.file == nil {
		return nil
	}
	f := w.file
	w.file = nil
	var err error
	if w.buf != nil {
		err = w.buf.Flush()
	}
	err = errors.Join(err, syncData(f), f.Close())
	if w.fresh && err == nil {
		err = syncDirectory(w.dir)
	}
	return err
}

func (w *packWriter) open() error {
	if w.name == "" || w.size >= packLimit {
		w.name, w.size, w.fresh = uuid.NewString(), 0, true
		f, err := os.OpenFile(filepath.Join(w.dir, w.name+".pack"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		w.file = f
		return nil
	}
	if uuid.Validate(w.name) != nil || w.size < 0 {
		return errCorrupt
	}
	w.fresh = false
	f, err := os.OpenFile(filepath.Join(w.dir, w.name+".pack"), os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	w.file = f
	stat, err := f.Stat()
	if err != nil {
		return err
	}
	if stat.Size() < w.size {
		return errCorrupt
	}
	if stat.Size() > w.size {
		// A transaction rolled back after syncing. This tail was never visible.
		if err = f.Truncate(w.size); err != nil {
			return err
		}
	}
	_, err = f.Seek(w.size, io.SeekStart)
	return err
}

func (w *packWriter) append(id ID, raw []byte) (location, error) {
	if w.file != nil && w.size >= packLimit {
		if err := w.close(); err != nil {
			return location{}, err
		}
	}
	if w.file == nil {
		if err := w.open(); err != nil {
			return location{}, err
		}
		// A cold history can contain thousands of short text and structure
		// frames. Coalesce adjacent writes, still syncing before SQL commit.
		if w.buf == nil {
			w.buf = bufio.NewWriterSize(w.file, 64<<10)
		} else {
			w.buf.Reset(w.file)
		}
	}
	frame, err := w.keys.seal("block"+id.String(), raw)
	if err != nil {
		return location{}, err
	}
	// The clear length and private digest allow offline pack inspection.
	header := binary.BigEndian.AppendUint32(id[:], uint32(len(frame)))
	if _, err = w.buf.Write(header); err != nil {
		return location{}, err
	}
	if _, err = w.buf.Write(frame); err != nil {
		return location{}, err
	}
	loc := location{w.name, w.size, len(header) + len(frame), len(raw)}
	w.size += int64(loc.size)
	return loc, nil
}

type packReader struct {
	dir   string
	keys  *Keys
	files map[string]*os.File
}

func (r *packReader) close() error {
	var err error
	for name, f := range r.files {
		err = errors.Join(err, f.Close())
		delete(r.files, name)
	}
	return err
}
func (r *packReader) read(id ID, loc location) ([]byte, error) {
	if uuid.Validate(loc.pack) != nil || loc.size < 36 || loc.size > maxFrame+100 || loc.offset < 0 {
		return nil, errCorrupt
	}
	f := r.files[loc.pack]
	if f == nil {
		if len(r.files) >= 32 {
			if err := r.close(); err != nil {
				return nil, err
			}
		}
		var err error
		f, err = os.Open(filepath.Join(r.dir, loc.pack+".pack"))
		if err != nil {
			return nil, err
		}
		if r.files == nil {
			r.files = make(map[string]*os.File)
		}
		r.files[loc.pack] = f
	}
	data := make([]byte, loc.size)
	if _, err := f.ReadAt(data, loc.offset); err != nil {
		return nil, err
	}
	if !bytes.Equal(data[:32], id[:]) || int(binary.BigEndian.Uint32(data[32:36])) != len(data)-36 {
		return nil, errCorrupt
	}
	raw, err := r.keys.open("block"+id.String(), data[36:])
	if err != nil {
		return nil, err
	}
	if len(raw) != loc.plain || r.keys.digest("block", raw) != id {
		return nil, errCorrupt
	}
	return raw, nil
}
