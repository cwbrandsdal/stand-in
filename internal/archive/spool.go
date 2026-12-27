package archive

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"github.com/google/uuid"
)

var errFull = errors.New("archive queue full")

type spool struct {
	ledger
	confirmed       ledger
	dir             string
	space           *diskBudget
	keys            *Keys
	lock            *flock.Flock
	mu, drainMu     sync.Mutex
	file            *os.File
	tail            *segment
	segments        []*segment
	limit, bytes    int64
	total, peak     int64
	pending, active int
	closed, full    bool
	broken          error
	wake            chan struct{}
	syncing         chan struct{}
}

func openSpool(path string, limit int64, k *Keys) (*spool, error) {
	if limit < 64<<20 || !filepath.IsAbs(path) {
		return nil, errors.New("archive requires an absolute spool directory and at least 64 MiB")
	}
	lock, err := lockDirectory(path)
	if err != nil {
		return nil, err
	}
	// Keep room for a partially acknowledged segment, two checkpoints and
	// interrupted-turn markers. Never use filesystem free space as a budget.
	q := &spool{dir: path, keys: k, lock: lock, ledger: newLedger(), confirmed: newLedger(), limit: limit - 24<<20, wake: make(chan struct{}, 1)}
	if err = q.recover(); err != nil {
		return nil, errors.Join(err, lock.Close())
	}
	q.active = len(q.open)
	for turn, seq := range q.open {
		e := event{ID: uuid.NewString(), Turn: turn, Seq: seq + 1, Kind: finish, Time: time.Now().UTC(), Outcome: "interrupted"}
		if err = q.append(e, nil); err != nil {
			return nil, errors.Join(err, q.close())
		}
	}
	return q, nil
}

func (q *spool) append(e event, content blocks) error {
	return q.appendFrame(e, content, true)
}

// A barrier publishes this record and the entire preceding prefix together.
// References can only point backwards within that prefix or to older commits.
func (q *spool) appendFrame(e event, content blocks, barrier bool) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	for {
		err := q.appendLocked(e, content)
		if err == errRotating {
			q.waitLocked()
			continue
		}
		if err != nil || !barrier {
			return err
		}
		return q.publishLocked(q.tail, q.tail.size)
	}
}

var errRotating = errors.New("archive journal rotation in progress")

func (q *spool) atCapacityLocked() bool {
	return q.full || q.space != nil && q.space.blocked.Load() || capacityError(q.broken)
}

func (q *spool) appendLocked(e event, content blocks) error {
	if q.broken != nil {
		return q.broken
	}
	if q.closed {
		return errCorrupt
	}
	if e.Kind == clientRequest && q.atCapacityLocked() {
		return errFull
	}
	previous, open := q.open[e.Turn]
	if open && e.Seq != previous+1 || !open && e.Kind != clientRequest && e.Kind != accounting {
		return errInvalid
	}
	raw, err := packEvent(e, content, q.known)
	if err != nil {
		return err
	}
	frame, err := q.keys.seal("queue", raw)
	if err != nil {
		return err
	}
	n := int64(len(frame) + recordHeader)
	if q.syncing != nil && q.tail.size+n > segmentSize {
		return errRotating
	}
	reserved := int64(q.active) * reservePerTurn
	switch e.Kind {
	case clientRequest:
		reserved += reservePerTurn
	case accounting, gap:
		reserved = max(0, reserved-4096)
	case finish:
		reserved -= reservePerTurn
	}
	if q.bytes+n+reserved > q.limit && e.Kind != finish {
		q.full = q.pending != 0
		return errFull
	}
	if e.Kind != finish && e.Kind != gap && e.Kind != accounting {
		if err = q.space.headroom(n + reserved); err != nil {
			if capacityError(err) {
				q.space.blocked.Store(true)
				// An empty queue has no traffic to wake the recovery probe.
				select {
				case q.wake <- struct{}{}:
				default:
				}
			}
			return err
		}
	}
	if err = q.write(frame); err != nil {
		q.broken = err
		return err
	}
	q.advance(e, content)
	q.active = len(q.open)
	q.bytes += n
	q.total += n
	q.peak = max(q.bytes, q.peak)
	q.pending++
	return nil
}

func (q *spool) waitLocked() {
	done := q.syncing
	q.mu.Unlock()
	<-done
	q.mu.Lock()
}

