package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/auth"
	"github.com/mostlygeek/llama-swap/internal/auth/grant"
	"github.com/mostlygeek/llama-swap/internal/chain"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/router"
	"github.com/mostlygeek/llama-swap/internal/server/usage"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServer_ActivitySourceStripsClientPort(t *testing.T) {
	tests := []struct {
		name       string
		remoteAddr string
		want       string
	}{
		{name: "IPv4", remoteAddr: "192.168.1.10:54321", want: "ip:192.168.1.10"},
		{name: "IPv6", remoteAddr: "[2001:db8::10]:54321", want: "ip:2001:db8::10"},
		{name: "missing port", remoteAddr: "localhost", want: "ip:localhost"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = test.remoteAddr
			if got := activitySource(r); got != test.want {
				t.Fatalf("activitySource() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestServer_ActivitySourceForwardedHeaders(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*http.Request)
		want  string
	}{
		{"x-forwarded-for", func(r *http.Request) {
			r.Header.Set("X-Forwarded-For", "203.0.113.10, 10.0.0.1")
		}, "xff:203.0.113.10"},
		{"x-real-ip", func(r *http.Request) {
			r.Header.Set("X-Real-IP", "203.0.113.20")
		}, "xff:203.0.113.20"},
		{"x-forwarded-for takes priority over x-real-ip", func(r *http.Request) {
			r.Header.Set("X-Forwarded-For", "203.0.113.10")
			r.Header.Set("X-Real-IP", "203.0.113.20")
		}, "xff:203.0.113.10"},
		{"x-forwarded-for whitespace-only first entry falls back to x-real-ip", func(r *http.Request) {
			r.Header.Set("X-Forwarded-For", "   , 10.0.0.1")
			r.Header.Set("X-Real-IP", "203.0.113.20")
		}, "xff:203.0.113.20"},
		{"x-forwarded-for empty first entry falls back to remote addr", func(r *http.Request) {
			r.Header.Set("X-Forwarded-For", ",10.0.0.1")
		}, "ip:192.168.1.10"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = "192.168.1.10:54321"
			test.setup(r)
			if got := activitySource(r); got != test.want {
				t.Fatalf("activitySource() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestServer_MetricsMiddleware_QueueTime(t *testing.T) {
	mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 0)
	cfg := configWithModels("m")
	for _, tc := range []struct {
		body string
		wait time.Duration
		want int
	}{
		{`{"usage":{"prompt_tokens":1}}`, 0, 0},
		{`{"usage":{"gufo":{"queue_ms":59}}}`, 2 * time.Second, 2059},
		{`{"metrics":{"queue_time_ms":30.4}}`, time.Second, 1030},
		{`{}`, 2 * time.Second, 2000},
	} {
		ctx, h := hint.New(t.Context())
		h.Queued = tc.wait // e.g. selector turn wait before metrics
		handler := CreateMetricsMiddleware(mm, cfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, tc.body)
		}))
		handler.ServeHTTP(httptest.NewRecorder(), chatRequest("m").WithContext(ctx))
		entry := metricsEntries(t, mm)[0]
		require.Equal(t, tc.want, entry.Tokens.QueueMs)
		require.GreaterOrEqual(t, entry.DurationMs, int(tc.wait.Milliseconds()))
	}
}

func TestMetricsMonitor_StreamingSpeedsExcludeQueue(t *testing.T) {
	entry := ActivityLogEntry{Tokens: TokenMetrics{
		QueueMs: 2000, InputTokens: 100, CachedTokens: 20, GeneratedTokens: 21,
		PromptPerSecond: -1, TokensPerSecond: -1,
	}}
	start := time.Now()
	applyObservedStreamingSpeeds(&entry, start, start.Add(time.Second), start.Add(4*time.Second))
	require.Equal(t, -1.0, entry.Tokens.TokensPerSecond, "loading messages are not generated tokens")
	applyObservedStreamingSpeeds(&entry, start, start.Add(3*time.Second), start.Add(4*time.Second))
	require.Equal(t, 80.0, entry.Tokens.PromptPerSecond)
	require.Equal(t, 20.0, entry.Tokens.TokensPerSecond)
}

func TestServer_MetricsMiddleware_OMLX(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		name := "JSON"
		if streaming {
			name = "SSE"
		}
		t.Run(name, func(t *testing.T) {
			mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 0)
			cfg := config.Config{Models: map[string]config.ModelConfig{"m": {}}}
			body := `{"usage":{"prompt_tokens":56,"completion_tokens":8,"prompt_tokens_per_second":63.74,"generation_tokens_per_second":66.38}}`
			contentType := "application/json"
			if streaming {
				contentType = "text/event-stream"
				body = "data: " + body + "\n\ndata: [DONE]\n\n"
			}
			handler := chain.New(CreateMetricsMiddleware(mm, cfg)).ThenFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", contentType)
				io.WriteString(w, body)
			})
			r := chatRequest("m")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != http.StatusOK || w.Body.String() != body {
				t.Fatalf("response = %d %q, want 200 %q", w.Code, w.Body.String(), body)
			}
			entries := metricsEntries(t, mm)
			if len(entries) != 1 {
				t.Fatalf("want 1 entry, got %d", len(entries))
			}
			entry := entries[0]
			if entry.Model != "m" || entry.Tokens.InputTokens != 56 || entry.Tokens.OutputTokens != 8 || entry.Tokens.PromptPerSecond != 63.74 || entry.Tokens.TokensPerSecond != 66.38 {
				t.Fatalf("recorded activity = %+v", entry)
			}
		})
	}
}

// TestServer_MetricsMiddleware_TensorFold runs the captured TensorFold
// responses from #1226 through the middleware and checks the client still
// receives them unchanged.
func TestServer_MetricsMiddleware_TensorFold(t *testing.T) {
	tests := []struct {
		name, file, contentType string
		input, output           int
		wantPrompt, wantGen     float64
		wantDraft, wantAcc      int
	}{
		{"JSON", "chat_completion.json", "application/json", 63, 64, 63 / 0.1146, 64 / 2.0696, 63, 36},
		{"SSE", "chat_completion_stream.sse", "text/event-stream", 59, 32, 59 / 0.2393, 32 / 0.7758, 34, 22},
		{"SSE renamed fields", "chat_completion_stream_v2.sse", "text/event-stream", 160029, 11811, 160029 / 57.476540016, 46.31119504068745, 9952, 5713},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, err := os.ReadFile(filepath.Join("usage", "testdata", "tensorfold", tt.file))
			if err != nil {
				t.Fatalf("read fixture: %v", err)
			}
			mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 0)
			cfg := config.Config{Models: map[string]config.ModelConfig{"m": {}}}
			handler := chain.New(CreateMetricsMiddleware(mm, cfg)).ThenFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tt.contentType)
				w.Write(body)
			})
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, chatRequest("m"))
			if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), body) {
				t.Fatalf("response = %d, want 200 with the fixture body", w.Code)
			}
			entries := metricsEntries(t, mm)
			if len(entries) != 1 {
				t.Fatalf("want 1 entry, got %d", len(entries))
			}
			got := entries[0].Tokens
			if entries[0].Model != "m" || got.InputTokens != tt.input || got.GeneratedTokens != tt.output || got.OutputTokens+got.ReasoningTokens != tt.output || got.CachedTokens != 0 {
				t.Fatalf("recorded activity = %+v", entries[0])
			}
			if want := tt.wantPrompt; math.Abs(got.PromptPerSecond-want) > 1e-9 {
				t.Errorf("PromptPerSecond = %v, want %v", got.PromptPerSecond, want)
			}
			if want := tt.wantGen; math.Abs(got.TokensPerSecond-want) > 1e-9 {
				t.Errorf("TokensPerSecond = %v, want %v", got.TokensPerSecond, want)
			}
			if got.DraftTokens != tt.wantDraft || got.DraftAccTokens != tt.wantAcc {
				t.Errorf("drafts = %d/%d, want %d/%d", got.DraftAccTokens, got.DraftTokens, tt.wantAcc, tt.wantDraft)
			}
		})
	}
}

