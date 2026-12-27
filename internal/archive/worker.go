package archive

import (
	"context"
	"time"

	log "github.com/sirupsen/logrus"
)

func (q *spool) shipBatch(ctx context.Context, s *Store) (int, error) {
	n, err := q.drainOnce(func(frames [][]byte) error { return s.ingest(ctx, frames) })
	if err != nil && storageCapacityError(err, s.dir) {
		// SQLite or a pack write may run out of space after the budget
		// check passed. Keep admissions stopped until a successful commit.
		q.mu.Lock()
		q.full = q.pending != 0
		q.mu.Unlock()
	}
	if err == nil && n == 0 && s.space != nil && s.space.blocked.Load() {
		err = s.space.check(2 << 20)
	}
	return n, err
}

// Drain in journal order. Only a durable SQLite commit acknowledges a batch.
// With follow=false this is the offline recovery command.
func (q *spool) ship(ctx context.Context, s *Store, follow bool) error {
	backoff := time.Second
	retrying := false
	for ctx.Err() == nil {
		n, err := q.shipBatch(ctx, s)
		if err != nil {
			if !follow {
				return err
			}
			if ctx.Err() == nil {
				q.mu.Lock()
				backlog, pending := q.bytes, q.pending
				retrying = q.atCapacityLocked()
				q.mu.Unlock()
				log.WithFields(log.Fields{"operation": "conversation_archive", "queue_bytes": backlog, "queue_records": pending}).Error("archive: local commit unavailable, retaining queue")
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, time.Minute)
			continue
		}
		if retrying {
			q.mu.Lock()
			retrying = q.atCapacityLocked()
			q.mu.Unlock()
			if !retrying {
				log.WithField("operation", "conversation_archive").Info("archive: storage available, resuming capture")
			}
		}
		backoff = time.Second
		if n > 0 {
			continue
		}
		if !follow {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-q.wake:
		}
		// Coalesce small admissions without ever delaying a client write.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
	return ctx.Err()
}
