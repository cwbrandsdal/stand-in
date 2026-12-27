package archive

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func testStore(t testing.TB, k *Keys) *Store {
	t.Helper()
	root := filepath.Join(t.TempDir(), "archive")
	s, err := openStore(t.Context(), root, k, 16, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if errClose := s.Close(); errClose != nil {
			t.Error(errClose)
		}
	})
	return s
}

func queueDocument(t testing.TB, q *spool, e event, raw []byte) event {
	t.Helper()
	b := newBuilder(q.keys)
	e.Root = b.document(raw).String()
	if b.err != nil {
		t.Fatal(b.err)
	}
	if err := q.append(e, b.added); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestBufferedPackRotation(t *testing.T) {
	k := testKeys(t)
	// Start one byte below the cap using a sparse file. Both short
	// frames require the buffered writer to flush before they can be read.
	w := &packWriter{keys: k, dir: t.TempDir(), name: uuid.NewString(), size: packLimit - 1}
	defer w.close()
	path := filepath.Join(w.dir, w.name+".pack")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, w.size); err != nil {
		t.Fatal(err)
	}
	b := newBuilder(k)
	first := b.content(textBlock, []byte("before rotation"))
	second := b.content(textBlock, []byte("after rotation"))
	a, err := w.append(first, b.added[first])
	if err != nil {
		t.Fatal(err)
	}
	z, err := w.append(second, b.added[second])
	if err != nil || a.pack == z.pack || z.offset != 0 {
		t.Fatal("expected a fresh pack", err)
	}
	if err = w.close(); err != nil {
		t.Fatal(err)
	}
	r := &packReader{dir: w.dir, keys: k}
	defer r.close()
	for id, loc := range map[ID]location{first: a, second: z} {
		if data, errRead := r.read(id, loc); errRead != nil || !bytes.Equal(data, b.added[id]) {
			t.Fatal("unflushed pack", errRead)
		}
	}
}

func TestStoreIdempotence(t *testing.T) {
	k := testKeys(t)
	s := testStore(t, k)
	q := testSpool(t, filepath.Join(t.TempDir(), "archive.db"), k)
	ctx := t.Context()
	turn := uuid.NewString()
	first := testEvent(turn, clientRequest, 1)
	first.Session = k.identifier("session", "s")
	first.Route = "/v1/responses"
	raw := []byte(`{"input":[{"role":"user","content":"a shared prompt"}]}`)
	first = queueDocument(t, q, first, raw)
	report := testEvent(turn, accounting, 2)
	report.Execution = uuid.NewString()
	report.Started = time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	detail := usage.NewSubsetTokenBreakdown(100, 90, 0, 14, 7, 114)
	report.Usage = &detail
	report.UsageSource = "provider"
	report.Outcome = "ok"
	if err := q.append(report, nil); err != nil {
		t.Fatal(err)
	}
	last := testEvent(turn, finish, 3)
	last.Outcome = "completed"
	last.Response = k.identifier("response", "r")
	if err := q.append(last, nil); err != nil {
		t.Fatal(err)
	}
	upload := func(batch [][]byte) error { return s.ingest(ctx, batch) }
	ackLost := errors.New("lost acknowledgment")
	if _, err := q.drainOnce(func(batch [][]byte) error {
		if errUpload := upload(batch); errUpload != nil {
			return errUpload
		}
		return ackLost
	}); !errors.Is(err, ackLost) {
		t.Fatal(err)
	}
	if q.pending != 3 {
		t.Fatal("acknowledged prematurely")
	}
	if n, err := q.drainOnce(upload); err != nil || n != 3 {
		t.Fatalf("retry: %d %v", n, err)
	}
	var count, total, reasoning int64
	if err := s.db.QueryRowContext(ctx, `SELECT count(*),sum(total_tokens),sum(reasoning_tokens) FROM archive_executions`).Scan(&count, &total, &reasoning); err != nil || count != 1 || total != 114 || reasoning != 7 {
		t.Fatalf("wrong accounting: %d %d %d %v", count, total, reasoning, err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM archive_blocks`).Scan(&count); err != nil || count < 2 {
		t.Fatalf("no blocks: %d %v", count, err)
	}
	initialCount := count
	if err := q.invalidate(); err != nil {
		t.Fatal(err)
	}
	next := testEvent(uuid.NewString(), clientRequest, 1)
	next.Previous = last.Response
	next = queueDocument(t, q, next, raw)
	if next.Root != first.Root {
		t.Fatal("unstable root")
	}
	if _, err := q.drainOnce(upload); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM archive_blocks`).Scan(&count); err != nil || count != initialCount {
		t.Fatal("duplicate blocks after cold restart")
	}
	var parent string
	if err := s.db.QueryRowContext(ctx, `SELECT parent_turn FROM archive_lineage WHERE id=?`, next.Turn).Scan(&parent); err != nil || parent != turn {
		t.Fatalf("lineage: %s %v", parent, err)
	}
	t.Logf("unique blocks=%d, total usage=%d", count, total)
	var out bytes.Buffer
	if err := s.Export(ctx, turn, &out); err != nil {
		t.Fatal(err)
	}
	assertJSON(t, raw, []byte(ojson.GetBytesNoCopy(out.Bytes(), "content").Raw))
	if err := s.Verify(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestLineageIndexAndMissingParent(t *testing.T) {
	ctx := t.Context()
	k := testKeys(t)
	q := testSpool(t, filepath.Join(t.TempDir(), "queue"), k)
	s := testStore(t, k)
	parent := k.identifier("response", "same")
	for range 2 {
		turn := uuid.NewString()
		if err := q.append(testEvent(turn, clientRequest, 1), nil); err != nil {
			t.Fatal(err)
		}
		end := testEvent(turn, finish, 2)
		end.Response = parent
		if err := q.append(end, nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []string{"missing", "ambiguous"} {
		e := testEvent(uuid.NewString(), clientRequest, 1)
		e.Previous = parent
		if want == "missing" {
			e.Previous = k.identifier("response", "never recorded")
		}
		e.Route = "/v1/responses/compact"
		if err := q.append(e, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := q.drainOnce(func(frames [][]byte) error { return s.ingest(ctx, frames) }); err != nil {
			t.Fatal(err)
		}
		var ancestry string
		var compacted, unresolved bool
		if err := s.db.QueryRowContext(ctx, "SELECT ancestry,compacted,parent_turn IS NULL FROM archive_lineage WHERE id=?", e.Turn).Scan(&ancestry, &compacted, &unresolved); err != nil || ancestry != want || !compacted || !unresolved {
			t.Fatal("incorrect lineage", want, ancestry, err)
		}
	}
	rows, err := s.db.QueryContext(ctx, "EXPLAIN QUERY PLAN SELECT * FROM archive_lineage WHERE id=?", uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var text strings.Builder
	for rows.Next() {
		var id, parent, unused int
		var step string
		if err = rows.Scan(&id, &parent, &unused, &step); err != nil {
			t.Fatal(err)
		}
		text.WriteString(step + "\n")
	}
	if rows.Err() != nil || strings.Contains(text.String(), "SCAN t") || !strings.Contains(text.String(), "archive_response") {
		t.Fatalf("unindexed ancestry query: %v %s", rows.Err(), text.String())
	}
}
