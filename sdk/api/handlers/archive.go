package handlers

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/archive"
)

// ServeInference runs after authentication and inside response compression.
// WebSocket handlers start individual turns after authorizing each submission.
func ServeInference(c *gin.Context) {
	req := c.Request
	recorder := archive.FromContext(req.Context())
	route := c.FullPath()
	if recorder == nil || req.Method != http.MethodPost || !archiveRoute(route) || !recorder.Eligible(req) {
		c.Next()
		return
	}
	var body []byte
	var err error
	limit := recorder.BodyLimit()
	oversize := req.ContentLength > limit
	if req.Body != nil && !oversize {
		body, err = readAllWithContentLengthHint(io.LimitReader(req.Body, limit+1), req.ContentLength, limit)
		if err != nil {
			status := http.StatusBadRequest
			var exceeded *http.MaxBytesError
			if errors.As(err, &exceeded) {
				status = http.StatusRequestEntityTooLarge
			}
			c.AbortWithStatus(status)
			return
		}
		oversize = int64(len(body)) > limit
		if oversize {
			req.Body = &archivePrefix{Reader: io.MultiReader(bytes.NewReader(body), req.Body), Closer: req.Body}
		} else {
			req.Body = &archiveBody{Reader: bytes.NewReader(body), raw: body, original: req.Body}
		}
	}
	approved := body
	if encoding := strings.TrimSpace(req.Header.Get("Content-Encoding")); encoding != "" && !oversize && req.Body != nil {
		if handlerLimit := c.GetInt64(MaxRequestBodyBytesContextKey); handlerLimit > 0 {
			limit = min(limit, handlerLimit)
		}
		if decoded, errDecode := decodeRequestBody(body, encoding, limit); errDecode == nil {
			approved = decoded
			if cached, ok := req.Body.(*archiveBody); ok {
				cached.encoding = encoding
				cached.decoded = decoded
			}
		} else {
			var exceeded *http.MaxBytesError
			oversize = errors.As(errDecode, &exceeded)
		}
	}
	var turn *archive.Turn
	if oversize {
		turn, err = recorder.BeginOversize(req, route, req.ContentLength)
	} else {
		turn, err = recorder.Begin(req, route, "http", approved)
	}
	if err != nil {
		c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{"message": "Conversation archive unavailable"}})
		return
	}
	if turn == nil {
		c.Next()
		return
	}
	ctx, cancel := turn.CancelOnFailure(req.Context())
	defer cancel()
	c.Request = req.WithContext(ctx)
	writer := &archiveWriter{ResponseWriter: c.Writer, turn: turn}
	c.Writer = writer
	returned := false
	defer func() {
		turn.Finish(writer.Status(), !returned || req.Context().Err() != nil)
		c.Writer = writer.ResponseWriter
	}()
	c.Next()
	returned = true
}

func archiveRoute(route string) bool {
	switch route {
	case "/v1/responses", "/v1/responses/compact", "/backend-api/codex/responses", "/backend-api/codex/responses/compact",
		"/v1/chat/completions", "/v1/completions", "/v1/messages", "/v1/messages/count_tokens", "/v1/decisions",
		"/v1beta/interactions", "/v1beta/models/*action", "/v1/images/generations", "/v1/images/edits",
		"/v1/videos", "/v1/videos/generations", "/v1/videos/extensions", "/v1/videos/edits", "/openai/v1/videos",
		"/v1/alpha/search", "/backend-api/codex/alpha/search", "/v1/audio/speech", "/v1/tts",
		"/v1/live", "/v1/realtime", "/v1/realtime/calls", "/v1/realtime/translations", "/muse-code/search", "/muse-code/browser_open":
		return true
	}
	return false
}

type archiveBody struct {
	*bytes.Reader
	raw      []byte
	decoded  []byte
	encoding string
	original io.Closer
}

type archivePrefix struct {
	io.Reader
	io.Closer
}

func (b *archiveBody) Close() error { return b.original.Close() }

type archiveWriter struct {
	gin.ResponseWriter
	turn *archive.Turn
}

func (w *archiveWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *archiveWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.turn.Delivered(p, n, err, false)
	return n, err
}
func (w *archiveWriter) WriteString(s string) (int, error) {
	n, err := w.ResponseWriter.WriteString(s)
	w.turn.Delivered([]byte(s), n, err, false)
	return n, err
}
