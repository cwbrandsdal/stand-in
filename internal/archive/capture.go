package archive

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
)

type recorderKey struct{}
type turnKey struct{}

func (r *Recorder) Context(ctx context.Context) context.Context {
	if r == nil {
		return ctx
	}
	return context.WithValue(ctx, recorderKey{}, r)
}

func FromContext(ctx context.Context) *Recorder {
	if ctx == nil {
		return nil
	}
	r, _ := ctx.Value(recorderKey{}).(*Recorder)
	return r
}

func Current(ctx context.Context) *Turn {
	if ctx == nil {
		return nil
	}
	switch v := ctx.Value(turnKey{}).(type) {
	case *Turn:
		return v
	case *Socket:
		return v.current()
	}
	return nil
}

func Inherit(ctx, source context.Context) context.Context {
	if source != nil && ctx.Value(turnKey{}) == nil {
		if parent := source.Value(turnKey{}); parent != nil {
			return context.WithValue(ctx, turnKey{}, parent)
		}
	}
	return ctx
}

func (t *Turn) Context(ctx context.Context) context.Context {
	if t == nil {
		return ctx
	}
	return context.WithValue(ctx, turnKey{}, t)
}

type Turn struct {
	mu                      sync.Mutex
	r                       *Recorder
	id                      string
	seq                     int64
	request                 int
	execution               string
	reservedExecution       bool
	automatic               bool
	lastProvider            event
	upstream                wire
	downstream              wire
	responseID              string
	failed, closed, partial bool
	storageLost             bool
	status                  int
	cancel                  context.CancelFunc
}

// Drop an entire over-limit view with an explicit gap, never an unmarked
// truncated document.
type wire struct {
	body               []byte
	frames             [][]byte
	attempted, written int64
	held               int
	gap                string
}

func (w *wire) add(r *Recorder, p []byte, frame, line bool) {
	if len(p) == 0 || w.gap != "" {
		return
	}
	size := len(p)
	if frame {
		size += 24
	}
	if line {
		size++
	}
	if (frame && len(w.body) > 0) || (!frame && len(w.frames) > 0) {
		w.gap = "mixed_framing"
		return
	}
	if w.held+size > r.maxBody || len(w.frames) >= maxBlocks || !r.reserve(size) {
		w.gap = "buffer_limit"
		return
	}
	w.held += size
	if frame {
		w.frames = append(w.frames, bytes.Clone(p))
		return
	}
	w.body = append(w.body, p...)
	if line {
		w.body = append(w.body, '\n')
	}
}

func (r *Recorder) Eligible(req *http.Request) bool {
	return r != nil && req != nil && len(req.Header.Values("X-Standin-Private")) == 0 && r.allowed(usage.APIKeyFromContext(req.Context()))
}

// CanBegin also runs before HTTP body buffering, so a full archive adds
// no body copies. The journal checks admission again at the actual append.
func (r *Recorder) CanBegin(req *http.Request) bool {
	if !r.Eligible(req) {
		return false
	}
	if q := r.queue; q != nil {
		q.mu.Lock()
		full := q.atCapacityLocked()
		q.mu.Unlock()
		if full {
			r.noteCapacityLoss(false)
			return false
		}
	}
	return true
}

func (r *Recorder) Begin(req *http.Request, route, transport string, body []byte) (*Turn, error) {
	return r.begin(req, route, transport, body, int64(len(body)), nil)
}

// BeginOversize records only the gap for the input. The original reader is
// left available to the handler, including multipart or chunked uploads.
func (r *Recorder) BeginOversize(req *http.Request, route string, n int64) (*Turn, error) {
	return r.begin(req, route, "http", nil, max(n, 0), errLimit)
}