func TestMetricsMonitor_RecordMetadata(t *testing.T) {
	mm := newTestMetricsMonitor(t, nil, 10, 0)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"usage":{}}`))
	r = r.WithContext(swaputil.SetContext(r.Context(), swaputil.ReqContextData{
		ModelID:  "m",
		Metadata: map[string]string{"client": "web", "trace": "abc"},
	}))

	w := httptest.NewRecorder()
	copier := newBodyCopier(w)
	copier.WriteHeader(http.StatusOK)
	copier.Write([]byte(`{"usage":{"prompt_tokens":1,"completion_tokens":2}}`))

	mm.record("m", hint.TaskChat, r, copier, 0, nil, nil)

	entries := metricsEntries(t, mm)
	if len(entries) != 1 {
		t.Fatalf("want 1 entry, got %d", len(entries))
	}
	if entries[0].Metadata["client"] != "web" {
		t.Errorf("client = %q, want web", entries[0].Metadata["client"])
	}
	if entries[0].Metadata["trace"] != "abc" {
		t.Errorf("trace = %q, want abc", entries[0].Metadata["trace"])
	}
}

// TestMetricsMonitor_RecordClientClosed covers #1029: a client that hangs up
// before a response is written must not be filed as a successful (empty-body)
// metric. It is recorded with the 499 sentinel and a client-cancelled
// ErrorMsg, and skips the capture the upstream-failure path would store.
func TestMetricsMonitor_RecordClientClosed(t *testing.T) {
	mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 5)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	w := httptest.NewRecorder()
	copier := newBodyCopier(w)
	// Nothing is ever written: this is the cold-load cancellation shape.
	copier.MarkStatus(swaputil.StatusClientClosedRequest)

	mm.record("m", hint.TaskChat, r, copier, captureAll, []byte("req"), nil)

	entries := metricsEntries(t, mm)
	if len(entries) != 1 {
		t.Fatalf("want 1 entry, got %d", len(entries))
	}
	entry := entries[0]
	if entry.RespStatusCode != swaputil.StatusClientClosedRequest {
		t.Errorf("status = %d, want %d", entry.RespStatusCode, swaputil.StatusClientClosedRequest)
	}
	if entry.ErrorMsg != "client disconnected before response" {
		t.Errorf("error_msg = %q, want client-cancelled message", entry.ErrorMsg)
	}
	if entry.HasCapture {
		t.Error("a cancelled request has no response to capture")
	}
}

// TestServer_MetricsMiddleware_ClientClosed checks the middleware derives the
// sentinel for a handler that returns without writing, and that the marker
// propagates outward to the access-log recorder so both agree.
func TestServer_MetricsMiddleware_ClientClosed(t *testing.T) {
	mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 0)
	cfg := config.Config{Models: map[string]config.ModelConfig{"m": {}}}

	proxylog := logmon.NewWriter(io.Discard)
	handler := chain.New(
		CreateRequestLogMiddleware(proxylog),
		CreateMetricsMiddleware(mm, cfg),
	).ThenFunc(func(w http.ResponseWriter, r *http.Request) {})

	ctx, cancel := context.WithCancel(context.Background())
	body := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)).WithContext(ctx)
	r.Header.Set("Content-Type", "application/json")
	r.RemoteAddr = "192.168.1.1:5000"
	cancel()

	handler.ServeHTTP(httptest.NewRecorder(), r)

	entries := metricsEntries(t, mm)
	if len(entries) != 1 {
		t.Fatalf("want 1 entry, got %d", len(entries))
	}
	if entries[0].RespStatusCode != swaputil.StatusClientClosedRequest {
		t.Errorf("activity status = %d, want %d", entries[0].RespStatusCode, swaputil.StatusClientClosedRequest)
	}
	if line := string(proxylog.GetHistory()); !strings.Contains(line, "499 0") {
		t.Errorf("access log %q should report 499", line)
	}
}

// TestServer_MetricsMiddleware_ServerSideCancelIsNotClientClosed guards the
// distinction #1029's fix depends on. The inflight middleware derives a
// cancellable context that POST /api/inflight/{id}/cancel fires, so testing
// "is this request's context done?" would report an operator cancelling a
// request from the UI as a client that hung up.
func TestServer_MetricsMiddleware_ServerSideCancelIsNotClientClosed(t *testing.T) {
	mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 0)
	cfg := config.Config{Models: map[string]config.ModelConfig{"m": {}}}

	proxylog := logmon.NewWriter(io.Discard)
	// The handler stands in for a dispatch that is cancelled mid-flight and
	// answers the still-connected client, as the proxy ErrorHandler does.
	handler := chain.New(
		CreateRequestLogMiddleware(proxylog),
		CreateMetricsMiddleware(mm, cfg),
	).ThenFunc(func(w http.ResponseWriter, r *http.Request) {
		derived, cancel := context.WithCancel(r.Context())
		defer cancel()
		cancel() // the operator cancels it
		r = r.WithContext(derived)
		if swaputil.MarkClientClosed(w, r) {
			return
		}
		w.WriteHeader(http.StatusBadGateway)
	})

	body := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.RemoteAddr = "192.168.1.1:5000"

	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)

	if w.Code != http.StatusBadGateway {
		t.Errorf("client got %d, want %d: a connected client must be answered", w.Code, http.StatusBadGateway)
	}
	entries := metricsEntries(t, mm)
	if len(entries) != 1 {
		t.Fatalf("want 1 entry, got %d", len(entries))
	}
	if entries[0].RespStatusCode == swaputil.StatusClientClosedRequest {
		t.Error("a server-side cancel must not be recorded as a client disconnect")
	}
	if line := string(proxylog.GetHistory()); strings.Contains(line, "499") {
		t.Errorf("access log %q should not report 499 for a connected client", line)
	}
}

func TestMetricsMonitor_RecordFailedRequestCapture(t *testing.T) {
	mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 5)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	reqHeaders := map[string]string{"content-type": "application/json"}

	w := httptest.NewRecorder()
	copier := newBodyCopier(w)
	copier.Header().Set("Content-Type", "application/json")
	copier.WriteHeader(http.StatusBadGateway)
	copier.Write([]byte(`{"error":{"message":"model unavailable"}}`))

	reqBody := []byte(`{"model":"m","messages":[]}`)
	mm.record("m", hint.TaskChat, r, copier, captureAll, reqBody, reqHeaders)

	entries := metricsEntries(t, mm)
	if len(entries) != 1 {
		t.Fatalf("want 1 entry, got %d", len(entries))
	}
	entry := entries[0]
	if entry.RespStatusCode != http.StatusBadGateway {
		t.Errorf("status = %d, want %d", entry.RespStatusCode, http.StatusBadGateway)
	}
	if entry.ErrorMsg != "model unavailable" {
		t.Errorf("error_msg = %q, want extracted message", entry.ErrorMsg)
	}
	if !entry.HasCapture {
		t.Fatal("failed request should capture the request so it can be inspected")
	}

	got := mm.getCaptureByID(entry.CaptureID)
	if got == nil {
		t.Fatal("capture not found")
	}
	if string(got.ReqBody) != `{"model":"m","messages":[]}` {
		t.Errorf("req body = %q", got.ReqBody)
	}
	if len(got.RespBody) != 0 {
		t.Errorf("resp body stored for failed request (len=%d); want none", len(got.RespBody))
	}
	if got.RespHeaders["Content-Type"] != "application/json" {
		t.Errorf("resp Content-Type = %q", got.RespHeaders["Content-Type"])
	}
}

func TestMetricsMonitor_RecordFailedRequestStatusFallback(t *testing.T) {
	// Non-JSON error body: ErrorMsg falls back to the HTTP status text.
	mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 5)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	w := httptest.NewRecorder()
	copier := newBodyCopier(w)
	copier.WriteHeader(http.StatusBadGateway)
	copier.Write([]byte("<html>upstream down</html>"))

	mm.record("m", hint.TaskChat, r, copier, captureAll, nil, nil)

	entries := metricsEntries(t, mm)
	if len(entries) != 1 {
		t.Fatalf("want 1 entry, got %d", len(entries))
	}
	if entries[0].ErrorMsg != "502 Bad Gateway" {
		t.Errorf("error_msg = %q, want status text", entries[0].ErrorMsg)
	}
}

func TestMetricsMonitor_RecordFailedRequestCaptureDisabled(t *testing.T) {
	mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 0) // captures disabled
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	w := httptest.NewRecorder()
	copier := newBodyCopier(w)
	copier.WriteHeader(http.StatusInternalServerError)
	copier.Write([]byte(`{"error":"boom"}`))

	mm.record("m", hint.TaskChat, r, copier, captureAll, []byte("req"), nil)

	entries := metricsEntries(t, mm)
	if len(entries) != 1 {
		t.Fatalf("want 1 entry, got %d", len(entries))
	}
	if entries[0].HasCapture {
		t.Fatal("captures disabled, HasCapture should be false")
	}
	// ErrorMsg is independent of whether captures are enabled.
	if entries[0].ErrorMsg != "boom" {
		t.Errorf("error_msg = %q, want boom", entries[0].ErrorMsg)
	}
	if mm.getCaptureByID(entries[0].CaptureID) != nil {
		t.Fatal("no capture should be stored when disabled")
	}
}

func TestMetricsMonitor_RecordDecompressionFailureSetsErrorMsg(t *testing.T) {
	mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 5)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	w := httptest.NewRecorder()
	copier := newBodyCopier(w)
	copier.Header().Set("Content-Encoding", "gzip")
	copier.WriteHeader(http.StatusOK)
	copier.Write([]byte("not-really-gzip"))

	mm.record("m", hint.TaskChat, r, copier, captureAll, []byte("req"), nil)

	entries := metricsEntries(t, mm)
	if len(entries) != 1 {
		t.Fatalf("want 1 entry, got %d", len(entries))
	}
	if entries[0].ErrorMsg == "" {
		t.Fatal("expected ErrorMsg for decompression failure")
	}
	// Raw bytes must not be stored when the body could not be decoded.
	if entries[0].HasCapture {
		t.Fatal("decompression failure should not store a capture")
	}
}

func TestMetricsMonitor_DecodeResponseBody(t *testing.T) {
	mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 5)

	// No Content-Encoding: body returned unchanged.
	w := httptest.NewRecorder()
	copier := newBodyCopier(w)
	copier.Write([]byte("plain"))
	got, err := mm.decodeResponseBody(copier, "/p")
	if err != nil || string(got) != "plain" {
		t.Fatalf("plain body = %q, err = %v", got, err)
	}

	// Bogus gzip payload: returns an error and no body (no raw bytes kept).
	w2 := httptest.NewRecorder()
	copier2 := newBodyCopier(w2)
	copier2.Header().Set("Content-Encoding", "gzip")
	copier2.Write([]byte("not-really-gzip"))
	got, err = mm.decodeResponseBody(copier2, "/p")
	if err == nil {
		t.Fatal("expected decompression error")
	}
	if got != nil {
		t.Errorf("expected nil body on failure, got %q", got)
	}
}

func TestServer_ExtractErrorMessage(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"openai object", `{"error":{"message":"rate limited"}}`, "rate limited"},
		{"string error", `{"error":"bad request"}`, "bad request"},
		{"message field", `{"message":"nope"}`, "nope"},
		{"detail field", `{"detail":"oops"}`, "oops"},
		{"object error ignored", `{"error":{"code":42}}`, ""},
		{"no error", `{"usage":{}}`, ""},
		{"invalid json", `not-json`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractErrorMessage([]byte(tc.body)); got != tc.want {
				t.Errorf("extractErrorMessage = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestServer_MetricsMiddleware_UpstreamAudioCaptureSkipsRespBody verifies that
// an /upstream/<model>/v1/audio/speech request uses the path-specific capture
// mask (headers only) rather than falling back to captureAll.
func TestServer_MetricsMiddleware_UpstreamAudioCaptureSkipsRespBody(t *testing.T) {
	mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 100, 5)
	cfg := config.Config{Models: map[string]config.ModelConfig{"m1": {}}}

	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("BINARY-AUDIO-DATA"))
	})
	handler := CreateMetricsMiddleware(mm, cfg)(inner)

	req := httptest.NewRequest(http.MethodPost, "/upstream/m1/v1/audio/speech", strings.NewReader(`{"model":"m1"}`))
	handler.ServeHTTP(httptest.NewRecorder(), req)

	entries := metricsEntries(t, mm)
	if len(entries) == 0 {
		t.Fatal("no metrics recorded")
	}
	last := entries[len(entries)-1]
	if !last.HasCapture {
		t.Fatal("expected capture to be stored")
	}
	cap := mm.getCaptureByID(last.CaptureID)
	if cap == nil {
		t.Fatal("capture not found")
	}
	if len(cap.RespBody) != 0 {
		t.Errorf("RespBody stored for /upstream audio route (len=%d); want path-specific mask to skip body", len(cap.RespBody))
	}
	if len(cap.RespHeaders) == 0 {
		t.Error("RespHeaders not stored; want captureRespHeaders mask")
	}
}

func TestMetricsMonitor_RecordStoresHint(t *testing.T) {
	mm := newTestMetricsMonitor(t, nil, 10, 0)
	ctx, h := hint.New(httptest.NewRequest(http.MethodPost, "/", nil).Context())
	h.Route = hint.RoutePeer
	h.PeerID = "cloud"
	h.Upstream = hint.VLLM
	r := httptest.NewRequest(http.MethodPost, "/v1/embeddings", nil).WithContext(ctx)

	copier := newBodyCopier(httptest.NewRecorder())
	copier.Header().Set("Content-Type", "application/json")
	copier.WriteHeader(http.StatusOK)
	copier.Write([]byte(`{"usage":{"prompt_tokens":10,"completion_tokens":20},"metrics":{"time_to_first_token_ms":100,"mean_itl_ms":20}}`))

	mm.record("m", hint.TaskEmbedding, r, copier, 0, nil, nil)

	entries := metricsEntries(t, mm)
	require.Len(t, entries, 1)
	e := entries[0]
	assert.Equal(t, string(hint.TaskEmbedding), e.Task)
	assert.Equal(t, string(hint.RoutePeer), e.Route)
	assert.Equal(t, "cloud", e.PeerID)
	// The vLLM hint selects the vLLM extractor, which reads metrics only.
	assert.InDelta(t, 50.0, e.Tokens.TokensPerSecond, 1e-9)
	assert.Equal(t, -1, e.Tokens.ReasoningTokens)
}

func TestMetricsMonitor_RecordHipfire(t *testing.T) {
	for _, upstream := range []hint.Upstream{hint.Hipfire, hint.Unknown} {
		for _, streaming := range []bool{false, true} {
			mm := newTestMetricsMonitor(t, nil, 10, 0)
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			ctx, h := hint.New(r.Context())
			h.Upstream = upstream
			r = r.WithContext(ctx)
			body := `{"usage":{"prompt_tokens":12,"completion_tokens":7,"prompt_tokens_details":{"cached_tokens":4}},"timings":{"prefill_tok_s":200,"decode_tok_s":40}}`
			copier := newBodyCopier(httptest.NewRecorder())
			if streaming {
				copier.Header().Set("Content-Type", "text/event-stream")
				body = "data: " + body + "\n\ndata: [DONE]\n\n"
			} else {
				copier.Header().Set("Content-Type", "application/json")
			}
			copier.WriteHeader(http.StatusOK)
			copier.Write([]byte(body))
			mm.record("hipfire", hint.TaskChat, r, copier, 0, nil, nil)
			entries := metricsEntries(t, mm)
			require.Len(t, entries, 1)
			tokens := entries[0].Tokens
			assert.Equal(t, 12, tokens.InputTokens)
			assert.Equal(t, 7, tokens.OutputTokens)
			assert.Equal(t, 4, tokens.CachedTokens)
			assert.Equal(t, 200.0, tokens.PromptPerSecond)
			assert.Equal(t, 40.0, tokens.TokensPerSecond)
		}
	}
}

func TestMetricsMonitor_RecordWithoutHint(t *testing.T) {
	mm := newTestMetricsMonitor(t, nil, 10, 0)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	copier := newBodyCopier(httptest.NewRecorder())
	copier.WriteHeader(http.StatusOK)
	copier.Write([]byte(`{"error":"boom"}`))

	mm.record("m", hint.TaskChat, r, copier, 0, nil, nil)

	entries := metricsEntries(t, mm)
	require.Len(t, entries, 1)
	assert.Equal(t, "chat", entries[0].Task)
	assert.Empty(t, entries[0].Route)
	assert.Empty(t, entries[0].PeerID)
}

func TestMetricsMonitor_NoCaptureHeaderFlag(t *testing.T) {
	record := func(header string, grants ...grant.Grant) ActivityLogEntry {
		mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 5)
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		if header != "" {
			r.Header.Set("X-Llama-Swap-No-Capture", header)
		}
		id := &auth.Identity{}
		for _, g := range grants {
			id.Grants().Set(g)
		}
		r = r.WithContext(auth.NewContext(r.Context(), id))

		copier := newBodyCopier(httptest.NewRecorder())
		copier.Header().Set("Content-Type", "application/json")
		copier.WriteHeader(http.StatusOK)
		copier.Write([]byte(`{"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
		mm.record("m", hint.TaskChat, r, copier, captureAll, []byte(`{}`), nil)
		entries := metricsEntries(t, mm)
		if len(entries) != 1 {
			t.Fatalf("want 1 entry, got %d", len(entries))
		}
		return entries[0]
	}

	if e := record("1", grant.AllowHeaderFlag("no-capture")); e.HasCapture {
		t.Error("granted no-capture flag still stored a capture")
	}
	if e := record("1"); !e.HasCapture {
		t.Error("no-capture flag without the grant must be ignored")
	}
	if e := record("false", grant.AllowHeaderFlag("no-capture")); !e.HasCapture {
		t.Error("no-capture: false must still capture")
	}
	if e := record("", grant.SkipCapture); e.HasCapture {
		t.Error("skipCapture grant still stored a capture")
	}
	if e := record("", grant.FullAccess...); !e.HasCapture {
		t.Error("full access must not include skipCapture")
	}
}

