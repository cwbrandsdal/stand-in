package archive

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/gofrs/flock"
	log "github.com/sirupsen/logrus"
)

const (
	segmentSize    = 8 << 20
	recordHeader   = 20
	indexLimit     = 65536
	reservePerTurn = 8192
)

var crcTable = crc32.MakeTable(crc32.Castagnoli)

type segment struct {
	path                  string
	size, durable, offset int64
}

// Only immutable IDs and sizes are cached. The acknowledged and pending
// cursors advance independently so a stalled commit cannot block admission.
type ledger struct {
	seq   uint64
	open  map[string]int64
	known map[ID]uint32
	order []ID
}

func newLedger() ledger {
	return ledger{open: make(map[string]int64), known: make(map[ID]uint32)}
}

func (l *ledger) remember(id ID, n uint32) {
	if _, ok := l.known[id]; ok {
		return
	}
	if len(l.order) == indexLimit {
		delete(l.known, l.order[0])
		l.order = l.order[1:]
	}
	l.known[id] = n
	l.order = append(l.order, id)
}

func (l *ledger) advance(e event, content blocks) {
	l.seq++
	switch e.Kind {
	case finish:
		delete(l.open, e.Turn)
	case accounting:
		if _, ok := l.open[e.Turn]; ok {
			l.open[e.Turn] = e.Seq
		}
	default:
		l.open[e.Turn] = e.Seq
	}
	for id, data := range content {
		l.remember(id, uint32(len(data)))
	}
}

type checkpoint struct {
	Domain string           `json:"domain"`
	Seq    uint64           `json:"seq"`
	Open   map[string]int64 `json:"open"`
}

