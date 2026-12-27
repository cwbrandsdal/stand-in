package archive

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// Relay covers the direct Realtime and sideband sockets, which bypass model
// executors. Group input events up to each terminal response. Binary media and
// traffic on a separate peer connection never masquerade as JSON transcripts.
type Relay struct {
	mu         sync.Mutex
	recorder   *Recorder
	req        *http.Request
	route      string
	turn       *Turn
	input      wire
	start      time.Time
	suppressed bool
}

func NewRelay(req *http.Request, route string) *Relay {
	r := FromContext(req.Context())
	if !r.Eligible(req) {
		return nil
	}
	return &Relay{recorder: r, req: req, route: route}
}

func (r *Relay) Limit() int64 { return r.recorder.BodyLimit() }

func (r *Relay) Frame(fromClient bool, p []byte, delivered bool) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.suppressed {
		return nil
	}
	if r.turn == nil {
		t, err := r.recorder.Begin(r.req, r.route, "realtime", nil)
		if err != nil || t == nil {
			r.suppressed = true
			return err
		}
		t.execution = uuid.NewString()
		t.request = 1
		r.turn = t
		r.start = time.Now().UTC()
	}
	t := r.turn
	if len(p) == 0 {
		t.Gap("realtime_binary")
		return nil
	}
	if fromClient {
		r.input.attempted += int64(len(p))
		r.input.add(t.r, p, true, false)
		if !delivered {
			t.Gap("realtime_upstream_write")
		}
		return nil
	}
	ctx := t.Context(context.Background())
	ProviderData(ctx, p, true)
	n := len(p)
	if !delivered {
		n = 0
	}
	t.Delivered(p, n, nil, true)
	kind := ojson.GetBytesNoCopy(p, "type").Str
	switch kind {
	case "response.done", "response.completed", "response.failed", "response.cancelled", "response.incomplete":
		response := ojson.GetBytesNoCopy(p, "response")
		u := response.Get("usage")
		status := response.Get("status").Str
		rec := usage.Record{RequestID: t.execution, Provider: "codex", Model: response.Get("model").Str, Stream: true, RequestedAt: r.start, Failed: status == "failed" || kind == "response.failed"}
		if u.Exists() {
			cached, reasoning := u.Get("input_token_details.cached_tokens"), u.Get("output_token_details.reasoning_tokens")
			if !cached.Exists() {
				cached = u.Get("input_tokens_details.cached_tokens")
			}
			if !reasoning.Exists() {
				reasoning = u.Get("output_tokens_details.reasoning_tokens")
			}
			rec.Detail.TokenBreakdown = usage.NewPartialSubsetTokenBreakdown(u.Get("input_tokens").Int(), cached.Int(), 0, u.Get("output_tokens").Int(), reasoning.Int(), u.Get("total_tokens").Int())
		}
		Report(ctx, rec)
		code := 200
		if rec.Failed {
			code = 500
		}
		r.finish(code, !delivered || status == "cancelled" || status == "incomplete" || kind == "response.cancelled" || kind == "response.incomplete")
	}
	return nil
}

func (r *Relay) finish(code int, cancelled bool) {
	if r.turn == nil {
		return
	}
	t := r.turn
	t.mu.Lock()
	t.flush(clientEvents, &r.input)
	t.mu.Unlock()
	t.Finish(code, cancelled)
	r.turn = nil
}

func (r *Relay) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.finish(200, true)
}
