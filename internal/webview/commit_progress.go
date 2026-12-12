package webview

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Eurekaimer/TOUKO/internal/app"
	"github.com/Eurekaimer/TOUKO/internal/domain"
)

type BackgroundPublishItem struct {
	AssetID string `json:"asset_id"`
	Name    string `json:"name"`
	Status  string `json:"status"`
	Percent int    `json:"percent"`
	URL     string `json:"url,omitempty"`
}
type BackgroundPublishStatus struct {
	WorkspaceID string                  `json:"workspace_id"`
	State       string                  `json:"state"`
	Phase       string                  `json:"phase,omitempty"`
	Message     string                  `json:"message,omitempty"`
	CommitMsg   string                  `json:"commit_message,omitempty"`
	Completed   int                     `json:"completed"`
	Total       int                     `json:"total"`
	BytesDone   int64                   `json:"bytes_done"`
	BytesTotal  int64                   `json:"bytes_total"`
	ElapsedMS   int64                   `json:"elapsed_ms"`
	ETASeconds  *int64                  `json:"eta_seconds,omitempty"`
	Error       string                  `json:"error,omitempty"`
	Items       []BackgroundPublishItem `json:"items,omitempty"`
	StartedAt   string                  `json:"started_at,omitempty"`
	FinishedAt  string                  `json:"finished_at,omitempty"`
}
type publishManager struct {
	mu      sync.Mutex
	status  BackgroundPublishStatus
	started time.Time
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	closed  bool
}

func newPublishManager() *publishManager {
	ctx, cancel := context.WithCancel(context.Background())
	return &publishManager{ctx: ctx, cancel: cancel}
}
func (m *publishManager) snapshot(id string) BackgroundPublishStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.status
	s.WorkspaceID = id
	if s.State == "" {
		s.State = "idle"
	}
	s.Items = append([]BackgroundPublishItem(nil), s.Items...)
	if s.State == "running" {
		s.ElapsedMS = time.Since(m.started).Milliseconds()
		s.ETASeconds = publishETA(s.ElapsedMS, s.BytesDone, s.BytesTotal, s.Completed, s.Total)
	}
	return s
}
func publishETA(ms, done, total int64, completed, count int) *int64 {
	var value int64
	if done > 0 && total >= done {
		value = (ms*(total-done)/done + 999) / 1000
	} else if completed > 0 && count >= completed {
		value = (ms*int64(count-completed)/int64(completed) + 999) / 1000
	} else {
		return nil
	}
	return &value
}
func (m *publishManager) update(p app.PublishProgress) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p.Phase != "" {
		m.status.Phase = p.Phase
	}
	m.status.Message = p.Message
	if p.Total > 0 {
		m.status.Completed = p.Completed
		m.status.Total = p.Total
		m.status.BytesDone = p.BytesDone
		m.status.BytesTotal = p.BytesTotal
	}
	if p.AssetID != "" {
		i := sort.Search(len(m.status.Items), func(i int) bool { return m.status.Items[i].AssetID >= p.AssetID })
		if i == len(m.status.Items) || m.status.Items[i].AssetID != p.AssetID {
			m.status.Items = append(m.status.Items, BackgroundPublishItem{})
			copy(m.status.Items[i+1:], m.status.Items[i:])
			m.status.Items[i].AssetID = p.AssetID
		}
		item := &m.status.Items[i]
		item.Name = p.AssetName
		item.Status = p.ItemStatus
		item.Percent = p.ItemPercent
		if p.URL != "" {
			item.URL = p.URL
		}
	}
}

