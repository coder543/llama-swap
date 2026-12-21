package config

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// A nil discovery block keeps configuration loading independent of the model cache.
type GGUFDiscovery struct {
	CacheDir string   `yaml:"cacheDir"`
	Server   string   `yaml:"server"`
	Args     []string `yaml:"args"`
	Presets  []string `yaml:"presets"`
	Exclude  []string `yaml:"exclude"`
	Memory   int      `yaml:"memory"`
}

func (d *GGUFDiscovery) UnmarshalYAML(node *yaml.Node) error {
	if err := validateResourceIntegers(node, "memory"); err != nil {
		return fmt.Errorf("ggufDiscovery: %w", err)
	}
	type rawDiscovery GGUFDiscovery
	return node.Decode((*rawDiscovery)(d))
}

var splitGGUF = regexp.MustCompile(`(?i)^(.+)-(\d{5})-of-(\d{5})(\.gguf)$`)
var quantGGUF = regexp.MustCompile(`(?i)(?:^|[-._/])((?:I?Q[0-9]|TQ[0-9])(?:_[A-Z0-9]+)*|BF16|F16|F32|MXFP4(?:_MOE)?|NVFP4)$`)

func ggufSidecar(name string) string {
	name = strings.ToLower(filepath.Base(name))
	switch {
	case strings.Contains(name, "mmproj"):
		return "mmproj"
	case strings.Contains(name, "dflash2"):
		return "draft-dflash2"
	case strings.Contains(name, "dflash"):
		return "draft-dflash"
	case strings.Contains(name, "dspark"):
		return "draft-dspark"
	case strings.HasPrefix(name, "mtp-") || name == "mtp.gguf":
		return "draft-mtp"
	case strings.HasPrefix(name, "eagle3-"):
		return "draft-eagle3"
	}
	return ""
}

type cachedGGUF struct {
	id, path string
	sidecars []string
}

func scanGGUFCache(root string) ([]cachedGGUF, error) {
	repos, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var result []cachedGGUF
	for _, repo := range repos {
		if !repo.IsDir() || !strings.HasPrefix(repo.Name(), "models--") {
			continue
		}
		base := filepath.Join(root, repo.Name())
		snaps, err := os.ReadDir(filepath.Join(base, "snapshots"))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		main, _ := os.ReadFile(filepath.Join(base, "refs", "main"))
		sort.SliceStable(snaps, func(i, j int) bool {
			return snaps[i].Name() == strings.TrimSpace(string(main)) && snaps[j].Name() != snaps[i].Name()
		})
		repoID := strings.ReplaceAll(strings.TrimPrefix(repo.Name(), "models--"), "--", "/")

		for _, rev := range snaps {
			if !rev.IsDir() {
				continue
			}
			dir := filepath.Join(base, "snapshots", rev.Name())
			var files []string
			err := filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if !e.IsDir() && strings.EqualFold(filepath.Ext(path), ".gguf") {
					if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() && st.Size() > 24 && ggufMagic(path) && !strings.ContainsAny(path, "\r\n") {
						files = append(files, path)
					}
				}
				return nil
			})
			if err != nil {
				return nil, err
			}
			paths := make(map[string]bool, len(files))
			var sidecars []string
			for _, file := range files {
				paths[file] = true
				if ggufSidecar(file) != "" {
					sidecars = append(sidecars, file)
				}
			}
			for _, file := range files {
				stem, ok := mainGGUFStem(file, paths)
				if !ok || !languageGGUF(file) {
					continue
				}
				tag := stem
				if match := quantGGUF.FindStringSubmatch(stem); match != nil {
					tag = strings.ToUpper(match[1])
				}
				model := cachedGGUF{id: repoID + ":" + tag, path: file}
				for _, side := range sidecars {
					if filepath.Dir(side) == dir || filepath.Dir(side) == filepath.Dir(file) {
						model.sidecars = append(model.sidecars, side)
					}
				}
				result = append(result, model)
			}
		}
	}
	return result, nil
}

// HF snapshots normally point at complete blobs. A dangling link or a
// Git LFS pointer is insufficient, including for a secondary shard.
func ggufMagic(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var prefix [8]byte
	if _, err := io.ReadFull(f, prefix[:]); err != nil {
		return false
	}
	version := binary.LittleEndian.Uint32(prefix[4:])
	return string(prefix[:4]) == "GGUF" && (version == 2 || version == 3)
}