func TestServer_MetricsMiddleware_PromptTimingIncludesCache(t *testing.T) {
	const fullTiming = `{"timings":{"prompt_n":4118,"cache_n":4096,"predicted_n":16,"prompt_per_second":617}}`
	const browserTiming = `{"timings":{"prompt_n":22,"cache_n":4096,"predicted_n":16,"prompt_per_second":617}}`
	const usageOnly = `{"usage":{"input_tokens":22,"cache_read_input_tokens":4096,"output_tokens":16}}`
	for _, tc := range []struct {
		name, body, contentType string
		marked                  bool
	}{
		{"native JSON", fullTiming, "application/json", true},
		{"native stream without usage", "data: " + fullTiming + "\n\ndata: [DONE]\n\n", "text/event-stream", true},
		{"browser stream", "data: " + browserTiming + "\n\ndata: [DONE]\n\n", "text/event-stream", false},
		{"usage without timings", usageOnly, "application/json", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 0)
			cfg := config.Config{Models: map[string]config.ModelConfig{"m": {}}}
			handler := chain.New(CreateMetricsMiddleware(mm, cfg)).ThenFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				if tc.marked {
					w.Header().Set(promptTimingIncludesCacheHeader, "1")
				}
				io.WriteString(w, tc.body)
			})
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, chatRequest("m"))
			require.Equal(t, http.StatusOK, w.Code)
			require.Equal(t, tc.body, w.Body.String())
			require.Empty(t, w.Result().Header.Get(promptTimingIncludesCacheHeader))
			entries := metricsEntries(t, mm)
			require.Len(t, entries, 1)
			require.Equal(t, 4118, entries[0].Tokens.InputTokens)
			require.Equal(t, 4096, entries[0].Tokens.CachedTokens)
			require.Equal(t, 22, entries[0].Tokens.InputTokens-entries[0].Tokens.CachedTokens)
		})
	}
}

