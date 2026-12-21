package server

import (
	"io"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/stretchr/testify/require"
)

func TestServer_LlamaChatReloadKeepsProxyLogs(t *testing.T) {
	proxy := logmon.NewWriter(io.Discard)
	defer proxy.Close()
	chat, err := newLlamaChat(config.LlamaChatConfig{
		Cmd: "llama-server", Proxy: "http://127.0.0.1:9901",
	}, newStubRouter(nil, ""), proxy)
	require.NoError(t, err)
	require.NoError(t, chat.close())
	require.Eventually(t, func() bool {
		return chat.child.State() == process.StateShutdown
	}, time.Second, time.Millisecond)
	// Synchronize with the child monitor's idempotent Close on shutdown.
	require.NoError(t, chat.child.Logger().Close())
	live := make(chan string, 1)
	unsubscribe := proxy.OnLogData(func(msg []byte) { live <- string(msg) })
	defer unsubscribe()
	_, err = proxy.Write([]byte("reloaded"))
	require.NoError(t, err)
	require.Contains(t, string(proxy.GetHistory()), "reloaded")
	select {
	case msg := <-live:
		require.Equal(t, "reloaded", msg)
	case <-time.After(time.Second):
		t.Fatal("no live proxy log after closing Llama Chat")
	}
}
