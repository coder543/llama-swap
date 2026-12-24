package server

import (
	"io"
	"net/http"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/chain"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// CreateMetricsMiddleware returns middleware that records token metrics for
// model-dispatched POST requests. It resolves the model, tees the response into
// a buffer, and parses token usage once the upstream handler returns.
//
// /v1/realtime websocket upgrades are recorded too, once per session when the
// socket closes; see realtime.go.
func CreateMetricsMiddleware(mm *metricsMonitor, cfg config.Config) chain.Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			websocket := r.Method == http.MethodGet && swaputil.IsWebSocketUpgrade(r)
			if mm == nil || (r.Method != http.MethodPost && !websocket) {
				next.ServeHTTP(w, r)
				return
			}

			// Determine the model-routed endpoint path. Regular routes are
			// already meterable; /upstream/<model>/<path> is metered only when
			// the remaining path matches a model-dispatched endpoint.
			checkPath := r.URL.Path
			if strings.HasPrefix(r.URL.Path, "/upstream/") {
				var found bool
				_, _, checkPath, found = swaputil.FindModelInPath(cfg, strings.TrimPrefix(r.URL.Path, "/upstream"))
				if !found {
					next.ServeHTTP(w, r)
					return
				}
			}

			task, metered := meteredTask(checkPath)
			if !metered || websocket != (task == hint.TaskRealtime) {
				next.ServeHTTP(w, r)
				return
			}

			// Resolve the model now so downstream dispatch hits the context
			// fast path; FetchContext restores the request body for regular
			// routes and extracts the model from the URL for /upstream routes.
			data, err := swaputil.FetchContext(r, cfg)
			if err != nil {
				swaputil.SendError(w, r, swaputil.ErrNoModelInContext)
				return
			}

			// Buffer the request body/headers for capture before dispatch
			// consumes them.
			cf := captureFieldsFor(checkPath)
			var reqBody []byte
			var reqHeaders map[string]string
			captureEnabled := mm.enableCaptures && !canSkipCaptures(r)
			if captureEnabled {
				if cf&captureReqBody != 0 && r.Body != nil {
					if strings.HasPrefix(r.URL.Path, "/upstream/") {
						reqBody, err = bufferPassthroughBody(r, cfg.MaxRequestBodyBytes())
						if err != nil {
							swaputil.SendResponse(w, r, http.StatusBadRequest, "could not read request body")
							return
						}
					} else if buffered, err := io.ReadAll(r.Body); err == nil {
						reqBody = buffered
						r.Body.Close()
						r.Body = newMemBody(reqBody)
					}
				}
				if cf&captureReqHeaders != 0 {
					reqHeaders = headerMap(r.Header)
					redactHeaders(reqHeaders)
				}
			}

			// Restrict Accept-Encoding to encodings we can decompress so the
			// buffered response body stays parseable.
			if ae := r.Header.Get("Accept-Encoding"); ae != "" {
				r.Header.Set("Accept-Encoding", filterAcceptEncoding(ae))
			}

			// The router or peer proxy fills the hint in while dispatching:
			// where the request went and what kind of server answered it.
			recorder := newBodyCopier(w)
			if h := hint.From(r.Context()); h != nil {
				// Count a selector's earlier turn wait in wall time as well.
				recorder.start = recorder.start.Add(-h.Queued)
			} else {
				ctx, _ := hint.New(r.Context())
				r = r.WithContext(ctx)
			}
			if websocket {
				recorder.realtime = newRealtimeSession()
			} else {
				recorder.tokenizerTarget, _ = resolveReasoningTokenizerTarget(cfg, data.ModelID)
				if _, local := cfg.Models[data.ModelID]; local && recorder.tokenizerTarget.URL != "" {
					ctx, lease := swaputil.WithModelResponseLease(r.Context())
					r = r.WithContext(ctx)
					recorder.lease = lease
					// Return any slots on panic or early exit unless they
					// have been transferred to the tokenizer worker.
					defer func() { recorder.lease.Release() }()
				}
			}
			if tracked, ok := w.(*inflightResponseWriter); ok && captureEnabled && !websocket {
				recorder.live = &liveCapture{
					activity: ActivityLogEntry{
						Model: data.ModelID, Task: string(task), Src: activitySource(r),
						Timestamp: recorder.start, ReqPath: checkPath,
						Tokens: TokenMetrics{
							InputTokens: -1, CachedTokens: -1, GeneratedTokens: -1, ReasoningTokens: -1, OutputTokens: -1,
							PromptMs: -1, DecodeMs: -1, QueueMs: -1, CacheRestoreMs: -1, PromptPerSecond: -1, TokensPerSecond: -1,
						},
					},
					fields: cf, done: make(chan struct{}),
					request: ReqRespCapture{ReqPath: checkPath, ReqHeaders: reqHeaders, ReqBody: reqBody},
				}
				defer recorder.live.end() // also wake viewers on an upstream abort
				tracked.attachCapture(recorder.live)
			}
			// For a websocket this returns when the session ends.
			next.ServeHTTP(recorder, r)
			// A request abandoned before any response was written must not be
			// filed as a successful (empty-body) metric. See #1029.
			swaputil.MarkClientClosed(recorder, r)
			if websocket && recorder.Status() == http.StatusSwitchingProtocols {
				mm.recordRealtime(data.ModelID, task, r, recorder)
				return
			}
			// A refused upgrade (model failed to start, upstream error) is an
			// ordinary failed request.
			mm.record(data.ModelID, task, r, recorder, cf, reqBody, reqHeaders)
		})
	}
}