func TestServer_ProcessStreamingResponse_WrappedResponsesUsage(t *testing.T) {
	body := []byte("data: {\"event\":\"response.completed\",\"data\":{\"response\":{\"usage\":{\"input_tokens\":80,\"output_tokens\":25},\"metrics\":{\"mean_itl_ms\":20}}}}\n\n")
	entry, err := usage.Extract(hint.Unknown, "/v1/chat/completions", "text/event-stream", body, time.Now())
	splitGeneratedTokens(&entry.Tokens)
	if err != nil {
		t.Fatalf("processStreamingResponse: %v", err)
	}
	if entry.Tokens.InputTokens != 80 || entry.Tokens.GeneratedTokens != 25 || entry.Tokens.OutputTokens != 25 {
		t.Fatalf("tokens = %+v", entry.Tokens)
	}
	if entry.Tokens.TokensPerSecond != 50 {
		t.Errorf("TokensPerSecond = %v, want 50", entry.Tokens.TokensPerSecond)
	}
}

func TestServer_ProcessStreamingResponse_AuthoritativeReasoningZero(t *testing.T) {
	body := []byte("data: {\"response\":{\"usage\":{\"input_tokens\":8,\"output_tokens\":5,\"output_tokens_details\":{\"reasoning_tokens\":0}}}}\n\n")
	entry, err := usage.Extract(hint.Unknown, "/v1/chat/completions", "text/event-stream", body, time.Now())
	splitGeneratedTokens(&entry.Tokens)
	if err != nil {
		t.Fatalf("processStreamingResponse: %v", err)
	}
	if entry.Tokens.ReasoningTokens < 0 {
		t.Fatal("numeric reasoning zero was not treated as authoritative")
	}
	if entry.Tokens.GeneratedTokens != 5 || entry.Tokens.ReasoningTokens != 0 || entry.Tokens.OutputTokens != 5 {
		t.Fatalf("tokens = %+v", entry.Tokens)
	}
}