func mainGGUFStem(file string, files map[string]bool) (string, bool) {
	name := filepath.Base(file)
	if ggufSidecar(name) != "" {
		return "", false
	}
	shard := splitGGUF.FindStringSubmatch(name)
	if shard == nil {
		return name[:len(name)-5], true
	}
	n, _ := strconv.Atoi(shard[3])
	if shard[2] != "00001" || n < 1 || n > len(files) {
		return "", false
	}
	for i := 2; i <= n; i++ {
		part := fmt.Sprintf("%s-%05d-of-%s%s", shard[1], i, shard[3], shard[4])
		if !files[filepath.Join(filepath.Dir(file), part)] {
			return "", false
		}
	}
	return shard[1], true
}

func argValue(args []string, keys ...string) string {
	var result string
	for i, arg := range args {
		key, v, inline := strings.Cut(arg, "=")
		if slices.Contains(keys, key) {
			if !inline && i+1 < len(args) {
				v = args[i+1]
			}
			result = v
		}
	}
	return result
}

func (g cachedGGUF) sidecar(kind string) string {
	best, score := "", -1
	_, tag, _ := strings.Cut(g.id, ":")
	for _, path := range g.sidecars {
		if ggufSidecar(path) != kind {
			continue
		}
		rank := 0
		if filepath.Dir(path) == filepath.Dir(g.path) {
			rank += 2
		}
		if strings.HasSuffix(strings.ToUpper(path), tag+".GGUF") {
			rank++
		}
		if rank > score {
			best, score = path, rank
		}
	}
	return best
}

func (g cachedGGUF) attachSidecars(opts map[string]string, defaults []string) {
	if opts["mmproj"] == "" && argValue(defaults, "--mmproj", "-mm") == "" && !slices.Contains(defaults, "--no-mmproj") && !presetTrue(opts["no-mmproj"]) {
		if path := g.sidecar("mmproj"); path != "" {
			opts["mmproj"] = path
		}
	}
	if opts["spec-draft-model"] != "" || opts["model-draft"] != "" || argValue(defaults, "--spec-draft-model", "--model-draft", "-md") != "" {
		return
	}
	spec := opts["spec-type"]
	if spec == "" {
		spec = argValue(defaults, "--spec-type")
	}
	kinds := []string{"draft-dflash2", "draft-dflash", "draft-dspark", "draft-mtp", "draft-eagle3"}
	if spec != "" {
		kinds = strings.Split(spec, ",")
	}
	for _, kind := range kinds {
		if !strings.HasPrefix(kind, "draft-") {
			continue
		}
		if path := g.sidecar(kind); path != "" {
			if spec == "" {
				opts["spec-type"] = kind
			}
			opts["spec-draft-model"] = path
			return
		}
	}
}

