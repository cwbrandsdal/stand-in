package archive

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestPrivateSocketCannotResumeInsideExcludedSession(t *testing.T) {
	r := Fixture(t)
	req := FixtureRequest(t.Context(), r)
	raw := []byte(`{"type":"response.create","session_id":"excluded","input":"private"}`)
	info, ok := session.ExtractSessionInfo(req.Header, raw, nil)
	if !ok || info.SessionID == "" {
		t.Fatal("missing fixture identity")
	}
	r.private = map[string]bool{r.keys.identifier("session", info.SessionID): true}
	s := NewSocket(req, "/v1/responses")
	if err := s.Begin(req, raw); err != nil {
		t.Fatal(err)
	}
	ctx := s.Context(req.Context())
	if Current(ctx) != nil {
		t.Fatal("excluded session captured")
	}
	if err := Advance(ctx, true); err != nil || Current(ctx) != nil {
		t.Fatal("automatic continuation escaped exclusion", err)
	}
	if next, err := QueuedContext(ctx, []byte(`{"type":"response.create","input":"still private"}`)); err != nil || Current(next) != nil {
		t.Fatal("queued private input", err)
	}
	s.End(true)
	req.Header.Set("X-Standin-Private", "")
	if r.Eligible(req) {
		t.Fatal("private header ignored")
	}
	if r.queue.pending != 0 {
		t.Fatal("private data enqueued")
	}
}