func TestServer_ProcessStreamingResponse_AuthoritativeTokenZeros(t *testing.T) {
	body := []byte("data: {\"usage\":{\"prompt_tokens\":8,\"completion_tokens\":5,\"prompt_tokens_details\":{\"cached_tokens\":2},\"completion_tokens_details\":{\"reasoning_tokens\":3}}}\n\n" +
		"data: {\"usage\":{\"prompt_tokens\":0,\"completion_tokens\":0,\"prompt_tokens_details\":{\"cached_tokens\":0},\"completion_tokens_details\":{\"reasoning_tokens\":0}}}\n\n")
	entry, err := usage.Extract(hint.Unknown, "/v1/chat/completions", "text/event-stream", body, time.Now())
	splitGeneratedTokens(&entry.Tokens)
	if err != nil {
		t.Fatalf("processStreamingResponse: %v", err)
	}
	if entry.Tokens.ReasoningTokens < 0 {
		t.Fatal("numeric reasoning zero was not treated as authoritative")
	}
	if entry.Tokens.InputTokens != 0 || entry.Tokens.GeneratedTokens != 0 ||
		entry.Tokens.CachedTokens != 0 || entry.Tokens.ReasoningTokens != 0 || entry.Tokens.OutputTokens != 0 {
		t.Fatalf("tokens = %+v", entry.Tokens)
	}
}

func TestServer_ProcessStreamingResponse_NullTokensDoNotOverride(t *testing.T) {
	body := []byte("data: {\"usage\":{\"prompt_tokens\":8,\"completion_tokens\":5,\"prompt_tokens_details\":{\"cached_tokens\":2},\"completion_tokens_details\":{\"reasoning_tokens\":3}}}\n\n" +
		"data: {\"usage\":{\"prompt_tokens\":null,\"completion_tokens\":null,\"prompt_tokens_details\":{\"cached_tokens\":null},\"completion_tokens_details\":{\"reasoning_tokens\":null}}}\n\n")
	entry, err := usage.Extract(hint.Unknown, "/v1/chat/completions", "text/event-stream", body, time.Now())
	splitGeneratedTokens(&entry.Tokens)
	if err != nil {
		t.Fatalf("processStreamingResponse: %v", err)
	}
	if entry.Tokens.InputTokens != 8 || entry.Tokens.GeneratedTokens != 5 ||
		entry.Tokens.CachedTokens != 2 || entry.Tokens.ReasoningTokens != 3 || entry.Tokens.OutputTokens != 2 {
		t.Fatalf("tokens = %+v", entry.Tokens)
	}
}

func TestServer_RecordMetrics_WrappedResponsesUsage(t *testing.T) {
	mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 0)
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	w := httptest.NewRecorder()
	copier := newBodyCopier(w)
	copier.Header().Set("Content-Type", "application/json")
	copier.WriteHeader(http.StatusOK)
	copier.Write([]byte(`{"data":{"response":{"usage":{"input_tokens":120,"output_tokens":45}}}}`))

	mm.record("m", hint.TaskChat, r, copier, 0, nil, nil)

	entries := metricsEntries(t, mm)
	if len(entries) != 1 {
		t.Fatalf("want 1 entry, got %d", len(entries))
	}
	if entries[0].Tokens.InputTokens != 120 || entries[0].Tokens.GeneratedTokens != 45 || entries[0].Tokens.OutputTokens != 45 {
		t.Fatalf("tokens = %+v", entries[0].Tokens)
	}
}