func (r *Recorder) begin(req *http.Request, route, transport string, body []byte, received int64, omitted error) (*Turn, error) {
	if !r.CanBegin(req) {
		return nil, nil
	}
	b := r.builder(len(body))
	defer b.release()
	if omitted != nil {
		b.err = omitted
	}
	var sid, parent string
	// If there is insufficient room to establish session privacy, never
	// capture subsequent provider or client data for that request.
	if b.err != nil && len(r.private) != 0 {
		return nil, nil
	}
	metadata := body
	if b.err != nil {
		metadata = nil
	}
	if info, ok := session.ExtractSessionInfo(req.Header, metadata, nil); ok {
		sid = r.keys.identifier("session", info.SessionID)
		parent = r.keys.identifier("session", info.ParentSessionID)
		if len(r.private) > 0 {
			if r.private[r.keys.identifier("session", info.RootSessionID)] {
				return nil, nil
			}
			for _, alias := range info.AliasSessionIDs {
				if r.private[r.keys.identifier("session", alias)] {
					return nil, nil
				}
			}
		}
	}
	if r.private[sid] || r.private[parent] {
		return nil, nil
	}
	if r.broken.Load() {
		return nil, errFull
	}
	t := &Turn{r: r, id: uuid.NewString(), automatic: transport == "automatic"}
	e := event{Kind: clientRequest, Route: route, Transport: transport, Session: sid, Parent: parent, Bytes: received}
	if len(body) > 0 && b.err == nil {
		e.Previous = r.keys.identifier("response", ojson.GetBytesNoCopy(body, "previous_response_id").Str)
		e.Root = b.document(body).String()
	}
	if b.err != nil {
		e.Root = ""
		e.Outcome = "unsupported_input"
		b.added = nil
	}
	if err := t.commit(e, b); err != nil || t.storageLost {
		return nil, err
	}
	if b.err != nil {
		if err := t.omission("client_request", b.err); err != nil {
			t.Finish(503, false)
			return nil, err
		}
	}
	return t, nil
}

func (t *Turn) commit(e event, b *builder) error {
	// Only use the reserved accounting and completion space after a loss.
	// Never publish cache entries for payloads that did not reach the queue.
	if t.storageLost && e.Kind != finish && e.Kind != accounting {
		return nil
	}
	e.ID = uuid.NewString()
	e.Time = time.Now().UTC()
	e.Turn = t.id
	e.Seq = t.seq + 1
	var content blocks
	if b != nil {
		e.Redactions = b.redactions
		content = b.added
	}
	if q := t.r.queue; q != nil {
		barrier := e.Kind == providerRequest || e.Kind == finish || e.Kind == gap ||
			e.Kind == clientRequest && e.Transport != "http" || e.Kind == accounting && t.closed
		if err := q.appendFrame(e, content, barrier); err != nil {
			if capacityError(err) {
				if !t.storageLost {
					t.storageLost = true
					t.r.noteCapacityLoss(t.seq != 0)
				}
				return nil
			}
			t.failed = true
			t.r.broken.Store(true)
			if t.cancel != nil {
				t.cancel()
			}
			log.WithFields(log.Fields{"operation": "conversation_archive", "state": e.Kind}).Error("archive: durable append failed, interrupting capture")
			return err
		}
	}
	t.seq++
	b.publish()
	t.r.observe(e, content)
	return nil
}

func (t *Turn) omission(view string, err error) error {
	reason := "unsupported"
	if errors.Is(err, errLimit) {
		reason = "buffer_limit"
	}
	t.partial = true
	return t.commit(event{Kind: gap, Outcome: view + "_" + reason, Request: t.request, Execution: t.execution}, nil)
}

func (t *Turn) Gap(view string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.closed {
		t.omission(view, errInvalid)
	}
}

