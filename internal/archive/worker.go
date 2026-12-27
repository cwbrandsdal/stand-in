package archive

import (
	"context"
	"time"

	log "github.com/sirupsen/logrus"
)

// Drain in journal order. Only a durable SQLite commit acknowledges a batch.
// With follow=false this is the offline recovery command.
func (q *spool) ship(ctx context.Context, s *Store, follow bool) error {
	backoff := time.Second
	for ctx.Err() == nil {
		n, err := q.drainOnce(func(frames [][]byte) error { return s.ingest(ctx, frames) })
		if err != nil {
			if !follow {
				return err
			}
			if ctx.Err() == nil {
				q.mu.Lock()
				backlog, pending := q.bytes, q.pending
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