func TestServer_ParseMetrics_ReasoningTokens(t *testing.T) {
	tests := []struct {
		name              string
		usage             string
		wantGenerated     int
		wantReasoning     int
		wantOutput        int
		wantAuthoritative bool
	}{
		{
			name:              "chat completions",
			usage:             `{"completion_tokens":21,"completion_tokens_details":{"reasoning_tokens":8}}`,
			wantGenerated:     21,
			wantReasoning:     8,
			wantOutput:        13,
			wantAuthoritative: true,
		},
		{
			name:              "responses",
			usage:             `{"output_tokens":12,"output_tokens_details":{"reasoning_tokens":3}}`,
			wantGenerated:     12,
			wantReasoning:     3,
			wantOutput:        9,
			wantAuthoritative: true,
		},
		{
			name:              "authoritative zero",
			usage:             `{"completion_tokens":5,"completion_tokens_details":{"reasoning_tokens":0}}`,
			wantGenerated:     5,
			wantReasoning:     0,
			wantOutput:        5,
			wantAuthoritative: true,
		},
		{
			name:              "null is missing",
			usage:             `{"completion_tokens":5,"completion_tokens_details":{"reasoning_tokens":null}}`,
			wantGenerated:     5,
			wantReasoning:     -1,
			wantOutput:        5,
			wantAuthoritative: false,
		},
		{
			name:              "reasoning is clamped",
			usage:             `{"completion_tokens":5,"completion_tokens_details":{"reasoning_tokens":8}}`,
			wantGenerated:     5,
			wantReasoning:     5,
			wantOutput:        0,
			wantAuthoritative: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			entry, err := usage.Extract(hint.Unknown, "/v1/chat/completions", "application/json", []byte(`{"usage":`+test.usage+`}`), time.Now())
			splitGeneratedTokens(&entry.Tokens)
			if err != nil {
				t.Fatalf("parseMetrics: %v", err)
			}
			if entry.Tokens.GeneratedTokens != test.wantGenerated ||
				entry.Tokens.ReasoningTokens != test.wantReasoning ||
				entry.Tokens.OutputTokens != test.wantOutput {
				t.Fatalf("tokens = %+v", entry.Tokens)
			}
			if (entry.Tokens.ReasoningTokens >= 0) != test.wantAuthoritative {
				t.Fatalf("reasoningTokensReported = %v, want %v", (entry.Tokens.ReasoningTokens >= 0), test.wantAuthoritative)
			}
		})
	}
}

func TestServer_ExtractReasoningContent(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{"chat reasoning_content", `{"choices":[{"message":{"reasoning_content":"think"}}]}`, "think"},
		{"chat reasoning", `{"choices":[{"message":{"reasoning":"think"}}]}`, "think"},
		{"anthropic thinking", `{"content":[{"type":"thinking","thinking":"one"}]}`, "one"},
		{"anthropic", `{"content":[{"type":"thinking","text":"one"},{"type":"text","text":"answer"},{"type":"thinking","text":"two"}]}`, "onetwo"},
		{"responses wrapped", `{"data":{"response":{"output":[{"type":"reasoning","content":[{"type":"reasoning_text","text":"one"},{"type":"reasoning_text","text":"two"}]}]}}}`, "onetwo"},
		{"responses summary", `{"output":[{"type":"reasoning","summary":[{"type":"summary_text","text":"why"}]}]}`, "why"},
		{"native", `{"reasoning_content":"think"}`, "think"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := extractReasoningContent([]byte(test.body)); got != test.want {
				t.Fatalf("extractReasoningContent = %q, want %q", got, test.want)
			}
		})
	}
}

func TestServer_ExtractStreamingReasoningContent(t *testing.T) {
	body := []byte("data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"one\"}}]}\n\n" +
		"data: {\"delta\":{\"thinking\":\"two\"}}\n\n" +
		"data: {\"data\":{\"type\":\"response.reasoning_text.delta\",\"delta\":\"three\"}}\n\n" +
		"data: [DONE]\n\n")
	if got := extractStreamingReasoningContent(body); got != "onetwothree" {
		t.Fatalf("extractStreamingReasoningContent = %q", got)
	}
}

func TestServer_ResolveReasoningTokenizerTarget(t *testing.T) {
	cfg := config.Config{
		Models: map[string]config.ModelConfig{
			"local":  {Proxy: "http://127.0.0.1:8080/api/"},
			"unsafe": {Proxy: "ftp://127.0.0.1/models"},
		},
		Peers: config.PeerDictionaryConfig{
			"remote": {
				Proxy:  "https://peer.example/base/",
				ApiKey: "secret",
				Models: []string{"org/model"},
			},
		},
	}

	tests := []struct {
		name       string
		model      string
		wantURL    string
		wantAPIKey string
		wantOK     bool
	}{
		{"local", "local", "http://127.0.0.1:8080/api/tokenize", "", true},
		{"peer fully qualified", "remote/org/model", "https://peer.example/base/upstream/org/model/tokenize", "secret", true},
		{"peer unique bare name", "org/model", "https://peer.example/base/upstream/org/model/tokenize", "secret", true},
		{"unsupported local scheme", "unsafe", "", "", false},
		{"unknown", "missing", "", "", false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			target, ok := resolveReasoningTokenizerTarget(cfg, test.model)
			if ok != test.wantOK || target.URL != test.wantURL || target.APIKey != test.wantAPIKey {
				t.Fatalf("target = %+v, ok=%v", target, ok)
			}
		})
	}
}

func TestMetricsMonitor_SkipReasoningAfterPeerChange(t *testing.T) {
	cfg := config.Config{Peers: config.PeerDictionaryConfig{
		"first": {Proxy: "http://127.0.0.1:1", Models: []string{"shared"}},
	}}
	target, ok := resolveReasoningTokenizerTarget(cfg, "shared")
	require.True(t, ok)
	require.Equal(t, "first", target.PeerID)

	mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 0)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	ctx, h := hint.New(req.Context())
	h.Route, h.PeerID = hint.RoutePeer, "second"
	copier := newBodyCopier(httptest.NewRecorder())
	copier.tokenizerTarget = target
	copier.Header().Set("Content-Type", "application/json")
	copier.Write([]byte(`{"choices":[{"message":{"reasoning_content":"think"}}],"usage":{"prompt_tokens":2,"completion_tokens":7}}`))
	mm.record("shared", hint.TaskChat, req.WithContext(ctx), copier, captureAll, nil, nil)
	rows := metricsEntries(t, mm)
	require.Len(t, rows, 1)
	require.Equal(t, "second", rows[0].PeerID)
	require.Equal(t, 7, rows[0].Tokens.GeneratedTokens)
	require.False(t, mm.asyncStarted, "reasoning must not go to the former peer")
}

