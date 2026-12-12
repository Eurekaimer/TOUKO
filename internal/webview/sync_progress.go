package webview

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"sync"

	"github.com/Eurekaimer/TOUKO/internal/localgit"
)

// syncStream keeps the ordinary API's status, error redaction, and failure log
// behavior while forwarding only structured progress events to this request.
type syncStream struct {
	header http.Header
	body   bytes.Buffer
	status int
	out    http.ResponseWriter
	flush  http.Flusher
	mu     sync.Mutex
}

func (s *syncStream) Header() http.Header { return s.header }
func (s *syncStream) WriteHeader(status int) {
	if s.status == 0 {
		s.status = status
	}
}
func (s *syncStream) Write(data []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.body.Write(data)
}
func (s *syncStream) send(value any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = json.NewEncoder(s.out).Encode(value)
	s.flush.Flush()
}

func (s *Server) streamSync(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		request := r.Clone(r.Context())
		request.Header = r.Header.Clone()
		request.Header.Set("Accept", "application/json")
		s.api(w, request)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxJSONBytes))
	if err != nil {
		s.respondError(w, err)
		return
	}
	stream := &syncStream{header: make(http.Header), out: w, flush: flusher}
	w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()
	ctx := localgit.WithProgress(r.Context(), func(progress localgit.Progress) {
		stream.send(map[string]any{"type": "progress", "progress": progress})
	})
	request := r.Clone(ctx)
	request.Body = io.NopCloser(bytes.NewReader(body))
	request.Header = r.Header.Clone()
	request.Header.Set("Accept", "application/json")
	s.api(stream, request)
	if stream.status == 0 {
		stream.status = http.StatusInternalServerError
	}
	result := json.RawMessage(stream.body.Bytes())
	if !json.Valid(result) {
		stream.status = http.StatusInternalServerError
		result = json.RawMessage(`{"error":{"code":"internal","message":"invalid synchronization response"}}`)
	}
	stream.send(map[string]any{
		"type": "result", "status": stream.status, "data": result,
		"log_failed": stream.header.Get("X-Touko-Log-Error") == "1",
	})
}
