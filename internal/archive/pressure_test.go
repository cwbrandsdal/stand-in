package archive

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestSQLiteFullSuspendsAndRecovers(t *testing.T) {
	r := Fixture(t)
	s := testStore(t, r.keys)
	q := r.queue
	ctx := t.Context()
	req := FixtureRequest(ctx, r)

	// Cap the real database at its current page count. A batch that splits
	// even one index page must fail without consuming host disk space.
	if _, err := s.db.ExecContext(ctx, "PRAGMA max_page_count=1"); err != nil {
		t.Fatal(err)
	}
	for i := range 32 {
		testConversation(t, q, fmt.Sprint(i))
	}
	pending := q.pending
	if n, err := q.shipBatch(ctx, s); n != 0 || !capacityError(err) || errors.Is(err, errFull) {
		t.Fatal("expected SQLite capacity failure", n, err)
	}
	if q.pending != pending || !q.full {
		t.Fatal("failed transaction advanced the journal or kept accepting work")
	}
	if turn, err := r.Begin(req, "/v1/messages", "http", []byte(`{}`)); err != nil || turn != nil || r.stats.skipped != 1 {
		t.Fatal("storage failure reached client or was not counted", err)
	}
	if _, err := s.db.ExecContext(ctx, "PRAGMA max_page_count=100000"); err != nil {
		t.Fatal(err)
	}
	if err := q.ship(ctx, s, false); err != nil || q.pending != 0 || q.full {
		t.Fatal("journal did not drain on recovery", err)
	}
	turn, err := r.Begin(req, "/v1/messages", "http", []byte(`{"input":"resumed"}`))
	if err != nil || turn == nil {
		t.Fatal("capture did not resume", err)
	}
	turn.Finish(200, false)
	if err = q.ship(ctx, s, false); err != nil {
		t.Fatal(err)
	}
	var count int
	if err = s.db.QueryRowContext(ctx, "SELECT count(*) FROM archive_turns WHERE state='completed'").Scan(&count); err != nil || count != 33 {
		t.Fatal("lost or duplicated a turn", count, err)
	}
	if err = s.Verify(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestFullArchiveStartup(t *testing.T) {
	ctx := t.Context()
	root := filepath.Join(t.TempDir(), "live")
	for name, value := range map[string]string{
		"DOMAIN_KEY": strings.Repeat("12", 32), "KEYS": "1=" + strings.Repeat("34", 32),
		"MODE": "record", "STREAM_POLICY": "buffered", "PAUSE_FILE": filepath.Join(root, "pause"),
		"DIR": root, "MAX_MIB": "256", "MIN_FREE_MIB": "1024", "EXCLUDE_SESSIONS": "",
	} {
		t.Setenv("STANDIN_ARCHIVE_"+name, value)
	}
	client, err := Fingerprint("client", strings.NewReader(TestPrincipal))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("STANDIN_ARCHIVE_CLIENTS", client)
	if err = Command(ctx, []string{"init"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	padding := filepath.Join(root, "padding")
	if err = os.WriteFile(padding, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Truncate(padding, 256<<20); err != nil {
		t.Fatal(err)
	}
	r, err := StartFromEnv(ctx)
	if err != nil || r == nil {
		t.Fatal("full archive prevented startup", err)
	}
	defer r.Close()
	if !r.store.space.blocked.Load() || r.CanBegin(FixtureRequest(ctx, r)) || r.stats.skipped != 1 {
		t.Fatal("unexpected admission over high-water mark")
	}
	if other, errStart := StartFromEnv(ctx); errStart == nil {
		_ = other.Close()
		t.Fatal("full archive bypassed the writer lock")
	}
	t.Setenv("STANDIN_ARCHIVE_KEYS", "1="+strings.Repeat("56", 32))
	if other, errStart := StartFromEnv(ctx); errStart == nil || !strings.Contains(errStart.Error(), "incorrect archive storage key") {
		_ = other.Close()
		t.Fatal("full archive hid an incorrect key", errStart)
	}
}

func TestCapacityRecheckWithEmptyQueue(t *testing.T) {
	r := Fixture(t)
	s := testStore(t, r.keys)
	d := &diskBudget{root: filepath.Dir(s.path), reserve: 1 << 60, limit: 1 << 30}
	r.queue.space, s.space = d, d
	req := FixtureRequest(t.Context(), r)
	if turn, err := r.Begin(req, "/v1/responses", "http", []byte(`{}`)); err != nil || turn != nil || !d.blocked.Load() {
		t.Fatal("free-space guard should pause only recording", err)
	}
	select {
	case <-r.queue.wake:
	default:
		t.Fatal("empty writer not notified")
	}
	if _, err := r.queue.shipBatch(t.Context(), s); !errors.Is(err, errFull) {
		t.Fatal("worker must retry even without pending records", err)
	}
	d.reserve = 0
	if _, err := r.queue.shipBatch(t.Context(), s); err != nil || d.blocked.Load() || !r.CanBegin(req) {
		t.Fatal("worker did not resume admission", err)
	}
	if r.queue.pending != 0 || r.used.Load() != 0 {
		t.Fatal("rejected input was retained")
	}
}

func TestCapacityLossDuringTurn(t *testing.T) {
	for _, stage := range []string{"provider", "retry", "response"} {
		t.Run(stage, func(t *testing.T) {
			r := Fixture(t)
			q := r.queue
			req := FixtureRequest(t.Context(), r)
			body := []byte(`{"input":"test"}`)
			turn, err := r.Begin(req, "/v1/messages", "http", body)
			if err != nil || turn == nil {
				t.Fatal(err)
			}
			ctx, cancel := turn.CancelOnFailure(req.Context())
			defer cancel()
			_, id := StartExecution(ctx, uuid.NewString())
			fill := func() { q.limit = q.bytes + reservePerTurn }
			if stage == "provider" {
				fill()
			}
			if err = Provider(ctx, "claude", body, nil, 0); err != nil {
				t.Fatal("provider dispatch stopped", err)
			}
			if stage == "retry" {
				fill()
			}
			if err = EncodingRetry(ctx, 415); err != nil {
				t.Fatal("encoding retry stopped", err)
			}
			data := []byte(`{"output":"answer"}`)
			ProviderData(ctx, data, false)
			turn.Delivered(data, len(data), nil, false)
			Report(ctx, usage.Record{RequestID: id, Detail: usage.Detail{TokenBreakdown: usage.NewSubsetTokenBreakdown(8, 4, 0, 1, 0, 9)}})
			if stage == "response" {
				fill()
			}
			turn.Finish(200, false)
			if ctx.Err() != nil || r.broken.Load() || !turn.storageLost || r.stats.interrupted != 1 || r.stats.skipped != 0 {
				t.Fatal("capture loss affected request context or counters", ctx.Err())
			}
			if q.active != 0 || r.used.Load() != 0 {
				t.Fatal("turn or memory left reserved")
			}
			records := r.ReplayFixture(t)
			last := records[len(records)-1].Event
			if last.Kind != finish || last.Outcome != "interrupted" || last.Status != 200 || last.Written != int64(len(data)) || r.stats.tokens != 9 {
				t.Fatalf("completion or usage lost: %+v", last)
			}
		})
	}
}

func TestPhysicalCapacityFailureStaysIsolated(t *testing.T) {
	if capacityError(errCorrupt) || capacityError(os.ErrPermission) || capacityError(context.Canceled) {
		t.Fatal("non-capacity error hidden")
	}
	for _, cause := range []error{syscall.ENOSPC, syscall.EDQUOT} {
		r := Fixture(t)
		req := FixtureRequest(t.Context(), r)
		turn, err := r.Begin(req, "/v1/responses", "http", []byte(`{}`))
		if err != nil || turn == nil {
			t.Fatal(err)
		}
		ctx, cancel := turn.CancelOnFailure(req.Context())
		r.queue.broken = &os.PathError{Op: "write", Path: "journal", Err: cause}
		if err = Provider(ctx, "codex", []byte(`{}`), nil, 0); err != nil || ctx.Err() != nil {
			t.Fatal("write failure reached provider", err, ctx.Err())
		}
		turn.Finish(200, false)
		cancel()
		if next, errNext := r.Begin(req, "/v1/responses", "http", nil); next != nil || errNext != nil || r.stats.skipped != 1 || r.stats.interrupted != 1 {
			t.Fatal("unsafe journal was reused or subsequent request failed", errNext)
		}
	}
}

func TestSocketCapacityLoss(t *testing.T) {
	r := Fixture(t)
	req := FixtureRequest(t.Context(), r)
	s := NewSocket(req, "/v1/responses")
	input := []byte(`{"type":"response.create","input":"first"}`)
	if err := s.Begin(req, input); err != nil {
		t.Fatal(err)
	}
	ctx := s.Context(req.Context())
	if err := Provider(ctx, "codex", input, nil, 0); err != nil {
		t.Fatal(err)
	}
	r.queue.limit = r.queue.bytes + reservePerTurn
	control := []byte(`{"type":"response.steer","input":"steer"}`)
	if err := Control(ctx, control, control); err != nil || !Current(ctx).storageLost {
		t.Fatal("control frame interrupted the socket", err)
	}
	queued, err := QueuedContext(ctx, []byte(`{"type":"response.create","input":"excluded"}`))
	if err != nil || Current(queued) != nil || Provider(queued, "codex", input, nil, 0) != nil {
		t.Fatal("blocked queued request reached the recorder", err)
	}
	if err = Advance(ctx, false); err != nil || Current(ctx) != nil {
		t.Fatal("lost queued socket cursor", err)
	}
	s.Delivered([]byte(`{"type":"response.completed"}`), nil)
	s.Delivered([]byte(`{"type":"response.created"}`), nil)
	s.Delivered([]byte(`{"type":"response.completed"}`), nil)
	records := r.ReplayFixture(t)
	if r.stats.skipped != 1 || r.stats.interrupted != 1 || r.used.Load() != 0 || r.queue.active != 0 ||
		len(records) != 3 || records[2].Event.Outcome != "interrupted" {
		t.Fatal("unexpected record or unreleased turn")
	}
	// Skipping capture can also skip the session exclusion check. The
	// existing connection must stay private when capacity returns.
	r.queue.limit = 64 << 20
	if !r.CanBegin(req) || Advance(ctx, true) != nil || Current(ctx) != nil {
		t.Fatal("automatic continuation escaped exclusion on recovery")
	}
	s.End(false)
}

func TestRealtimeCapacityLoss(t *testing.T) {
	r := Fixture(t)
	req := FixtureRequest(t.Context(), r)
	relay := NewRelay(req, "/v1/realtime")
	input := []byte(`{"type":"response.create"}`)
	if err := relay.Frame(true, input, true); err != nil {
		t.Fatal(err)
	}
	r.queue.limit = r.queue.bytes + reservePerTurn
	if err := relay.Frame(false, []byte(`{"type":"response.done","response":{"status":"completed"}}`), true); err != nil {
		t.Fatal("realtime response failed", err)
	}
	if err := relay.Frame(true, input, true); err != nil || !relay.suppressed {
		t.Fatal("new realtime turn failed or was captured", err)
	}
	relay.Close()
	records := r.ReplayFixture(t)
	if r.stats.skipped != 1 || r.stats.interrupted != 1 || r.used.Load() != 0 || r.queue.active != 0 ||
		len(records) != 3 || records[2].Event.Outcome != "interrupted" {
		t.Fatal("unexpected record or unreleased turn")
	}
}