func TestServer_TokenizeReasoning_VLLMFallbackAndPeerAuth(t *testing.T) {
	var requests atomic.Int32
	tokenizer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "Bearer secret" || r.Header.Get("x-api-key") != "secret" {
			t.Errorf("auth headers = %q, %q", r.Header.Get("Authorization"), r.Header.Get("x-api-key"))
		}
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode payload: %v", err)
			http.Error(w, "bad payload", http.StatusBadRequest)
			return
		}
		if _, llamaRequest := payload["content"]; llamaRequest {
			http.Error(w, "use vLLM shape", http.StatusBadRequest)
			return
		}
		if payload["prompt"] != "reasoning" || payload["add_special_tokens"] != false {
			t.Errorf("payload = %+v", payload)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"count":3}`))
	}))
	defer tokenizer.Close()

	got, ok := tokenizeReasoning(context.Background(), tokenizer.Client(), reasoningTokenizerTarget{
		URL:    tokenizer.URL,
		APIKey: "secret",
	}, "reasoning")
	if !ok || got != 3 {
		t.Fatalf("tokenizeReasoning = %d, %v", got, ok)
	}
	if requests.Load() != 2 {
		t.Fatalf("requests = %d, want 2", requests.Load())
	}
}

func TestServer_TokenizeReasoning_DoesNotFollowRedirects(t *testing.T) {
	var redirectedRequests atomic.Int32
	redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectedRequests.Add(1)
		if r.Header.Get("Authorization") != "" || r.Header.Get("x-api-key") != "" {
			t.Errorf("redirect leaked auth headers: %q, %q", r.Header.Get("Authorization"), r.Header.Get("x-api-key"))
		}
		w.Write([]byte(`{"tokens":[1]}`))
	}))
	defer redirectTarget.Close()

	var tokenizerRequests atomic.Int32
	tokenizer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenizerRequests.Add(1)
		if r.Header.Get("Authorization") != "Bearer secret" || r.Header.Get("x-api-key") != "secret" {
			t.Errorf("auth headers = %q, %q", r.Header.Get("Authorization"), r.Header.Get("x-api-key"))
		}
		http.Redirect(w, r, redirectTarget.URL, http.StatusTemporaryRedirect)
	}))
	defer tokenizer.Close()

	client := newReasoningHTTPClient()
	defer client.CloseIdleConnections()
	if got, ok := tokenizeReasoning(context.Background(), client, reasoningTokenizerTarget{
		URL:    tokenizer.URL,
		APIKey: "secret",
	}, "reasoning"); ok || got != 0 {
		t.Fatalf("tokenizeReasoning = %d, %v", got, ok)
	}
	if tokenizerRequests.Load() != 2 {
		t.Fatalf("tokenizer requests = %d, want 2", tokenizerRequests.Load())
	}
	if redirectedRequests.Load() != 0 {
		t.Fatalf("redirected requests = %d, want 0", redirectedRequests.Load())
	}
}

func TestServer_TokenizeReasoning_RejectsUnsupportedScheme(t *testing.T) {
	if got, ok := tokenizeReasoning(context.Background(), newReasoningHTTPClient(), reasoningTokenizerTarget{
		URL: "ftp://peer.example/tokenize",
	}, "reasoning"); ok || got != 0 {
		t.Fatalf("tokenizeReasoning = %d, %v", got, ok)
	}
}

func TestMetricsMonitor_ReasoningUpdateWithoutCaptures(t *testing.T) {
	tokenizer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"tokens":[1,2,3]}`))
	}))
	defer tokenizer.Close()

	mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 0)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	w := httptest.NewRecorder()
	copier := newBodyCopier(w)
	copier.Header().Set("Content-Type", "application/json")
	copier.Write([]byte(`{"choices":[{"message":{"reasoning_content":"think"}}],"usage":{"prompt_tokens":2,"completion_tokens":7}}`))
	copier.tokenizerTarget = reasoningTokenizerTarget{URL: tokenizer.URL}
	mm.record("m", hint.TaskChat, r, copier, captureAll, nil, nil)

	deadline := time.Now().Add(time.Second)
	for {
		entries := metricsEntries(t, mm)
		if len(entries) == 1 && entries[0].Tokens.ReasoningTokens == 3 {
			if entries[0].Tokens.GeneratedTokens != 7 || entries[0].Tokens.OutputTokens != 4 {
				t.Fatalf("tokens = %+v", entries[0].Tokens)
			}
			if entries[0].HasCapture {
				t.Fatal("capture should remain disabled")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("reasoning update did not persist: %+v", entries)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestMetricsMonitor_WrappedResponsesReasoning(t *testing.T) {
	tokenizer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Content string `json:"content"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Content != "why now" {
			t.Errorf("reasoning request = %q, err=%v", request.Content, err)
		}
		io.WriteString(w, `{"count":2}`)
	}))
	defer tokenizer.Close()

	mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 0)
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	copier := newBodyCopier(httptest.NewRecorder())
	copier.tokenizerTarget = reasoningTokenizerTarget{URL: tokenizer.URL}
	copier.Header().Set("Content-Type", "text/event-stream")
	io.WriteString(copier, `data:{"event":"response.reasoning_text.delta","data":{"delta":"why"}}

data: {"type":"response.reasoning_summary_text.delta","data":{"delta":" now"}}

data: {"event":"response.output_text.delta","data":{"delta":"answer"}}

data: {"event":"response.completed","data":{"response":{"usage":{"output_tokens":7}}}}

data: [DONE]

`)
	mm.record("m", hint.TaskChat, r, copier, 0, nil, nil)
	require.Eventually(t, func() bool {
		entries := metricsEntries(t, mm)
		return len(entries) == 1 && entries[0].Tokens.GeneratedTokens == 7 &&
			entries[0].Tokens.ReasoningTokens == 2 && entries[0].Tokens.OutputTokens == 5
	}, 2*time.Second, 5*time.Millisecond)
}

func TestMetricsMonitor_AuthoritativeReasoningZeroSkipsTokenizer(t *testing.T) {
	called := make(chan struct{}, 1)
	tokenizer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called <- struct{}{}
		w.Write([]byte(`{"tokens":[1]}`))
	}))
	defer tokenizer.Close()

	mm := newTestMetricsMonitor(t, nil, 10, 0)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	w := httptest.NewRecorder()
	copier := newBodyCopier(w)
	copier.Header().Set("Content-Type", "application/json")
	copier.Write([]byte(`{"choices":[{"message":{"reasoning_content":"should not tokenize"}}],"usage":{"completion_tokens":5,"completion_tokens_details":{"reasoning_tokens":0}}}`))
	copier.tokenizerTarget = reasoningTokenizerTarget{URL: tokenizer.URL}
	mm.record("m", hint.TaskChat, r, copier, 0, nil, nil)

	select {
	case <-called:
		t.Fatal("tokenizer was called for an authoritative reasoning zero")
	case <-time.After(50 * time.Millisecond):
	}
	entries := metricsEntries(t, mm)
	if len(entries) != 1 || entries[0].Tokens.GeneratedTokens != 5 ||
		entries[0].Tokens.ReasoningTokens != 0 || entries[0].Tokens.OutputTokens != 5 {
		t.Fatalf("entries = %+v", entries)
	}
}

func TestServer_ReasoningTokenizationProtectsModelDuringSwap(t *testing.T) {
	if _, err := exec.LookPath("sleep"); err != nil {
		t.Skip("requires sleep to stand in for a managed model process")
	}
	streamStarted := make(chan struct{})
	finishStream := make(chan struct{})
	tokenizerStarted := make(chan struct{})
	finishTokenizer := make(chan struct{})
	finishStreamOnce := sync.OnceFunc(func() { close(finishStream) })
	finishTokenizerOnce := sync.OnceFunc(func() { close(finishTokenizer) })

	inkling := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"abcd\"}}]}\n\n")
			w.(http.Flusher).Flush()
			close(streamStarted)
			<-finishStream
			io.WriteString(w, "data: {\"usage\":{\"completion_tokens\":7}}\n\ndata: [DONE]\n\n")
		case "/v1/models":
			io.WriteString(w, `{"data":[]}`)
		case "/tokenize":
			close(tokenizerStarted)
			<-finishTokenizer
			io.WriteString(w, `{"tokens":[1,2,3]}`)
		default:
			t.Errorf("unexpected Inkling path %s", r.URL.Path)
		}
	}))
	defer inkling.Close()
	defer finishStreamOnce()
	defer finishTokenizerOnce()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"usage":{"completion_tokens":1}}`)
	}))
	defer other.Close()

	cfg := config.Config{Models: map[string]config.ModelConfig{
		"inkling": {Cmd: "sleep 60", Proxy: inkling.URL, CheckEndpoint: "none", Memory: 6},
		"other":   {Cmd: "sleep 60", Proxy: other.URL, CheckEndpoint: "none", Memory: 6},
	}}
	cfg.Routing.Router.Settings.Matrix = &config.MatrixConfig{Capacity: 10}
	local, err := router.NewMatrix(cfg, logmon.NewGroup(io.Discard, true, true, true))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, local.Shutdown(time.Second)) })
	mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 0)
	handler := CreateMetricsMiddleware(mm, cfg)(local)
	start := func(model string) <-chan *httptest.ResponseRecorder {
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, chatRequest(model))
			done <- w
		}()
		return done
	}
	waitFor := func(ch <-chan struct{}, description string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for " + description)
		}
	}

	firstDone := start("inkling")
	waitFor(streamStarted, "Inkling stream")
	secondDone := start("other")
	finishStreamOnce()
	waitFor(tokenizerStarted, "Inkling tokenizer")
	select {
	case response := <-firstDone:
		require.Equal(t, http.StatusOK, response.Code)
		require.Contains(t, response.Body.String(), "[DONE]")
	case <-time.After(2 * time.Second):
		t.Fatal("tokenizer held up the completed HTTP response")
	}
	require.Equal(t, process.StateReady, local.RunningModels()["inkling"])
	select {
	case <-secondDone:
		t.Fatal("competing request evicted Inkling while tokenization was pending")
	case <-time.After(30 * time.Millisecond):
	}
	finishTokenizerOnce()
	select {
	case response := <-secondDone:
		require.Equal(t, http.StatusOK, response.Code)
	case <-time.After(2 * time.Second):
		t.Fatal("competing request did not run after tokenization")
	}
	require.Eventually(t, func() bool {
		for _, entry := range metricsEntries(t, mm) {
			if entry.Model == "inkling" {
				return entry.Tokens.ReasoningTokens == 3 && entry.Tokens.OutputTokens == 4
			}
		}
		return false
	}, 2*time.Second, 5*time.Millisecond)
}