func (t *Turn) CancelOnFailure(ctx context.Context) (context.Context, context.CancelFunc) {
	if t == nil {
		return ctx, func() {}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	next, cancel := context.WithCancel(ctx)
	t.cancel = cancel
	if t.failed {
		cancel()
	}
	return t.Context(next), cancel
}

// StartExecution runs at usage reporter construction, before request dispatch.
// The execution UUID comes from the same reporter that will publish usage.
func StartExecution(ctx context.Context, id string) (*Turn, string) {
	t := Current(ctx)
	if t == nil {
		return nil, id
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil, id
	}
	if t.reservedExecution {
		id = t.execution
		t.reservedExecution = false
	}
	t.flush(providerResponse, &t.upstream)
	t.execution = id
	t.status = 0
	return t, id
}

func label(s string) string {
	if len(s) > 160 || sensitive(s) || strings.ContainsAny(s, "\n\r\t?@") {
		return "[omitted]"
	}
	return s
}

func Report(ctx context.Context, record usage.Record) {
	Current(ctx).Report(record)
}

// Usage may arrive after the next socket response starts. Report to the
// turn bound at execution creation, independent of the current socket cursor.
func (t *Turn) Report(record usage.Record) {
	if t == nil || record.Fail.StateOnly {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	e := event{Kind: accounting, Execution: record.RequestID, Started: record.RequestedAt.UTC(), Request: t.request,
		Session: t.r.keys.identifier("session", record.SessionID), Parent: t.r.keys.identifier("session", record.ParentSessionID),
		Provider: label(record.Provider), Model: label(record.Model), Streaming: record.Stream, Status: record.Fail.StatusCode, Outcome: "completed", UsageSource: "unknown"}
	if e.Started.IsZero() {
		e.Started = time.Now().UTC()
	}
	if record.Failed {
		e.Outcome = "failed"
	}
	if record.Fail.Code == usage.FailureStreamTruncatedCode {
		e.Outcome = "truncated"
	}
	detail := usage.EnsureTokenBreakdownForProvider(record.Detail, record.Provider, record.ExecutorType)
	if detail.TokenBreakdown.Valid() && detail.TokenBreakdown.TotalTokens > 0 {
		e.Usage = &detail.TokenBreakdown
		e.UsageSource = "provider"
	}
	_ = t.commit(e, nil)
}

func Provider(ctx context.Context, provider string, body []byte, writer io.WriterTo, bodyLen int) error {
	t := Current(ctx)
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.storageLost {
		return nil
	}
	if t.closed || t.failed {
		return errFull
	}
	t.flush(providerResponse, &t.upstream)
	t.request++
	t.status = 0
	size := len(body)
	if size == 0 && writer != nil {
		size = bodyLen
	}
	b := t.r.builder(max(0, size))
	defer b.release()
	if len(body) == 0 && writer != nil && bodyLen > 0 && b.charge(bodyLen) {
		var buf bytes.Buffer
		buf.Grow(bodyLen)
		n, err := writer.WriteTo(&buf)
		if err == nil && n == int64(bodyLen) {
			body = buf.Bytes()
		}
	}
	if len(body) == 0 || len(body) > t.r.maxBody {
		t.lastProvider = event{}
		return t.omission(providerRequest, errLimit)
	}
	root := b.document(body)
	if b.err != nil {
		t.lastProvider = event{}
		return t.omission(providerRequest, b.err)
	}
	t.lastProvider = event{Kind: providerRequest, Execution: t.execution, Request: t.request, Provider: label(provider), Root: root.String(), Bytes: int64(len(body))}
	return t.commit(t.lastProvider, b)
}

// EncodingRetry is a second transport attempt with exactly the same logical
// payload. The upstream rejected the encoding before inference. Count the
// one usage report once, while retaining both request ordinals and the status.
func EncodingRetry(ctx context.Context, status int) error {
	t := Current(ctx)
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.storageLost {
		return nil
	}
	if t.closed || t.failed {
		return errFull
	}
	if err := t.commit(event{Kind: providerResponse, Execution: t.execution, Request: t.request, Status: status, Outcome: "encoding_rejected"}, nil); err != nil {
		return err
	}
	t.request++
	t.status = 0
	if t.lastProvider.Root == "" {
		return t.omission(providerRequest, errInvalid)
	}
	e := t.lastProvider
	e.Request = t.request
	e.Outcome = "uncompressed_retry"
	return t.commit(e, nil)
}

func ProviderStatus(ctx context.Context, status int) {
	if t := Current(ctx); t != nil {
		t.mu.Lock()
		t.status = status
		t.mu.Unlock()
	}
}

func ProviderData(ctx context.Context, p []byte, frame bool) {
	t := Current(ctx)
	if t == nil || len(p) == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || t.failed || t.storageLost {
		return
	}
	t.upstream.attempted += int64(len(p))
	t.upstream.add(t.r, p, frame, !frame)
}

func (t *Turn) Delivered(p []byte, n int, err error, frame bool) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return
	}
	n = max(0, min(n, len(p)))
	t.downstream.attempted += int64(len(p))
	t.downstream.written += int64(n)
	if err != nil || n != len(p) {
		t.partial = true
	}
	if !t.storageLost {
		t.downstream.add(t.r, p[:n], frame, false)
	}
}