// While a flush is in flight other turns may append to the same file. The
// next waiter flushes those writes as one group. Rotation and close wait for
// the in-flight flush, and the reader sees only its original byte boundary.
func (q *spool) publishLocked(s *segment, goal int64) error {
	for s.durable < goal {
		if q.broken != nil {
			return q.broken
		}
		if q.syncing != nil {
			q.waitLocked()
			continue
		}
		if s != q.tail || q.file == nil {
			return errCorrupt
		}
		f, end := q.file, s.size
		q.syncing = make(chan struct{})
		q.mu.Unlock()
		err := syncData(f)
		q.mu.Lock()
		close(q.syncing)
		q.syncing = nil
		if err != nil {
			q.broken = err
			return err
		}
		q.publishedLocked(end)
	}
	return nil
}

func (q *spool) close() error {
	q.drainMu.Lock()
	defer q.drainMu.Unlock()
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return nil
	}
	q.closed = true
	for q.syncing != nil {
		q.waitLocked()
	}
	var err error
	if q.file != nil {
		err = errors.Join(q.syncLocked(), q.file.Close())
		q.file = nil
	}
	q.mu.Unlock()
	if q.broken == nil {
		err = errors.Join(err, q.reclaim(true))
	}
	return errors.Join(err, q.lock.Close())
}

type cursor struct {
	seg    *segment
	offset int64
}

// Take a snapshot of committed offsets. Never hold the writer mutex over any
// file reads, database commits or acknowledgment checkpoints.
func (q *spool) peek() ([][]byte, cursor, error) {
	q.mu.Lock()
	if q.pending == 0 {
		q.mu.Unlock()
		return nil, cursor{}, nil
	}
	var pos cursor
	var end int64
	for _, s := range q.segments {
		if s.offset < s.durable {
			pos = cursor{s, s.offset}
			end = s.durable
			break
		}
	}
	q.mu.Unlock()
	if pos.seg == nil {
		return nil, pos, nil
	}
	f, err := os.Open(pos.seg.path)
	if err != nil {
		return nil, pos, err
	}
	defer f.Close()
	var frames [][]byte
	size := 0
	for pos.offset < end && len(frames) < 64 {
		seq, frame, errRead := readRecord(f, pos.offset)
		if errRead != nil {
			return nil, pos, errRead
		}
		if seq != q.confirmed.seq+uint64(len(frames))+1 {
			return nil, pos, errCorrupt
		}
		if size > 0 && size+len(frame) > 4<<20 {
			break
		}
		size += len(frame)
		frames = append(frames, frame)
		pos.offset += int64(recordHeader + len(frame))
	}
	return frames, pos, nil
}

type deliverFunc func([][]byte) error

func (q *spool) drainOnce(deliver deliverFunc) (int, error) {
	q.drainMu.Lock()
	defer q.drainMu.Unlock()
	if err := q.reclaim(false); err != nil {
		return 0, err
	}
	frames, pos, err := q.peek()
	if err != nil || len(frames) == 0 {
		return 0, err
	}
	if err = deliver(frames); err != nil {
		return 0, err
	}
	for _, frame := range frames {
		p, errDecode := q.keys.decodePacket(frame)
		if errDecode != nil {
			return 0, errDecode
		}
		q.confirmed.advance(p.Event, p.Blocks)
	}
	q.mu.Lock()
	q.bytes -= pos.offset - pos.seg.offset
	q.pending -= len(frames)
	q.full = false
	pos.seg.offset = pos.offset
	q.mu.Unlock()
	return len(frames), q.reclaim(false)
}

func (q *spool) reclaim(force bool) error {
	q.mu.Lock()
	var dead []*segment
	for _, s := range q.segments {
		if s.offset < s.size || s.durable != s.size || (s == q.tail && q.file != nil) {
			break
		}
		dead = append(dead, s)
	}
	q.mu.Unlock()
	if !force && len(dead) == 0 {
		return nil
	}
	if err := q.checkpoint(); err != nil {
		return err
	}
	for _, seg := range dead {
		if err := os.Remove(seg.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	q.mu.Lock()
	q.segments = q.segments[len(dead):]
	q.mu.Unlock()
	return nil
}

func (q *spool) invalidate() error {
	q.drainMu.Lock()
	defer q.drainMu.Unlock()
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.pending != 0 || q.active != 0 {
		return errors.New("archive must be fully drained")
	}
	clear(q.known)
	q.order = nil
	clear(q.confirmed.known)
	q.confirmed.order = nil
	return q.checkpoint()
}