// Caller may hold workMu; the goroutine acquires it after the response is enqueued.
func (s *Server) startPublish(message string, retry bool) error {
	m := s.publish
	m.mu.Lock()
	if m.closed || m.status.State == "running" {
		m.mu.Unlock()
		return domain.ErrBusy
	}
	if retry {
		if m.status.State != "failed" {
			m.mu.Unlock()
			return usage("no failed publish to retry")
		}
		message = m.status.CommitMsg
	}
	m.started = time.Now()
	m.status = BackgroundPublishStatus{WorkspaceID: s.workspaceID, State: "running", Phase: "preparing", CommitMsg: message, StartedAt: m.started.UTC().Format(time.RFC3339Nano)}
	m.wg.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.wg.Done()
		s.workMu.Lock()
		defer s.workMu.Unlock()
		ctx := app.WithPublishProgress(m.ctx, m.update)
		git, err := s.commitReader(ctx)
		if err == nil {
			_, err = s.service.Commit(ctx, git, message)
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		m.status.ElapsedMS = time.Since(m.started).Milliseconds()
		m.status.ETASeconds = nil
		m.status.FinishedAt = time.Now().UTC().Format(time.RFC3339Nano)
		if err != nil {
			m.status.State = "failed"
			m.status.Error = s.redactMessage(err.Error())
		} else {
			m.status.State = "succeeded"
			m.status.Phase = "done"
		}
	}()
	return nil
}
func (m *publishManager) close() {
	m.mu.Lock()
	m.closed = true
	m.cancel()
	m.mu.Unlock()
	m.wg.Wait()
}

func (s *Server) streamCommit(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Message          string `json:"message"`
		PreferCloudflare *bool  `json:"prefer_cloudflare"`
	}
	if err := decodeJSON(w, r, &input); err != nil {
		s.respondError(w, err)
		return
	}
	if strings.TrimSpace(input.Message) == "" {
		s.respondError(w, usage("commit message must not be empty"))
		return
	}
	if s.publish.snapshot(s.workspaceID).State == "running" {
		s.respondError(w, domain.ErrBusy)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		s.fail(w, 500, "internal", "streaming is unavailable")
		return
	}
	s.workMu.Lock()
	defer s.workMu.Unlock()
	if s.publish.snapshot(s.workspaceID).State == "running" {
		s.respondError(w, domain.ErrBusy)
		return
	}
	if err := r.Context().Err(); err != nil {
		s.respondError(w, err)
		return
	}
	started := time.Now()
	var streamMu sync.Mutex
	send := func(v any) {
		streamMu.Lock()
		defer streamMu.Unlock()
		_ = json.NewEncoder(w).Encode(v)
		flusher.Flush()
	}
	w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()
	ctx := app.WithPublishProgress(r.Context(), func(p app.PublishProgress) {
		elapsed := time.Since(started).Milliseconds()
		send(map[string]any{"type": "progress", "progress": p, "elapsed_ms": elapsed, "eta_seconds": publishETA(elapsed, p.BytesDone, p.BytesTotal, p.Completed, p.Total)})
	})
	var result any
	var err error
	if input.PreferCloudflare == nil || *input.PreferCloudflare {
		var cf *app.CloudflareResult
		var urls map[string]string
		cf, urls, err = s.service.CloudflarePrePublish(ctx)
		if err == nil && cf != nil {
			err = s.startPublish(input.Message, false)
			if err == nil {
				result = map[string]any{"mode": "cloudflare_fast", "cloudflare": cf, "urls": urls, "background_job": s.publish.snapshot(s.workspaceID)}
			}
		}
	}
	if err == nil && result == nil {
		var gitErr error
		git, gitErr := s.commitReader(ctx)
		if gitErr != nil {
			err = gitErr
		} else {
			var commit app.CommitResult
			commit, err = s.service.Commit(ctx, git, input.Message)
			if err == nil {
				result = map[string]any{"mode": "direct", "head": commit.Head, "change_count": commit.ChangeCount, "asset_count": commit.AssetCount, "cloudflare": commit.Cloudflare}
			}
		}
	}
	if err != nil {
		status, code, message := errorDetail(err)
		send(map[string]any{"type": "result", "status": status, "data": map[string]any{"error": map[string]string{"code": code, "message": s.redactMessage(message)}}})
		return
	}
	send(map[string]any{"type": "result", "status": 200, "data": result})
}