func (t *Turn) flush(kind string, w *wire) {
	if w.held == 0 && w.attempted == 0 && w.gap == "" {
		return
	}
	defer func() { t.r.release(w.held); *w = wire{} }()
	if t.storageLost {
		return
	}
	e := event{Kind: kind, Request: t.request, Execution: t.execution, Bytes: w.attempted, Written: w.written}
	if kind == providerResponse {
		e.Status = t.status
	}
	if w.gap != "" {
		reason := errLimit
		if w.gap == "mixed_framing" {
			reason = errInvalid
		}
		t.omission(kind, reason)
		return
	}
	b := t.r.builder(w.held)
	defer b.release()
	if b.err != nil {
		t.omission(kind, b.err)
		return
	}
	frames, stream := w.frames, true
	var err error
	if len(frames) == 0 {
		frames, stream, err = decodeWire(w.body)
	}
	if err != nil {
		t.omission(kind, err)
	}
	if len(frames) == 0 {
		return
	}
	e.Frames = len(frames)
	e.Streaming = stream
	if kind == providerResponse && t.automatic {
		e.Previous = t.r.keys.identifier("response", ojson.GetBytesNoCopy(frames[0], "response.previous_response_id").Str)
	}
	if stream {
		e.Root = b.stream(frames).String()
	} else {
		e.Root = b.document(frames[0]).String()
	}
	if b.err != nil {
		t.omission(kind, b.err)
		return
	}
	if kind == clientOutput {
		for i := len(frames) - 1; i >= 0; i-- {
			id := ojson.GetBytesNoCopy(frames[i], "response.id").Str
			if id == "" && !stream {
				id = ojson.GetBytesNoCopy(frames[i], "id").Str
			}
			if id != "" {
				t.responseID = t.r.keys.identifier("response", id)
				break
			}
		}
	}
	_ = t.commit(e, b)
	if kind == clientEvents {
		e.Kind = providerRequest
		e.Provider = "codex"
		_ = t.commit(e, nil)
	}
}

func (t *Turn) Finish(status int, cancelled bool) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return
	}
	t.closed = true
	attempted, written := t.downstream.attempted, t.downstream.written
	t.flush(providerResponse, &t.upstream)
	t.flush(clientOutput, &t.downstream)
	if t.request == 0 && status < 400 && t.execution != "" && !t.automatic {
		t.omission(providerRequest, errInvalid)
	}
	outcome := "completed"
	switch {
	case t.failed || t.storageLost:
		outcome = "interrupted"
	case cancelled:
		outcome = "cancelled"
	case status >= 400:
		outcome = "failed"
	case t.partial:
		outcome = "partial"
	}
	_ = t.commit(event{Kind: finish, Status: status, Outcome: outcome, Bytes: attempted, Written: written, Response: t.responseID}, nil)
}
