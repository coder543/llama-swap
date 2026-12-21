package server

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/event"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/router"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

type llamaChat struct {
	local       router.LocalRouter
	child       *process.ProcessCommand
	logger      *logmon.Monitor
	host        string
	startCtx    context.Context
	cancelStart context.CancelFunc
	cancel      context.CancelFunc
	unsubscribe context.CancelFunc
	mu          sync.Mutex
}

func newLlamaChat(cfg config.LlamaChatConfig, local router.LocalRouter, logger *logmon.Monitor) (*llamaChat, error) {
	target, err := url.Parse(cfg.Proxy)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	child, err := process.New(ctx, config.LlamaChatProcessID, config.ModelConfig{
		Cmd: cfg.Cmd, Proxy: cfg.Proxy, CheckEndpoint: "/build.json",
		Timeouts: config.TimeoutsConfig{Connect: 2, ResponseHeader: 3},
	}, logmon.NewWriter(logger), logger)
	if err != nil {
		cancel()
		return nil, err
	}
	child.PrepareCommand = func(_ context.Context, args []string) ([]string, error) {
		port, err := net.Listen("tcp", target.Host)
		if err != nil {
			return nil, fmt.Errorf("binding Llama Chat: %w", err)
		}
		return args, port.Close()
	}
	startCtx, cancelStart := context.WithCancel(ctx)
	chat := &llamaChat{local: local, child: child, logger: logger, cancel: cancel, host: target.Host,
		startCtx: startCtx, cancelStart: cancelStart}
	changed := make(chan struct{}, 1)
	chat.unsubscribe = event.On(func(state swaputil.ProcessStateChangeEvent) {
		if state.ProcessName != config.LlamaChatProcessID && local.Handles(state.ProcessName) {
			select {
			case changed <- struct{}{}:
			default:
			}
		}
	})
	go func() {
		for {
			select {
			case <-startCtx.Done():
				return
			case <-changed:
				chat.ready()
			}
		}
	}()
	return chat, nil
}

func (c *llamaChat) ready() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.startCtx.Err() != nil {
		return false
	}
	if len(c.local.RunningModels()) == 0 {
		if err := c.child.Stop(3 * time.Second); err != nil {
			c.logger.Warnf("stopping Llama Chat: %v", err)
		}
		return false
	}
	ctx, cancel := context.WithTimeout(c.startCtx, 10*time.Second)
	defer cancel()
	if err := c.child.EnsureReady(ctx, 10*time.Second); err != nil {
		if ctx.Err() != nil {
			_ = c.child.Stop(3 * time.Second)
		}
		c.logger.Warnf("starting Llama Chat: %v", err)
		return false
	}
	return true
}

func (c *llamaChat) close() error {
	c.unsubscribe()
	c.cancelStart()
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.cancel()
	return c.child.Stop(3 * time.Second)
}

func (c *llamaChat) serve(w http.ResponseWriter, r *http.Request, fallback http.Handler) {
	if !c.ready() {
		fallback.ServeHTTP(w, r)
		return
	}
	req := r.Clone(r.Context())
	req.Host = c.host
	req.Header.Del("Authorization")
	req.Header.Del("Cookie")
	req.Header.Del("X-Api-Key")
	req.Header.Del("Origin")
	if req.Method == http.MethodHead {
		req.Header.Set("Accept-Encoding", "gzip")
	}
	c.child.ServeHTTP(w, req)
}

func isLlamaChatAsset(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	switch r.URL.Path {
	case "/", "/index.html", "/manifest.webmanifest", "/build.json", "/config.json", "/sw.js", "/service-worker.js",
		"/favicon.ico", "/favicon.svg", "/favicon-dark.ico", "/favicon-dark.svg", "/maskable-icon-512x512.png",
		"/pwa-64x64.png", "/pwa-192x192.png", "/pwa-512x512.png", "/apple-touch-icon-180x180.png":
		return true
	}
	return strings.HasPrefix(r.URL.Path, "/_app/") ||
		strings.HasPrefix(r.URL.Path, "/recommended-mcp/") ||
		(strings.HasPrefix(r.URL.Path, "/apple-splash-") && strings.HasSuffix(r.URL.Path, ".png"))
}
