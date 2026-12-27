package archive

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
)

func testConversation(t *testing.T, q *spool, name string) event {
	t.Helper()
	e := testEvent(uuid.NewString(), clientRequest, 1)
	e.Session = q.keys.identifier("session", name)
	e = queueDocument(t, q, e, mustJSON(t, map[string]any{"messages": []string{"shared text", name}}))
	end := testEvent(e.Turn, finish, 2)
	end.Outcome = "completed"
	if err := q.append(end, nil); err != nil {
		t.Fatal(err)
	}
	return e
}

type exportSink func([]byte) (int, error)

func (f exportSink) Write(p []byte) (int, error) { return f(p) }

func TestExportAllowsIngestion(t *testing.T) {
	ctx := t.Context()
	k := testKeys(t)
	s := testStore(t, k)
	q := testSpool(t, filepath.Join(t.TempDir(), "queue"), k)
	first := testConversation(t, q, "first")
	if err := q.ship(ctx, s, false); err != nil {
		t.Fatal(err)
	}
	cli, err := openStore(ctx, filepath.Dir(s.path), k, 4, false)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	if _, err = s.db.ExecContext(ctx, "PRAGMA busy_timeout=0"); err != nil {
		t.Fatal(err)
	}
	second := testConversation(t, q, "second")
	// Require a new commit during the export itself, without waiting for
	// an arbitrary interval or relying on goroutine scheduling.
	var out bytes.Buffer
	err = cli.Export(ctx, first.Turn, exportSink(func(p []byte) (int, error) {
		if out.Len() == 0 {
			if errShip := q.ship(ctx, s, false); errShip != nil {
				return 0, errShip
			}
		}
		return out.Write(p)
	}))
	if err != nil || q.pending != 0 || !bytes.Contains(out.Bytes(), []byte("first")) || bytes.Contains(out.Bytes(), []byte("second")) {
		t.Fatal("export blocked or mixed with new writes", err)
	}
	out.Reset()
	if err = cli.Export(ctx, second.Turn, &out); err != nil || !bytes.Contains(out.Bytes(), []byte("second")) {
		t.Fatal("new turn was not committed", err)
	}
}

func TestDeleteRestoreAndRotation(t *testing.T) {
	ctx := t.Context()
	k := testKeys(t)
	s := testStore(t, k)
	backup := testStore(t, k)
	q := testSpool(t, filepath.Join(t.TempDir(), "queue.db"), k)
	a := testConversation(t, q, "a")
	b := testConversation(t, q, "b")
	frames, _, err := q.peek()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = q.drainOnce(func(batch [][]byte) error { return s.ingest(ctx, batch) }); err != nil {
		t.Fatal(err)
	}
	if err = backup.ingest(ctx, frames); err != nil {
		t.Fatal(err)
	}
	if err = q.invalidate(); err != nil {
		t.Fatal(err)
	}
	if n, errDelete := s.Delete(ctx, a.Session, time.Time{}); errDelete != nil || n != 1 {
		t.Fatalf("deleted %d %v", n, errDelete)
	}
	var tombstones bytes.Buffer
	if err = s.Tombstones(ctx, &tombstones); err != nil {
		t.Fatal(err)
	}
	if err = backup.RestoreDeletions(ctx, &tombstones); err != nil {
		t.Fatal(err)
	}
	rotated, err := NewKeys(k.domain, 2, map[uint32][32]byte{1: {2}, 2: {7}})
	if err != nil {
		t.Fatal(err)
	}
	for _, store := range []*Store{s, backup} {
		if err = store.ingest(ctx, frames); err != nil {
			t.Fatal(err)
		}
		store.keys = rotated
		if err = store.Compact(ctx, 0); err != nil {
			t.Fatal(err)
		}
		store.keys, err = NewKeys(k.domain, 2, map[uint32][32]byte{2: {7}})
		if err != nil {
			t.Fatal(err)
		}
		if err = store.Verify(ctx); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err = store.Export(ctx, a.Turn, &out); !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("deleted content visible")
		}
		if err = store.Export(ctx, b.Turn, &out); err != nil || !bytes.Contains(out.Bytes(), []byte("shared text")) {
			t.Fatal("shared block lost", err)
		}
		if n, errExpire := store.Delete(ctx, "", time.Now().Add(time.Hour)); errExpire != nil || n != 1 {
			t.Fatal("expiration", errExpire)
		}
		if err = store.Compact(ctx, 0); err != nil {
			t.Fatal(err)
		}
		files, errGlob := filepath.Glob(filepath.Join(store.dir, "*.pack"))
		if errGlob != nil || len(files) != 0 {
			t.Fatalf("unreferenced packs: %d", len(files))
		}
	}
}

func TestWorkerRollbackAndCorruption(t *testing.T) {
	ctx := t.Context()
	k := testKeys(t)
	s := testStore(t, k)
	q := testSpool(t, filepath.Join(t.TempDir(), "queue.db"), k)
	a := testConversation(t, q, "a")
	deliver := func(batch [][]byte) error { return s.ingest(ctx, batch) }
	if _, err := q.drainOnce(deliver); err != nil {
		t.Fatal(err)
	}
	b := testConversation(t, q, "b")
	frames, _, err := q.peek()
	if err != nil {
		t.Fatal(err)
	}
	bad := testEvent(b.Turn, finish, 3)
	raw, err := packEvent(bad, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	failed, err := k.seal("queue", raw)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.ingest(ctx, [][]byte{frames[0], failed}); err == nil {
		t.Fatal("missing sequence accepted")
	}
	var count int
	if err = s.db.QueryRowContext(ctx, "SELECT count(*) FROM archive_turns").Scan(&count); err != nil || count != 1 {
		t.Fatal("dangling metadata", err)
	}
	if _, err = q.drainOnce(deliver); err != nil {
		t.Fatal(err)
	}
	if err = s.Verify(ctx); err != nil {
		t.Fatal(err)
	}
	var name string
	if err = s.db.QueryRowContext(ctx, "SELECT active_pack FROM archive_state").Scan(&name); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.dir, name+".pack")
	raw, err = os.ReadFile(path)
	if err != nil || bytes.Contains(raw, []byte("shared text")) {
		t.Fatal("plaintext pack")
	}
	raw[41] ^= 1
	if err = os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err = s.Verify(ctx); err == nil {
		t.Fatal("tamper accepted")
	}
	if err = s.Export(context.Background(), a.Turn, &bytes.Buffer{}); err == nil {
		t.Fatal("corrupt content readable")
	}
}