func TestSocketCursors(t *testing.T) {
	r := Fixture(t)
	req := FixtureRequest(t.Context(), r)
	socket := NewSocket(req, "/v1/responses")
	if err := socket.Begin(req, []byte(`{"type":"response.create","input":"one"}`)); err != nil {
		t.Fatal(err)
	}
	ctx := socket.Context(t.Context())
	first, firstID := StartExecution(ctx, uuid.NewString())
	send := func(ctx context.Context, body string) {
		t.Helper()
		if err := Provider(ctx, "codex", []byte(body), nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	send(ctx, `{"type":"response.create","input":"one"}`)
	created := []byte(`{"type":"response.created","response":{"id":"first"}}`)
	ProviderData(ctx, created, true)
	socket.Delivered(created, nil)
	if err := socket.Control([]byte(`{"type":"response.steer","input":"original"}`), []byte(`{"type":"response.steer","input":"modified"}`)); err != nil {
		t.Fatal(err)
	}
	queued := func(input string) *Turn {
		t.Helper()
		q, err := QueuedContext(ctx, []byte(input))
		if err != nil {
			t.Fatal(err)
		}
		send(q, input)
		return Current(q)
	}
	bad := queued(`{"type":"response.create","input":"rejected"}`)
	next := queued(`{"type":"response.create","input":"next","previous_response_id":"first"}`)
	rejected := RejectedContext(ctx)
	if Current(rejected) != bad || Current(ctx) != first {
		t.Fatal("pending rejection shifted the active cursor")
	}
	_, badID := StartExecution(rejected, uuid.NewString())
	failure := []byte(`{"type":"response.failed","response":{"id":"bad","status":"failed"}}`)
	ProviderData(rejected, failure, true)
	Report(rejected, usage.Record{RequestID: badID, Failed: true})
	socket.Delivered(failure, nil)
	done := []byte(`{"type":"response.completed","response":{"id":"first","output":[{"text":"one"}]}}`)
	ProviderData(ctx, done, true)
	if err := Advance(ctx, false); err != nil {
		t.Fatal(err)
	}
	bound, nextID := StartExecution(ctx, uuid.NewString())
	if bound != next || Current(ctx) != next {
		t.Fatal("successor was not bound")
	}
	created = []byte(`{"type":"response.created","response":{"id":"next"}}`)
	ProviderData(ctx, created, true)
	socket.Delivered(done, nil)
	socket.Delivered(created, nil)
	// This callback belongs to the finished first turn even though the
	// socket has advanced to the next response.
	first.Report(usage.Record{RequestID: firstID, Detail: usage.Detail{TokenBreakdown: usage.NewSubsetTokenBreakdown(25, 15, 0, 2, 1, 27)}})
	cancelled := []byte(`{"type":"response.cancelled","response":{"id":"next"}}`)
	ProviderData(ctx, cancelled, true)
	socket.Delivered(cancelled, nil)
	bound.Report(usage.Record{RequestID: nextID})
	socket.End(false)
	var reports, outputs, controls int
	owners := map[string]string{first.id: firstID, bad.id: badID, next.id: nextID}
	for _, rec := range r.ReplayFixture(t) {
		e := rec.Event
		if e.Kind == accounting || e.Kind == providerRequest {
			if owners[e.Turn] != e.Execution {
				t.Fatalf("execution moved to the wrong turn: %+v", e)
			}
		}
		switch e.Kind {
		case accounting:
			reports++
		case gap:
			t.Fatal("unexpected gap", e.Outcome)
		case clientEvents:
			if !bytes.Contains(rec.Content, []byte("original")) {
				t.Fatal("lost steering input")
			}
			controls++
		case clientOutput:
			outputs++
			expected := map[string]string{first.id: "response.completed", bad.id: "response.failed", next.id: "response.cancelled"}
			if !bytes.Contains(rec.Content, []byte(expected[e.Turn])) {
				t.Fatal("misassigned output", string(rec.Content))
			}
		}
	}
	if reports != 3 || outputs != 3 || controls != 1 || r.used.Load() != 0 {
		t.Fatal(reports, outputs, controls, r.used.Load())
	}
}

func TestRealtimeAndDisconnect(t *testing.T) {
	r := Fixture(t)
	relay := NewRelay(FixtureRequest(t.Context(), r), "/v1/realtime")
	frame := func(client bool, s string) {
		t.Helper()
		if err := relay.Frame(client, []byte(s), true); err != nil {
			t.Fatal(err)
		}
	}
	frame(true, `{"type":"conversation.item.create","item":{"content":"question"}}`)
	frame(true, `{"type":"response.create"}`)
	frame(false, `{"type":"response.output_text.delta","delta":"hello"}`)
	frame(false, `{"type":"response.done","response":{"id":"first","model":"fixture","status":"completed","usage":{"input_tokens":30,"input_token_details":{"cached_tokens":12},"output_tokens":4,"output_token_details":{"reasoning_tokens":2},"total_tokens":34}}}`)
	frame(true, `{"type":"response.create"}`)
	frame(false, `{"type":"response.failed","response":{"id":"second"}}`)
	frame(true, `{"type":"response.create"}`)
	frame(true, "")
	frame(false, `{"type":"response.output_text.delta","delta":"partial"}`)
	relay.Close()
	var outcomes []string
	var reports, gaps int
	for _, rec := range r.ReplayFixture(t) {
		e := rec.Event
		switch e.Kind {
		case accounting:
			if reports == 0 && (e.Usage == nil || e.Usage.TotalTokens != 34 || e.Usage.Input.CacheReadTokens != 12 || e.Usage.Output.ReasoningTokens != 2) {
				t.Fatal("realtime usage", e.Usage)
			}
			reports++
		case gap:
			gaps++
		case finish:
			outcomes = append(outcomes, e.Outcome)
		}
	}
	if reports != 2 || gaps != 1 || strings.Join(outcomes, ",") != "completed,failed,cancelled" || r.used.Load() != 0 {
		t.Fatal(reports, gaps, outcomes, r.used.Load())
	}
}

func TestBudgetsRetriesAndPartialDelivery(t *testing.T) {
	r := Fixture(t)
	req := FixtureRequest(t.Context(), r)
	begin := func(body []byte) *Turn {
		t.Helper()
		turn, err := r.Begin(req, "/v1/messages", "http", body)
		if err != nil || turn == nil {
			t.Fatal("begin", err)
		}
		return turn
	}
	r.maxBody = 256
	begin(bytes.Repeat([]byte("a"), 257)).Finish(413, false)
	r.memory = 256
	begin([]byte(`{"input":"too big for parse budget"}`)).Finish(200, false)
	r.memory = 8 << 20
	turn := begin([]byte(`{"input":"valid"}`))
	ctx := turn.Context(t.Context())
	_, id := StartExecution(ctx, uuid.NewString())
	if err := Provider(ctx, "claude", []byte(`{"input":"valid"}`), nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := EncodingRetry(ctx, 415); err != nil {
		t.Fatal(err)
	}
	ProviderData(ctx, []byte(`{"result":"works"}`), false)
	Report(ctx, usage.Record{RequestID: id})
	data := []byte("data: {\"delta\":\"part one\"}\n\ndata: {\"delta\":\"part two\"}\n\n")
	turn.Delivered(data, len(data)-7, io.ErrShortWrite, false)
	turn.Finish(200, false)
	var requests []event
	var gaps, reports int
	for _, rec := range r.ReplayFixture(t) {
		e := rec.Event
		switch e.Kind {
		case gap:
			gaps++
		case accounting:
			reports++
		case providerRequest:
			requests = append(requests, e)
		case clientOutput:
			if bytes.Contains(rec.Content, []byte("part two")) || !bytes.Contains(rec.Content, []byte("part one")) {
				t.Fatal("delivery boundary", string(rec.Content))
			}
		case finish:
			if e.Turn == turn.id && (e.Written != int64(len(data)-7) || e.Bytes != int64(len(data)) || e.Outcome != "partial") {
				t.Fatal("partial write", e)
			}
		}
	}
	if gaps != 3 || reports != 1 || len(requests) != 2 || requests[0].Root != requests[1].Root || requests[1].Request != 2 || r.used.Load() != 0 {
		t.Fatal("omission or retry", gaps, reports, requests, r.used.Load())
	}
	r.queue.limit = 1
	if turn, err := r.Begin(req, "/v1/messages", "http", []byte(`{}`)); err != nil || turn != nil || r.stats.skipped != 1 {
		t.Fatal("full queue should skip capture only", err)
	}
}