func (q *spool) checkpoint() (err error) {
	state := &q.confirmed
	head, err := json.Marshal(checkpoint{q.keys.digest("spool", nil).String(), state.seq, state.open})
	if err != nil {
		return err
	}
	raw := binary.AppendUvarint(nil, uint64(len(head)))
	raw = append(raw, head...)
	for _, id := range state.order {
		raw = append(raw, id[:]...)
		raw = binary.BigEndian.AppendUint32(raw, state.known[id])
	}
	sealed, err := q.keys.seal("checkpoint", raw)
	if err != nil {
		return err
	}
	path := filepath.Join(q.dir, "checkpoint")
	tmp, err := os.OpenFile(path+".tmp", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = tmp.Write(sealed)
	if err = errors.Join(err, tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	if err = os.Rename(path+".tmp", path); err != nil {
		return err
	}
	return syncDirectory(q.dir)
}

func (q *spool) loadCheckpoint() error {
	sealed, err := os.ReadFile(filepath.Join(q.dir, "checkpoint"))
	if err != nil {
		return err
	}
	raw, err := q.keys.open("checkpoint", sealed)
	if err != nil {
		return err
	}
	n, p := binary.Uvarint(raw)
	if p <= 0 || n > uint64(len(raw)-p) {
		return errCorrupt
	}
	var head checkpoint
	if json.Unmarshal(raw[p:p+int(n)], &head) != nil || head.Domain != q.keys.digest("spool", nil).String() {
		return errCorrupt
	}
	q.seq = head.Seq
	q.confirmed.seq = head.Seq
	for turn, seq := range head.Open {
		q.open[turn] = seq
		q.confirmed.open[turn] = seq
	}
	raw = raw[p+int(n):]
	if len(raw)%36 != 0 || len(raw) > 36*indexLimit {
		return errCorrupt
	}
	for len(raw) > 0 {
		id, size := ID(raw[:32]), binary.BigEndian.Uint32(raw[32:36])
		q.remember(id, size)
		q.confirmed.remember(id, size)
		raw = raw[36:]
	}
	return nil
}

func header(seq uint64, frame []byte) []byte {
	h := binary.BigEndian.AppendUint64(nil, seq)
	h = binary.BigEndian.AppendUint32(h, uint32(len(frame)))
	h = binary.BigEndian.AppendUint32(h, crc32.Checksum(frame, crcTable))
	return binary.BigEndian.AppendUint32(h, crc32.Checksum(h, crcTable))
}

func readRecord(f *os.File, pos int64) (uint64, []byte, error) {
	var h [recordHeader]byte
	if _, err := f.ReadAt(h[:], pos); err != nil {
		return 0, nil, err
	}
	size := binary.BigEndian.Uint32(h[8:12])
	if crc32.Checksum(h[:16], crcTable) != binary.BigEndian.Uint32(h[16:]) || size == 0 || size > maxFrame+64 {
		return 0, nil, errCorrupt
	}
	data := make([]byte, size)
	if _, err := f.ReadAt(data, pos+recordHeader); err != nil {
		return 0, nil, err
	}
	if crc32.Checksum(data, crcTable) != binary.BigEndian.Uint32(h[12:16]) {
		return 0, nil, errCorrupt
	}
	return binary.BigEndian.Uint64(h[:8]), data, nil
}

func (q *spool) scan(path string, last bool) (err error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	stat, err := f.Stat()
	if err != nil {
		return err
	}
	seg := &segment{path: path}
	for seg.size < stat.Size() {
		seq, frame, errRead := readRecord(f, seg.size)
		if last && errors.Is(errRead, io.EOF) {
			// Only a short final record can be an interrupted append. An
			// invalid checksum or authentication failure always stops recovery.
			log.Error("archive: incomplete journal tail, recovering interrupted turns")
			if err = f.Truncate(seg.size); err != nil {
				return err
			}
			if err = f.Sync(); err != nil {
				return err
			}
			break
		}
		if errRead != nil {
			return errRead
		}
		n := int64(len(frame) + recordHeader)
		seg.size += n
		if seq <= q.confirmed.seq {
			seg.offset = seg.size
			continue
		}
		if seq != q.seq+1 {
			return errCorrupt
		}
		p, errDecode := q.keys.decodePacket(frame)
		if errDecode != nil {
			return errDecode
		}
		q.advance(p.Event, p.Blocks)
		q.bytes += n
		q.pending++
	}
	if seg.size > seg.offset {
		seg.durable = seg.size
		q.segments = append(q.segments, seg)
	}
	return nil
}

func (q *spool) recover() error {
	files, err := os.ReadDir(q.dir)
	if err != nil {
		return err
	}
	var paths []string
	for _, entry := range files {
		if entry.Name() == ".lock" || entry.Name() == "checkpoint" || entry.Name() == "checkpoint.tmp" {
			continue
		}
		base, ok := strings.CutSuffix(entry.Name(), ".wal")
		if !ok || len(base) != 20 || !entry.Type().IsRegular() {
			return errors.New("spool directory is not dedicated")
		}
		if _, errParse := strconv.ParseUint(base, 10, 64); errParse != nil {
			return errCorrupt
		}
		paths = append(paths, filepath.Join(q.dir, entry.Name()))
	}
	if err = q.loadCheckpoint(); err != nil {
		if !os.IsNotExist(err) || len(paths) != 0 {
			return err
		}
		return q.checkpoint()
	}
	for i, path := range paths {
		prior := len(q.segments)
		if err = q.scan(path, i == len(paths)-1); err != nil {
			return err
		}
		if prior == len(q.segments) {
			if err = os.Remove(path); err != nil {
				return err
			}
		}
	}
	return nil
}

func (q *spool) write(frame []byte) error {
	n := int64(len(frame) + recordHeader)
	if q.file != nil && q.tail.size+n > segmentSize {
		if err := q.syncLocked(); err != nil {
			return err
		}
		if err := q.file.Close(); err != nil {
			return err
		}
		q.file = nil
	}
	if q.file == nil {
		path := filepath.Join(q.dir, fmt.Sprintf("%020d.wal", q.seq+1))
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		q.file = f
		q.tail = &segment{path: path}
		q.segments = append(q.segments, q.tail)
		if err = syncDirectory(q.dir); err != nil {
			return err
		}
	}
	h := header(q.seq+1, frame)
	if len(frame) < 4096 {
		frame = append(h, frame...)
	} else if _, err := q.file.Write(h); err != nil {
		return err
	}
	if _, err := q.file.Write(frame); err != nil {
		return err
	}
	q.tail.size += n
	return nil
}

func (q *spool) syncLocked() error {
	if q.file == nil || q.tail.durable == q.tail.size {
		return nil
	}
	if err := syncData(q.file); err != nil {
		q.broken = true
		return err
	}
	q.publishedLocked(q.tail.size)
	return nil
}

func (q *spool) publishedLocked(end int64) {
	q.tail.durable = end
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func lockDirectory(path string) (*flock.Flock, error) {
	if err := os.MkdirAll(path, 0700); err != nil {
		return nil, err
	}
	if err := checkPrivate(path); err != nil {
		return nil, err
	}
	lock := flock.New(filepath.Join(path, ".lock"))
	ok, err := lock.TryLock()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("archive spool already open")
	}
	return lock, nil
}
