package archive_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/archive"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/openai"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

type fixtureAccess struct{}

func (fixtureAccess) Identifier() string { return "fixture" }
func (fixtureAccess) Authenticate(_ context.Context, req *http.Request) (*access.Result, *access.AuthError) {
	principal := req.Header.Get("X-Fixture")
	if principal == "" {
		return nil, access.NewNoCredentialsError()
	}
	return &access.Result{Principal: principal, Provider: "fixture"}, nil
}

func testRouter(t *testing.T, r *archive.Recorder) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	accessManager := access.NewManager()
	accessManager.SetProviders([]access.Provider{fixtureAccess{}})
	router.Use(func(c *gin.Context) { c.Request = c.Request.WithContext(r.Context(c.Request.Context())); c.Next() }, api.AuthMiddleware(accessManager))
	return router
}

func TestArchiveOversizePassthrough(t *testing.T) {
	r := archive.Fixture(t)
	router := testRouter(t, r)
	raw := bytes.Repeat([]byte("x"), int(r.BodyLimit())+1024)
	router.POST("/v1/images/edits", func(c *gin.Context) {
		n, err := io.Copy(io.Discard, c.Request.Body)
		if err != nil || n != int64(len(raw)) {
			t.Fatalf("handler read %d bytes: %v", n, err)
		}
		c.String(200, `{"done":true}`)
	})
	for _, n := range []int64{int64(len(raw)), -1} {
		req := httptest.NewRequest("POST", "/v1/images/edits", bytes.NewReader(raw))
		req.ContentLength = n
		req.Header.Set("X-Fixture", archive.TestPrincipal)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatal("changed handler behavior", w.Code)
		}
	}
	gaps := 0
	for _, rec := range r.ReplayFixture(t) {
		if rec.Event.Kind == "client_request" && len(rec.Content) != 0 {
			t.Fatal("persisted oversized input")
		}
		if rec.Event.Outcome == "client_request_buffer_limit" {
			gaps++
		}
	}
	if gaps != 2 {
		t.Fatal("expected two explicit gaps", gaps)
	}
}

func TestArchiveConsentBoundary(t *testing.T) {
	r := archive.Fixture(t)
	router := testRouter(t, r)
	for _, route := range []string{"/v1/messages", "/v1/realtime/client_secrets", "/v1/realtime/sessions", "/v1/models", "/insights", "/v0/management/test", "/anthropic/callback"} {
		router.POST(route, func(c *gin.Context) { c.String(200, `{"output":"success"}`) })
	}
	for _, route := range router.Routes() {
		for _, principal := range []string{"", "unlisted", archive.TestPrincipal, "private"} {
			req := httptest.NewRequest("POST", route.Path, strings.NewReader(`{"input":"sample","password":"forbidden"}`))
			if principal == "private" {
				req.Header.Set("X-Standin-Private", "true")
				principal = archive.TestPrincipal
			}
			req.Header.Set("X-Fixture", principal)
			req.Header.Set("Cookie", "forbidden")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if principal == "" && w.Code != 401 || principal != "" && w.Code != 200 {
				t.Fatalf("%s status %d", route.Path, w.Code)
			}
		}
	}
	records := r.ReplayFixture(t)
	if len(records) != 3 || records[0].Event.Route != "/v1/messages" || records[0].Event.Redactions != 1 {
		t.Fatalf("unexpected recorded events: %d", len(records))
	}
	for _, rec := range records {
		if bytes.Contains(rec.Content, []byte("forbidden")) {
			t.Fatal("credential persisted")
		}
	}
}

func TestArchiveRealHandlers(t *testing.T) {
	t.Run("recording", func(t *testing.T) { testArchiveRealHandlers(t, false) })
	t.Run("full", func(t *testing.T) { testArchiveRealHandlers(t, true) })
}

func testArchiveRealHandlers(t *testing.T, full bool) {
	r := archive.Fixture(t)
	if full {
		r.FillFixture()
	}
	router := testRouter(t, r)
	var requestID atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		id := requestID.Add(1)
		_, _ = io.Copy(io.Discard, req.Body)
		if strings.HasSuffix(req.URL.Path, "/compact") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"id":"resp_%d","object":"response.compaction","output":[{"type":"message","content":"summary"}],"usage":{"input_tokens":9,"output_tokens":2,"total_tokens":11}}`, id)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if strings.Contains(req.URL.Path, "messages") {
			_, _ = io.WriteString(w, `event: message_start
