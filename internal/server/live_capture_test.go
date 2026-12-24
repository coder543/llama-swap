package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/auth"
	"github.com/mostlygeek/llama-swap/internal/auth/grant"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/stretchr/testify/require"
)

func TestServer_LiveCapture(t *testing.T) {
	first, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	local := newStubRouter([]string{"m"}, "")
	local.serveHTTP = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Set-Cookie", "secret")
		io.WriteString(w, "data: first\n\n")
		close(first)
		<-resume
		io.WriteString(w, "data: {\"usage\":{\"completion_tokens\":7}}\n\n")
	}
	s := newTestServerWithConfig(configWithModels("m"), local, newStubRouter(nil, ""))
	s.metrics = newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 5)
	s.routes()
	server := httptest.NewServer(s)
	defer server.Close()
	req := chatRequest("m")
	req.Header.Set("Cookie", "secret")
	go func() { defer close(done); s.ServeHTTP(httptest.NewRecorder(), req) }()
	defer func() {
		select {
		case <-resume:
		default:
			close(resume)
		}
		<-done
	}()
	<-first
	entry := s.inflight.Current().Requests[0]
	require.True(t, entry.Viewable)
	client := http.Client{Timeout: 3 * time.Second}
	path := server.URL + "/api/inflight/" + entry.ID + "/capture"
	resp, err := client.Get(path)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, 200, resp.StatusCode)
	dec := json.NewDecoder(resp.Body)
	var head liveUpdate
	require.NoError(t, dec.Decode(&head))
	require.Contains(t, string(head.Request.ReqBody), "m")
	require.Equal(t, "[REDACTED]", head.Request.ReqHeaders["Cookie"])
	require.Equal(t, "[REDACTED]", head.Headers["Set-Cookie"])
	require.Equal(t, "data: first\n\n", string(head.Delta))
	require.False(t, head.Done)
	close(resume)
	<-done
	var rest string
	for {
		var next liveUpdate
		require.NoError(t, dec.Decode(&next))
		require.Nil(t, next.Request)
		rest += string(next.Delta)
		if next.Done {
			require.Positive(t, next.Activity.ID)
			require.Equal(t, 7, next.Activity.Tokens.GeneratedTokens)
			break
		}
	}
	require.Equal(t, "data: {\"usage\":{\"completion_tokens\":7}}\n\n", rest)
	late, err := client.Get(path)
	require.NoError(t, err)
	late.Body.Close()
	require.Equal(t, 404, late.StatusCode)
}

func TestServer_LiveCaptureExcluded(t *testing.T) {
	for _, size := range []int{0, 5} {
		cfg := configWithModels("m")
		tracker := newInflightTracker()
		mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, size)
		req := chatRequest("m")
		if size > 0 {
			identity := &auth.Identity{}
			identity.Grants().Set(grant.SkipCapture)
			req = req.WithContext(auth.NewContext(context.Background(), identity))
		}
		check := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.False(t, tracker.Current().Requests[0].Viewable)
		})
		CreateInflightMiddleware(tracker, cfg)(CreateMetricsMiddleware(mm, cfg)(check)).ServeHTTP(httptest.NewRecorder(), req)
	}
}

func TestServer_LiveCaptureAbort(t *testing.T) {
	cfg := configWithModels("m")
	tracker := newInflightTracker()
	mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 5)
	var live *liveCapture
	abort := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		live = w.(*responseBodyCopier).live
		panic(http.ErrAbortHandler)
	})
	handler := CreateInflightMiddleware(tracker, cfg)(CreateMetricsMiddleware(mm, cfg)(abort))
	require.PanicsWithValue(t, http.ErrAbortHandler, func() { handler.ServeHTTP(httptest.NewRecorder(), chatRequest("m")) })
	require.NotNil(t, live)
	select {
	case <-live.done:
	default:
		t.Fatal("viewer still waiting")
	}
	require.Empty(t, tracker.Current().Requests)
}

func TestServer_LiveCaptureChunks(t *testing.T) {
	s := newTestServerWithConfig(configWithModels("m"), newStubRouter(nil, ""), newStubRouter(nil, ""))
	req := chatRequest("m")
	id := s.inflight.Add(req, func() {})
	defer s.inflight.Remove(id)
	large := make([]byte, 400*1024)
	live := &liveCapture{request: ReqRespCapture{ReqBody: large}, done: make(chan struct{})}
	(&inflightResponseWriter{tracker: s.inflight, id: id}).attachCapture(live)
	live.publish(large)
	live.end()
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest("GET", "/api/inflight/"+id+"/capture", nil))
	dec := json.NewDecoder(w.Body)
	var sent, received int
	for {
		var update liveUpdate
		require.NoError(t, dec.Decode(&update))
		sent += len(update.Request.ReqBody)
		received += len(update.Delta)
		require.Equal(t, sent < len(large), update.MoreRequest)
		if update.Done {
			break
		}
	}
	require.Equal(t, len(large), sent)
	require.Equal(t, len(large), received)
}

func TestServer_LiveCapturePublication(t *testing.T) {
	l := &liveCapture{}
	body := make([]byte, 1<<20)
	require.Zero(t, testing.AllocsPerRun(1000, func() { l.publish(body) }))
	require.Same(t, &body[0], &l.body[0])
}

// Simulate a browser whose connection cannot drain. Even after a buffer
// reallocation its old prefix stays readable, and the proxy can finish.
type stalledViewer struct {
	*httptest.ResponseRecorder
	started chan struct{}
	release chan struct{}
}

func (w *stalledViewer) Write(data []byte) (int, error) {
	select {
	case <-w.started:
	default:
		close(w.started)
		<-w.release
	}
	return w.ResponseRecorder.Write(data)
}

func TestServer_LiveCaptureSlowViewer(t *testing.T) {
	s := newTestServerWithConfig(configWithModels("m"), newStubRouter(nil, ""), newStubRouter(nil, ""))
	id := s.inflight.Add(chatRequest("m"), func() {})
	defer s.inflight.Remove(id)
	copier := newBodyCopier(httptest.NewRecorder())
	copier.live = &liveCapture{fields: captureAll, done: make(chan struct{})}
	(&inflightResponseWriter{tracker: s.inflight, id: id}).attachCapture(copier.live)
	_, err := copier.Write([]byte("prefix"))
	require.NoError(t, err)
	viewer := &stalledViewer{httptest.NewRecorder(), make(chan struct{}), make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.ServeHTTP(viewer, httptest.NewRequest("GET", "/api/inflight/"+id+"/capture", nil))
	}()
	select {
	case <-viewer.started:
	case <-time.After(3 * time.Second):
		t.Fatal("viewer never received the prefix")
	}
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		block := make([]byte, 1024)
		for range 512 {
			_, _ = copier.Write(block)
		}
		copier.live.end()
	}()
	select {
	case <-sent:
	case <-time.After(2 * time.Second):
		close(viewer.release)
		t.Fatal("viewer blocked inference")
	}
	close(viewer.release)
	<-done
	dec := json.NewDecoder(viewer.Body)
	var total int
	for {
		var part liveUpdate
		require.NoError(t, dec.Decode(&part))
		total += len(part.Delta)
		if part.Done {
			break
		}
	}
	require.Equal(t, copier.body.Len(), total)
}