func TestMetricsMonitor_ReasoningUpdatesAreConcurrencyBounded(t *testing.T) {
	started := make(chan struct{}, maxConcurrentReasoningUpdates+1)
	release := make(chan struct{})
	tokenizer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-release
		w.Write([]byte(`{"tokens":[1]}`))
	}))
	defer tokenizer.Close()

	mm := newTestMetricsMonitor(t, nil, 10, 0)
	target := reasoningTokenizerTarget{URL: tokenizer.URL}
	for range maxConcurrentReasoningUpdates + 1 {
		entry, ok := mm.queueMetrics(ActivityLogEntry{Tokens: TokenMetrics{
			GeneratedTokens: 5,
			OutputTokens:    5,
		}})
		if !ok {
			t.Fatal("queueMetrics failed")
		}
		mm.queueReasoningUpdate(entry.ID, target, "think", nil)
	}
	for range maxConcurrentReasoningUpdates {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for tokenizer requests")
		}
	}
	select {
	case <-started:
		t.Fatalf("more than %d tokenizer requests ran concurrently", maxConcurrentReasoningUpdates)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("queued tokenizer request did not run after a worker became available")
	}
	deadline := time.Now().Add(time.Second)
	for {
		entries := metricsEntries(t, mm)
		updated := len(entries) == maxConcurrentReasoningUpdates+1
		for _, entry := range entries {
			updated = updated && entry.Tokens.ReasoningTokens == 1 && entry.Tokens.OutputTokens == 4
		}
		if updated {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("queued reasoning updates did not persist: %+v", entries)
		}
		time.Sleep(time.Millisecond)
	}
	if err := mm.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestMetricsMonitor_ReasoningLeaseReleasedOnQueueFullAndShutdown(t *testing.T) {
	started := make(chan struct{}, maxConcurrentReasoningUpdates)
	release := make(chan struct{})
	tokenizer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		started <- struct{}{}
		<-release
		io.WriteString(w, `{"count":1}`)
	}))
	defer tokenizer.Close()
	defer close(release)

	mm := newTestMetricsMonitor(t, nil, 10, 0)
	mm.asyncJobs = make(chan reasoningUpdate, 1)
	target := reasoningTokenizerTarget{URL: tokenizer.URL}
	for id := range maxConcurrentReasoningUpdates {
		mm.queueReasoningUpdate(id, target, "think", nil)
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("tokenizer worker did not start")
		}
	}
	newLease := func() (*swaputil.ModelResponseLease, *atomic.Int32) {
		ctx, lease := swaputil.WithModelResponseLease(context.Background())
		released := &atomic.Int32{}
		swaputil.ReleaseModelAfterResponse(ctx, func() { released.Add(1) })
		return lease, released
	}
	queued, queuedReleased := newLease()
	mm.queueReasoningUpdate(5, target, "think", queued)
	require.Zero(t, queuedReleased.Load())
	dropped, droppedReleased := newLease()
	mm.queueReasoningUpdate(6, target, "think", dropped)
	require.EqualValues(t, 1, droppedReleased.Load(), "a full queue must release immediately")

	require.NoError(t, mm.Close())
	require.Eventually(t, func() bool { return queuedReleased.Load() == 1 }, time.Second, time.Millisecond)
	queued.Release()
	dropped.Release()
	require.EqualValues(t, 1, queuedReleased.Load())
	require.EqualValues(t, 1, droppedReleased.Load())
}