data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"archive-claude","content":[],"usage":{"input_tokens":40,"cache_creation_input_tokens":2,"cache_read_input_tokens":60,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"answer"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":9}}

event: message_stop
data: {"type":"message_stop"}

`)
			return
		}
		_, _ = fmt.Fprintf(w, `data: {"type":"response.created","response":{"id":"resp_%[1]d","model":"archive-codex"}}

data: {"type":"response.output_item.added","output_index":0,"item":{"type":"message","role":"assistant"}}

data: {"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"answer"}

data: {"type":"response.output_item.done","output_index":0,"item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]}}

data: {"type":"response.completed","response":{"id":"resp_%[1]d","model":"archive-codex","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]}],"usage":{"input_tokens":100,"output_tokens":9,"total_tokens":109,"input_tokens_details":{"cached_tokens":70},"output_tokens_details":{"reasoning_tokens":5}}}}

`, id)
	}))
	defer upstream.Close()
	manager := auth.NewManager(nil, nil, nil)
	cfg := &config.Config{}
	manager.SetConfig(cfg)
	manager.RegisterExecutor(executor.NewCodexExecutor(cfg))
	manager.RegisterExecutor(executor.NewClaudeExecutor(cfg))
	for _, provider := range []string{"codex", "claude"} {
		a := &auth.Auth{ID: "fixture-" + provider, Provider: provider, Status: auth.StatusActive, Attributes: map[string]string{"base_url": upstream.URL, "api_key": "local-credential-never-archive"}}
		if _, err := manager.Register(t.Context(), a); err != nil {
			t.Fatal(err)
		}
		registry.GetGlobalRegistry().RegisterClient(a.ID, provider, []*registry.ModelInfo{{ID: "archive-" + provider}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(a.ID) })
	}
	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
	responses := openai.NewOpenAIResponsesAPIHandler(base)
	chat := openai.NewOpenAIAPIHandler(base)
	messages := claude.NewClaudeCodeAPIHandler(base)
	router.POST("/v1/responses", responses.Responses)
	router.POST("/v1/responses/compact", responses.Compact)
	router.GET("/v1/responses", responses.ResponsesWebsocket)
	router.POST("/v1/chat/completions", chat.ChatCompletions)
	router.POST("/v1/messages", messages.ClaudeMessages)
	cases := []struct{ path, raw string }{
		{"/v1/responses", `{"model":"archive-codex","input":[{"role":"user","content":"question"}],"stream":true}`},
		{"/v1/responses/compact", `{"model":"archive-codex","input":[{"role":"user","content":"question"}]}`},
		{"/v1/chat/completions", `{"model":"archive-codex","messages":[{"role":"user","content":"question"}]}`},
		{"/v1/messages", `{"model":"archive-claude","messages":[{"role":"user","content":"question"}],"max_tokens":100,"stream":true}`},
	}
	for _, tc := range cases {
		var body bytes.Buffer
		gzipWriter := gzip.NewWriter(&body)
		if _, err := io.WriteString(gzipWriter, tc.raw); err != nil {
			t.Fatal(err)
		}
		if err := gzipWriter.Close(); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("POST", tc.path, &body)
		req.Header.Set("X-Fixture", archive.TestPrincipal)
		req.Header.Set("Content-Encoding", "gzip")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "answer") && !strings.Contains(w.Body.String(), "summary") {
			t.Fatalf("%s status %d %.500s", tc.path, w.Code, w.Body.String())
		}
	}
	completed := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { defer close(completed); router.ServeHTTP(w, req) }))
	defer srv.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/responses", http.Header{"X-Fixture": {archive.TestPrincipal}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for i := range 2 {
		request := fmt.Sprintf(`{"type":"response.create","model":"archive-codex","input":[{"type":"message","role":"user","content":"question %d"}]}`, i)
		if err = conn.WriteMessage(websocket.TextMessage, []byte(request)); err != nil {
			t.Fatal(err)
		}
		for {
			_, frame, errRead := conn.ReadMessage()
			if errRead != nil {
				t.Fatal(errRead)
			}
			kind := ojson.GetBytesNoCopy(frame, "type").Str
			if kind == "error" {
				t.Fatalf("websocket: %.300s", frame)
			}
			if kind == "response.completed" {
				break
			}
		}
	}
	_ = conn.Close()
	<-completed
	records := r.ReplayFixture(t)
	if full {
		if len(records) != 0 {
			t.Fatalf("blocked archive stored %d events", len(records))
		}
		return
	}
	byTurn := make(map[string]map[string]archive.TestRecord)
	for _, rec := range records {
		if bytes.Contains(rec.Content, []byte("local-credential-never-archive")) {
			t.Fatal("provider credential captured")
		}
		e := rec.Event
		if byTurn[e.Turn] == nil {
			byTurn[e.Turn] = make(map[string]archive.TestRecord)
		}
		byTurn[e.Turn][e.Kind] = rec
		if e.Kind == "gap" {
			t.Errorf("gap: %s %s", byTurn[e.Turn]["client_request"].Event.Route, e.Outcome)
		}
	}
	if len(byTurn) != 6 {
		t.Fatalf("want 6 distinct turns, got %d", len(byTurn))
	}
	for _, views := range byTurn {
		route := views["client_request"].Event.Route
		for _, kind := range []string{"client_request", "provider_request", "provider_response", "client_output"} {
			if len(views[kind].Content) == 0 {
				t.Errorf("%s missing %s", route, kind)
			}
		}
		for _, kind := range []string{"client_request", "provider_request"} {
			if !bytes.Contains(views[kind].Content, []byte("question")) {
				t.Errorf("%s lost input in %s", route, kind)
			}
		}
		result := views["usage"].Event
		if result.Execution == "" || result.Execution != views["provider_request"].Event.Execution || result.Usage == nil || !result.Usage.Valid() {
			t.Errorf("%s usage %v", route, result.Usage)
			continue
		}
		if route == "/v1/messages" {
			if result.Usage.Input.CacheReadTokens != 60 || result.Usage.Input.CacheWriteTokens != 2 {
				t.Errorf("Claude usage %v", result.Usage)
			}
		} else if route != "/v1/responses/compact" && (result.Usage.TotalTokens != 109 || result.Usage.Output.ReasoningTokens != 5) {
			t.Errorf("Codex usage %v", result.Usage)
		}
		if views["finish"].Event.Outcome != "completed" {
			t.Errorf("%s state %s", route, views["finish"].Event.Outcome)
		}
	}
}
