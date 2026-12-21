package server

import (
	"bytes"
	"io"
	"net/http"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// checkUpstreamUpload refuses a disallowed model before filters or captures
// can wait for an upload. Profiles have already rewritten the path. Dispatch
// checks again because the lock can change while the request is queued.
func (s *Server) checkUpstreamUpload(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			_, modelID, path, found := swaputil.FindModelInPath(s.cfg, strings.TrimPrefix(r.URL.Path, "/upstream"))
			if found && (path != "/" || strings.HasSuffix(r.URL.Path, "/")) {
				if local, peer := s.allowedRoute(w, r, modelID); !local && peer == nil {
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// serveLocalPassthrough dispatches a passthrough request (/upstream, /comfyui,
// /audiocpp) to the local router after reading its body.
func (s *Server) serveLocalPassthrough(w http.ResponseWriter, r *http.Request) {
	if err := readPassthroughBody(r, s.cfg.MaxRequestBodyBytes()); err != nil {
		if r.Context().Err() != nil {
			return
		}
		swaputil.SendResponse(w, r, http.StatusBadRequest, "error reading request body: "+err.Error())
		return
	}
	if r.Context().Err() != nil {
		return
	}
	s.serveLocal(w, r)
}

// readPassthroughBody reads a request body of up to maxBytes into memory.
//
// net/http only watches an HTTP/1.x connection for a client that hangs up
// once the handler has read the request body to EOF. The model routes read the
// body to find the model, but a passthrough request names its model in the URL,
// so its body stayed unread while it waited for a model swap: the request
// context was never cancelled and the request was forwarded after its client
// had gone (#1415). HTTP/2 cancels the context of a stream its client resets
// or abandons without that, so its body is left to stream, as is one the
// metrics middleware already read for a capture.
//
// A larger body is not held in memory. What was read is put back in front of
// the rest and streamed to the upstream as before, so for such a body a client
// that hangs up is only noticed once forwarding starts.
func readPassthroughBody(r *http.Request, maxBytes int64) error {
	if r.ProtoMajor >= 2 || r.Body == nil || r.Body == http.NoBody || r.ContentLength > maxBytes {
		return nil
	}
	_, err := bufferPassthroughBody(r, maxBytes)
	return err
}

// bufferPassthroughBody leaves the complete body available for forwarding.
// An oversized upload skips capture and streams its remaining bytes.
func bufferPassthroughBody(r *http.Request, maxBytes int64) ([]byte, error) {
	if r.ContentLength > maxBytes {
		return nil, nil
	}
	if body, ok := r.Body.(*memBody); ok {
		return body.data, nil
	}
	if _, ok := r.Body.(*streamBody); ok {
		return nil, nil
	}
	buf, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(buf)) <= maxBytes {
		r.Body = newMemBody(buf)
		return buf, nil
	}
	r.Body = &streamBody{io.MultiReader(bytes.NewReader(buf), r.Body), r.Body}
	return nil, nil
}

type streamBody struct {
	io.Reader
	io.Closer
}

// memBody is a request body that was read to EOF and is held in memory.
type memBody struct {
	*bytes.Reader
	data []byte
}

func newMemBody(b []byte) *memBody { return &memBody{bytes.NewReader(b), b} }

func (memBody) Close() error { return nil }
