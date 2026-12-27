package archive

import (
	"context"
	"net/http"
	"sync"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
)

// Socket follows the same FIFO create ordering as the Codex duplex executor.
// Provider reads can lead downstream delivery. Move the two cursors separately.
type Socket struct {
	mu               sync.Mutex
	r                *Recorder
	route            string
	req              *http.Request
	provider, output *Turn
	pending          []*Turn
	ready            []*Turn
	rejected         []*Turn
	suppressed       bool
}

func NewSocket(req *http.Request, route string) *Socket {
	r := FromContext(req.Context())
	if !r.Eligible(req) {
		return nil
	}
	return &Socket{r: r, route: route}
}

func (s *Socket) Begin(req *http.Request, payload []byte) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t, err := s.beginLocked(req, "websocket", payload)
	if err != nil {
		return err
	}
	s.req = req
	s.output, s.provider = t, t
	return nil
}

// Later frames can reference excluded provider-side state without resending
// a session identifier. Keep the connection private until it is reopened.
func (s *Socket) beginLocked(req *http.Request, transport string, payload []byte) (*Turn, error) {
	if s.suppressed {
		return nil, nil
	}
	t, err := s.r.Begin(req, s.route, transport, payload)
	if err == nil && t == nil {
		s.suppressed = true
	}
	return t, err
}

func (s *Socket) Context(ctx context.Context) context.Context {
	if s == nil {
		return ctx
	}
	return context.WithValue(ctx, turnKey{}, s)
}

func (s *Socket) current() *Turn {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.provider
}

// Control retains the original input and any separately translated upstream
// payload without splitting an in-progress response into two redaction lanes.
func (s *Socket) Control(input, upstream []byte) error {
	t := s.current()
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || t.storageLost {
		return nil
	}
	write := func(kind string, p []byte) error {
		b := t.r.builder(len(p))
		defer b.release()
		root := b.document(p)
		if b.err != nil {
			return t.omission(kind, b.err)
		}
		e := event{Kind: kind, Request: t.request, Execution: t.execution, Bytes: int64(len(p)), Root: root.String(), Outcome: "control"}
		if kind == providerRequest {
			e.Provider = "codex"
		}
		return t.commit(e, b)
	}
	if err := write(clientEvents, input); err != nil {
		return err
	}
	if len(upstream) > 0 {
		return write(providerRequest, upstream)
	}
	return nil
}

func Control(ctx context.Context, input, upstream []byte) error {
	s, _ := ctx.Value(turnKey{}).(*Socket)
	return s.Control(input, upstream)
}

func (s *Socket) End(cancelled bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	active := s.output
	all := append([]*Turn{s.provider}, s.pending...)
	all = append(all, s.ready...)
	all = append(all, s.rejected...)
	s.pending, s.ready, s.rejected = nil, nil, nil
	s.output, s.provider, s.req = nil, nil, nil
	s.mu.Unlock()
	active.Finish(200, cancelled)
	for _, t := range all {
		t.Finish(200, true)
	}
}

// QueuedContext gives each authorized create a private context before its
// upstream write, even if an earlier response is still active.
func QueuedContext(ctx context.Context, payload []byte) (context.Context, error) {
	s, _ := ctx.Value(turnKey{}).(*Socket)
	if s == nil {
		return ctx, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t, err := s.beginLocked(s.req, "websocket", payload)
	if err != nil {
		return ctx, err
	}
	// A queued request reaches the provider before its reporter exists.
	// Reserve the UUID now so the matching reporter can claim it later.
	if t != nil {
		t.execution = uuid.NewString()
		t.reservedExecution = true
	}
	s.pending = append(s.pending, t)
	return context.WithValue(ctx, turnKey{}, t), nil
}

// RejectedContext consumes the same queued create as the duplex executor
// without replacing the still-running response's provider or output cursor.
func RejectedContext(ctx context.Context) context.Context {
	s, _ := ctx.Value(turnKey{}).(*Socket)
	if s == nil {
		return ctx
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var t *Turn
	if len(s.pending) > 0 {
		t, s.pending = s.pending[0], s.pending[1:]
		s.rejected = append(s.rejected, t)
	}
	return context.WithValue(ctx, turnKey{}, t)
}

// WithoutTurn lets a transport perform its existing diagnostics before the
// associated turn is known. The caller records the frame after correlation.
func WithoutTurn(ctx context.Context) context.Context {
	if ctx.Value(turnKey{}) == nil {
		return ctx
	}
	return context.WithValue(ctx, turnKey{}, (*Turn)(nil))
}

// Advance is called by the upstream reader, never by a speculative writer.
func Advance(ctx context.Context, automatic bool) error {
	s, _ := ctx.Value(turnKey{}).(*Socket)
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var t *Turn
	if automatic {
		var err error
		t, err = s.beginLocked(s.req, "automatic", nil)
		if err != nil {
			return err
		}
	} else if len(s.pending) > 0 {
		t, s.pending = s.pending[0], s.pending[1:]
	} else {
		return errInvalid
	}
	s.provider = t
	s.ready = append(s.ready, t)
	return nil
}

func (s *Socket) Delivered(payload []byte, err error) {
	if s == nil {
		return
	}
	kind := ojson.GetBytesNoCopy(payload, "type").Str
	s.mu.Lock()
	t := s.output
	var prior *Turn
	if len(s.rejected) > 0 && (kind == "response.failed" || kind == "error") {
		t, s.rejected = s.rejected[0], s.rejected[1:]
	} else if len(s.ready) > 0 && (kind == "response.created" || kind == "response.failed" || kind == "error") {
		prior = s.output
		t, s.ready = s.ready[0], s.ready[1:]
		s.output = t
	}
	s.mu.Unlock()
	prior.Finish(200, true)
	if t == nil {
		return
	}
	if err != nil {
		t.Delivered(payload, 0, err, true)
		t.Finish(0, true)
		return
	}
	t.Delivered(payload, len(payload), nil, true)
	switch kind {
	case "response.completed", "response.done":
		t.Finish(200, false)
	case "response.cancelled", "response.incomplete":
		t.Finish(200, true)
	case "response.failed", "error":
		t.Finish(500, false)
	}
}
