package config

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func writeTestGGUF(t *testing.T, path, typ string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	var b bytes.Buffer
	b.WriteString("GGUF")
	write := func(v any) { require.NoError(t, binary.Write(&b, binary.LittleEndian, v)) }
	str := func(v string) { write(uint64(len(v))); b.WriteString(v) }
	write(uint32(3))
	write(uint64(1))
	write(uint64(3))
	str("general.architecture")
	write(uint32(8))
	str("llama")
	str("llama.context_length")
	write(uint32(4))
	write(uint32(32768))
	str("general.type")
	write(uint32(8))
	str(typ)
	require.NoError(t, os.WriteFile(path, b.Bytes(), 0600))
}

func TestConfig_GGUFDiscovery(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, "models--test--Model")
	rev := filepath.Join(base, "snapshots", "bbb")
	main := filepath.Join(rev, "quant's dir", "Model-UD-Q4_K_M-00001-of-00002.gguf")
	second := strings.Replace(main, "00001-of", "00002-of", 1)
	for _, file := range []string{main, filepath.Join(rev, "mmproj-F16.gguf"), filepath.Join(rev, "dspark-Model.gguf"), filepath.Join(rev, "dflash2-Model.gguf"), filepath.Join(rev, "Model-Q8_0.gguf"), filepath.Join(base, "snapshots", "aaa", "Model-Q8_0.gguf")} {
		writeTestGGUF(t, file, "model")
	}
	writeTestGGUF(t, filepath.Join(rev, "adapter-Q6_K.gguf"), "adapter")
	require.NoError(t, os.WriteFile(second, []byte("version https://git-lfs.github.com/spec/v1"), 0600))
	require.NoError(t, os.MkdirAll(filepath.Join(base, "refs"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(base, "refs", "main"), []byte("bbb\n"), 0600))
	preset := filepath.Join(root, "models.ini")
	require.NoError(t, os.WriteFile(preset, []byte("version = 1\n[*]\nfit = on\n[test/Model:Q4_K_M]\nctx-size = 16384 ; pinned\nspec-type = draft-dspark\nkv-unified = true\nalias = compact\n"), 0600))
	source := fmt.Sprintf("ggufDiscovery:\n  cacheDir: %s\n  server: llama-server\n  presets: [%s]\n  args: [--spec-type, none]\nstartPort: 6990\nmodels:\n  explicit:\n    cmd: llama-server --port ${PORT}\n  fixed:\n    cmd: test\n    proxy: http://127.0.0.1:6991\n", strconv.Quote(root), strconv.Quote(preset))
	load := func() Config {
		c, err := LoadConfigFromReader(strings.NewReader(source))
		require.NoError(t, err)
		return c
	}
	c := load()
	require.Len(t, c.Models, 3)
	require.NotContains(t, c.Models, "test/Model:Q4_K_M")
	writeTestGGUF(t, second, "model")
	c = load()
	require.Len(t, c.Models, 4)
	id, ok := c.RealModelName("compact")
	require.True(t, ok)
	require.Equal(t, "test/Model:Q4_K_M", id)
	m := c.Models[id]
	args, err := m.SanitizedCommand()
	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.1:6992", m.Proxy)
	require.Equal(t, id, m.UseModelName)
	require.Equal(t, main, argValue(args, "--model"))
	require.Equal(t, "16384", argValue(args, "--ctx-size"))
	require.Equal(t, filepath.Join(rev, "dspark-Model.gguf"), argValue(args, "--spec-draft-model"))
	require.Equal(t, filepath.Join(rev, "mmproj-F16.gguf"), argValue(args, "--mmproj"))
	require.Contains(t, args, "--kv-unified")
	require.NotContains(t, args, "--version")
	other := c.Models["test/Model:Q8_0"]
	args, err = other.SanitizedCommand()
	require.NoError(t, err)
	require.Equal(t, filepath.Join(rev, "Model-Q8_0.gguf"), argValue(args, "--model"))
	require.NotContains(t, args, "--spec-draft-model")
	require.Equal(t, "http://localhost:6990", c.Models["explicit"].Proxy)
	require.NoError(t, os.Remove(second))
	require.NotContains(t, load().Models, id)
}

func TestConfig_GGUFDiscoveryExplicitPrecedence(t *testing.T) {
	root := t.TempDir()
	f := filepath.Join(root, "models--org--Example", "snapshots", "main", "Example-Q8_0.gguf")
	writeTestGGUF(t, f, "model")
	source := fmt.Sprintf("ggufDiscovery: {cacheDir: %s, server: llama-server}\nmodels:\n  manual:\n    cmd: %s\n", strconv.Quote(root), strconv.Quote(joinCommand([]string{"llama-server", "--model", f, "--port", "${PORT}"})))
	c, err := LoadConfigFromReader(strings.NewReader(source))
	require.NoError(t, err)
	require.Len(t, c.Models, 1)
	require.Contains(t, c.Models, "manual")
	// Schema validation should also work without a manual models section.
	config := fmt.Sprintf("ggufDiscovery: {cacheDir: %s, server: llama-server}", strconv.Quote(root))
	require.NoError(t, resolveConfigSchema(t).Validate(configSchemaInstance(t, []byte(config))))
	c, err = LoadConfigFromReader(strings.NewReader(config))
	require.NoError(t, err)
	require.Contains(t, c.Models, "org/Example:Q8_0")
	c, err = LoadConfigFromReader(strings.NewReader(strings.Replace(config, "server: llama-server", "server: llama-server, exclude: [org/Example:Q8_0]", 1)))
	require.NoError(t, err)
	require.Empty(t, c.Models)
}

func TestConfig_GGUFDiscoveryPresetFlags(t *testing.T) {
	got := presetArgs(map[string]string{"version": "1", "jinja": "true", "no-kv-unified": "true", "no-mmproj": "true", "fit": "off"})
	require.Equal(t, []string{"--fit", "off", "--jinja", "--no-kv-unified", "--no-mmproj"}, got)
	require.False(t, slices.Contains(got, "true"))
}
