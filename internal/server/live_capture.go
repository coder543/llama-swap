package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/mostlygeek/llama-swap/internal/server/usage"
)

// liveCapture shares the metrics recorder's append-only response. Published
// prefixes never change, even if the buffer grows onto a new backing array.
// A viewer takes only a slice header under mu. Neither encoding nor network
// I/O happens under the lock or on the inference goroutine.
type liveCapture struct {
	mu         sync.Mutex
	activity   ActivityLogEntry
	request    ReqRespCapture
	body       []byte
	done       chan struct{}
	fields     captureFields
	compressed bool
}

func (w *inflightResponseWriter) attachCapture(l *liveCapture) {
	t := w.tracker
	t.mu.Lock()
	defer t.mu.Unlock()
	if req := t.requests[w.id]; req != nil {
		l.activity.Metadata = req.entry.Metadata
		req.live = l
		req.entry.Viewable = true
		t.enqueueLocked(upsertInflightEvent(req.entry))
	}
}

func (l *liveCapture) startResponse(status int, headers http.Header) {
	values := headerMap(headers)
	redactHeaders(values)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.compressed = headers.Get("Content-Encoding") != ""
	delete(values, "Content-Encoding")
	if l.fields&captureRespHeaders != 0 {
		l.request.RespHeaders = values
	}
	l.activity.RespContentType = headers.Get("Content-Type")
	l.activity.RespStatusCode = status
}

func (l *liveCapture) publish(body []byte) {
	l.mu.Lock()
	l.body = body[:len(body):len(body)]
	l.mu.Unlock()
}

func (l *liveCapture) finish(entry ActivityLogEntry) {
	l.mu.Lock()
	l.activity = entry
	l.request.ID = entry.ID
	l.mu.Unlock()
}

func (l *liveCapture) end() {
	l.mu.Lock()
	if l.activity.ID == 0 && l.activity.ErrorMsg == "" {
		l.activity.DurationMs = int(time.Since(l.activity.Timestamp).Milliseconds())
		l.activity.ErrorMsg = "Request ended without a saved activity record"
	}
	close(l.done)
	l.mu.Unlock()
}

// Each line carries only new response bytes. The request is sent once.
// Slow viewers read at their own pace without accumulating a queue of copies.
type liveUpdate struct {
	MoreRequest bool              `json:"more_request,omitempty"`
	Activity    ActivityLogEntry  `json:"activity"`
	Request     *ReqRespCapture   `json:"request,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	Delta       []byte            `json:"delta,omitempty"`
	Done        bool              `json:"done"`
}

func (s *Server) handleLiveCapture(w http.ResponseWriter, r *http.Request) {
	t := s.inflight
	t.mu.RLock()
	var live *liveCapture
	if req := t.requests[r.PathValue("id")]; req != nil {
		live = req.live
	}
	t.mu.RUnlock()
	if live == nil {
		http.Error(w, "Capture unavailable or request already finished", http.StatusNotFound)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("X-Accel-Buffering", "no")
	enc := json.NewEncoder(w)
	ctrl := http.NewResponseController(w)
	ticker := time.NewTicker(inflightUpdateInterval)
	defer ticker.Stop()
	// Full chunks are multiples of three, so their base64 encodings concatenate.
	const chunk = 192 * 1024
	requestOffset, offset := 0, 0
	var progress TokenMetrics
	var observe func([]byte) usage.Usage
	var parsed int
	sentHeaders := false
	for first := true; ; first = false {
		live.mu.Lock()
		update := liveUpdate{Activity: live.activity}
		if first || requestOffset < len(live.request.ReqBody) {
			req := live.request
			end := min(requestOffset+chunk, len(req.ReqBody))
			req.ReqBody = req.ReqBody[requestOffset:end]
			req.RespHeaders = nil
			if !first {
				req.ReqHeaders = nil
			}
			update.Request = &req
			requestOffset = end
			update.MoreRequest = end < len(live.request.ReqBody)
		}
		if !sentHeaders && live.request.RespHeaders != nil {
			update.Headers = live.request.RespHeaders
			sentHeaders = true
		}
		body := live.body
		end := min(offset+chunk, len(body))
		update.Delta = live.body[offset:end]
		caughtUp := end == len(body) && requestOffset == len(live.request.ReqBody)
		select {
		case <-live.done:
			update.Done = caughtUp
		default:
			update.Activity.DurationMs = int(time.Since(live.activity.Timestamp).Milliseconds())
		}
		live.mu.Unlock()
		// Parse complete usage-bearing SSE lines once per viewer, never in Write.
		if !update.Done && strings.HasPrefix(update.Activity.RespContentType, "text/event-stream") {
			if observe == nil {
				observe = usage.NewStreamProgress(update.Activity.ReqPath, update.Activity.Timestamp)
			}
			if n := bytes.LastIndexByte(update.Delta, '\n'); n >= 0 {
				boundary := offset + n + 1
				u := observe(body[parsed:boundary])
				parsed = boundary
				if u.Found {
					progress = u.Tokens
					splitGeneratedTokens(&progress)
				}
			}
			if progress.GeneratedTokens > 0 || progress.InputTokens > 0 {
				update.Activity.Tokens = progress
			}
		}
		if enc.Encode(update) != nil || ctrl.Flush() != nil || update.Done {
			return
		}
		offset = end
		if !caughtUp {
			continue
		}
		select {
		case <-r.Context().Done():
			return
		case <-s.shutdownCtx.Done():
			return
		case <-live.done:
		case <-ticker.C:
		}
	}
}