// Llama.app writes one option per line. Later files override individual keys.
func readGGUFPresets(files []string) (map[string]map[string]string, error) {
	sections := map[string]map[string]string{}
	for _, path := range files {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		name := "*"
		scan := bufio.NewScanner(f)
		for line := 1; scan.Scan(); line++ {
			s, _, _ := strings.Cut(scan.Text(), ";")
			s, _, _ = strings.Cut(s, "#")
			s = strings.TrimSpace(s)
			if s == "" || strings.HasPrefix(s, ";") || strings.HasPrefix(s, "#") {
				continue
			}
			if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
				name = strings.TrimSpace(s[1 : len(s)-1])
				continue
			}
			k, v, ok := strings.Cut(s, "=")
			if !ok || strings.TrimSpace(k) == "" {
				f.Close()
				return nil, fmt.Errorf("%s:%d: expected option = value", path, line)
			}
			if sections[name] == nil {
				sections[name] = map[string]string{}
			}
			sections[name][strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
		err = scan.Err()
		f.Close()
		if err != nil {
			return nil, err
		}
	}
	return sections, nil
}

func realGGUF(path string) string {
	if path == "" {
		return ""
	}
	p, err := filepath.EvalSymlinks(path)
	if err != nil {
		return ""
	}
	p, err = filepath.Abs(p)
	if err != nil {
		return ""
	}
	return p
}

func (d *GGUFDiscovery) addModels(c *Config, port int) error {
	if d.CacheDir == "" || d.Server == "" || d.Memory < 0 {
		return fmt.Errorf("cacheDir and server are required and memory must be nonnegative")
	}
	files, err := scanGGUFCache(d.CacheDir)
	if err != nil {
		return err
	}
	sections, err := readGGUFPresets(d.Presets)
	if err != nil {
		return err
	}
	names, explicitPaths := map[string]bool{}, map[string]bool{}
	for _, id := range d.Exclude {
		names[id] = true
	}
	for id := range c.Selectors {
		names[id] = true
	}
	for id, peer := range c.Peers {
		for _, model := range peer.Models {
			names[PeerModelFQN(id, model)] = true
		}
	}
	ports := map[int]bool{}
	for id, m := range c.Models {
		names[id] = true
		for _, alias := range m.Aliases {
			names[alias] = true
		}
		for alias := range m.Filters.SetParamsByID {
			names[alias] = true
		}
		if u, err := url.Parse(m.Proxy); err == nil {
			n, _ := strconv.Atoi(u.Port())
			ports[n] = true
		}
		args, _ := m.SanitizedCommand()
		for i, arg := range args {
			key, value, inline := strings.Cut(arg, "=")
			if key == "-m" || key == "--model" {
				if !inline && i+1 < len(args) {
					value = args[i+1]
				}
				if path := realGGUF(value); path != "" {
					explicitPaths[path] = true
				}
			}
		}
	}
	// A preset can give a nonstandard filename a canonical ID (e.g. :unknown).
	presetIDs := map[string]string{}
	for _, id := range slices.Sorted(maps.Keys(sections)) {
		if p := realGGUF(sections[id]["model"]); p != "" {
			presetIDs[p] = id
		}
	}
	for i := range files {
		if id, ok := presetIDs[realGGUF(files[i].path)]; ok {
			files[i].id = id
		}
	}
	slices.SortStableFunc(files, func(a, b cachedGGUF) int { return strings.Compare(a.id, b.id) })
	if c.Models == nil {
		c.Models = make(map[string]ModelConfig)
	}
	canonical := map[string]bool{}
	for _, file := range files {
		canonical[file.id] = true
		if explicitPaths[realGGUF(file.path)] {
			names[file.id] = true
		}
	}
	for _, file := range files {
		if names[file.id] {
			continue
		}
		opts := map[string]string{}
		maps.Copy(opts, sections["*"])
		maps.Copy(opts, sections[file.id])
		file.attachSidecars(opts, d.Args)
		if presetTrue(opts["hidden"]) {
			continue
		}
		if p := realGGUF(opts["model"]); p != "" && p != realGGUF(file.path) {
			continue
		}
		for ports[port] {
			port++
		}
		if port > 65535 {
			return fmt.Errorf("no available upstream port for %s", file.id)
		}
		m := defaultModelConfig()
		m.Proxy = fmt.Sprintf("http://127.0.0.1:%d", port)
		args := append([]string{d.Server}, d.Args...)
		args = append(args, "--model", file.path)
		args = append(args, presetArgs(opts)...)
		args = append(args, "--offline", "--host", "127.0.0.1", "--port", strconv.Itoa(port), "--alias", file.id)
		m.Cmd = joinCommand(args)
		round, err := m.SanitizedCommand()
		if err != nil || !slices.Equal(round, args) {
			return fmt.Errorf("cannot encode command for %s", file.id)
		}
		m.UseModelName = file.id
		m.Memory = d.Memory
		for alias := range strings.SplitSeq(opts["alias"], ",") {
			alias = strings.TrimSpace(alias)
			if alias != "" && !names[alias] && !canonical[alias] {
				m.Aliases = append(m.Aliases, alias)
				names[alias] = true
			}
		}
		names[file.id] = true
		c.Models[file.id] = m
		port++
	}
	return nil
}

func presetArgs(opts map[string]string) []string {
	var args []string
	for _, k := range slices.Sorted(maps.Keys(opts)) {
		v := opts[k]
		switch k {
		case "version", "load-on-startup", "stop-timeout", "dedup-cache-models", "model", "alias", "hidden", "tags", "host", "port":
			continue
		case "embeddings", "embedding", "offline", "no-mmproj", "mlock":
			if presetTrue(v) {
				args = append(args, "--"+k)
			}
		case "ui", "no-ui", "no-warmup", "kv-unified", "mmproj-offload", "op-offload", "jinja", "cont-batching", "warmup", "kv-offload", "host-buf", "swa-full", "mmap", "no-kv-unified", "no-mmproj-offload", "no-op-offload", "no-jinja", "no-cont-batching", "no-kv-offload", "no-host-buf", "no-swa-full", "no-mmap":
			if presetTrue(v) {
				args = append(args, "--"+k)
			} else if pos, ok := strings.CutPrefix(k, "no-"); ok {
				args = append(args, "--"+pos)
			} else {
				args = append(args, "--no-"+k)
			}
		default:
			args = append(args, "--"+k, v)
		}
	}
	return args
}

func presetTrue(v string) bool {
	switch strings.ToLower(v) {
	case "true", "on", "1", "yes":
		return true
	}
	return false
}
