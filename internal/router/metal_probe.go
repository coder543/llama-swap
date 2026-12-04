package router

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// Use the release binary's metadata-only router worker. It accepts the complete
// server command, including model-specific KV types, slots and graph settings.
type metalProjection struct {
	Context int `json:"n_ctx"`
	Devices []struct {
		Kind                           string
		Model, Context, Compute, Total int64
	}
}

// host includes Metal buffers because both use the same physical RAM.
type metalNeed struct{ host, gpu int }

func (p metalProjection) requirement(pageable bool) (metalNeed, error) {
	var device, host int64
	found := false
	for _, d := range p.Devices {
		switch d.Kind {
		case "device":
			if d.Total > 0 {
				found = true
				device += d.Model + d.Context + d.Compute
			}
		case "host":
			if !pageable {
				host += d.Model
			}
			host += d.Context + d.Compute
		}
	}
	if !found || p.Context <= 0 || device+host <= 0 {
		return metalNeed{}, fmt.Errorf("incomplete llama-server memory projection")
	}
	const mask = (1 << 20) - 1
	return metalNeed{host: int((device + host + mask) >> 20), gpu: int((device + mask) >> 20)}, nil
}

func (p metalProjection) requiredMiB() (int, error) {
	need, err := p.requirement(false)
	return need.host, err
}

type metalProfile struct {
	Min, Max metalProjection
}

func probeMetalModel(ctx context.Context, args, env []string) (metalProfile, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, args[0], append(append([]string{}, args[1:]...), "--offline")...)
	cmd.Env = append(append(os.Environ(), env...), "LLAMA_SERVER_ROUTER_PORT=1", "LLAMA_SERVER_CHILD_ROLE=measure")
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return metalProfile{}, fmt.Errorf("llama-server measurement: %w: %.1200s", err, ee.Stderr)
		}
		return metalProfile{}, err
	}
	for line := range bytes.Lines(out) {
		payload, ok := bytes.CutPrefix(line, []byte("cmd_child_to_router:state:"))
		if !ok {
			continue
		}
		var msg struct {
			Payload struct {
				metalProfile
				Result, Error string
			}
		}
		if err := json.Unmarshal(payload, &msg); err != nil {
			return metalProfile{}, err
		}
		if msg.Payload.Result != "measured" {
			return metalProfile{}, fmt.Errorf("llama-server measurement: %s", msg.Payload.Error)
		}
		return msg.Payload.metalProfile, nil
	}
	return metalProfile{}, fmt.Errorf("llama-server did not return a router memory measurement")
}

// Confirm each candidate with the actual graph planner. Compute buffers do
// not necessarily grow linearly with context.
func fitMetalContext(ctx context.Context, args, env []string, profile metalProfile, budget, extra metalNeed, pageable bool) ([]string, error) {
	lo, err := profile.Min.requirement(pageable)
	if err != nil {
		return nil, err
	}
	hi, err := profile.Max.requirement(pageable)
	if err != nil {
		return nil, err
	}
	budget.host -= extra.host
	budget.gpu -= extra.gpu
	fits := func(need metalNeed) bool {
		return need.host <= budget.host && need.gpu <= budget.gpu
	}
	if fits(hi) {
		if profile.Min.Context == profile.Max.Context && hasContextOption(args) {
			return args, nil
		}
		return append(append([]string{}, args...), "--ctx-size", strconv.Itoa(profile.Max.Context)), nil
	}
	measure := func(nCtx int) (metalNeed, error) {
		candidate := append(append([]string{}, args...), "--ctx-size", strconv.Itoa(nCtx))
		got, err := probeMetalModel(ctx, candidate, env)
		if err != nil {
			return metalNeed{}, err
		}
		return got.Max.requirement(pageable)
	}
	// The reported minimum uses the original placement. Let llama-server
	// fit device placement at that context before rejecting a lone load.
	if pageable && !fits(lo) && profile.Min.Context < profile.Max.Context {
		lo, err = measure(profile.Min.Context)
		if err != nil {
			return nil, err
		}
	}
	if !fits(lo) || profile.Min.Context >= profile.Max.Context {
		return nil, fmt.Errorf("%w: model requires at least %d MiB unified and %d MiB Metal, with %d and %d MiB available after runtime allowance",
			swaputil.ErrInsufficientMemory, lo.host, lo.gpu, budget.host, budget.gpu)
	}
	best := profile.Min.Context
	upper := profile.Max.Context
	budget.host -= min(128, budget.host-lo.host)
	budget.gpu -= min(128, budget.gpu-lo.gpu)
	for upper-best > 1024 {
		candidate := ((best + upper) / 2) / 256 * 256
		need, err := measure(candidate)
		if err != nil {
			return nil, err
		}
		if fits(need) {
			best = candidate
		} else {
			upper = candidate
		}
	}
	return append(append([]string{}, args...), "--ctx-size", strconv.Itoa(best)), nil
}

// An exclusive lazy mmap load can reclaim clean CPU weight pages.
func pageableWeights(args, env []string) bool {
	load, lazy := "auto", "auto"
	for _, v := range env {
		if val, ok := strings.CutPrefix(v, "LLAMA_ARG_LOAD_MODE="); ok {
			load = val
		}
		if val, ok := strings.CutPrefix(v, "LLAMA_ARG_LAZY_MODE="); ok {
			lazy = val
		}
	}
	for i := 1; i < len(args); i++ {
		key, val, inline := strings.Cut(args[i], "=")
		switch key {
		case "--mlock", "--no-mmap":
			return false
		case "--load-mode", "-lm", "--lazy-mode", "-lzm":
			if !inline && i+1 < len(args) {
				i++
				val = args[i]
			}
			if key == "--load-mode" || key == "-lm" {
				load = val
			} else {
				lazy = val
			}
		}
	}
	return (load == "auto" || load == "mmap") && (lazy == "auto" || lazy == "on")
}

// Sidecars can be absent from the native graph report. On unified memory an
// offloaded sidecar counts toward both limits, a CPU-only sidecar toward host.
func runtimeAllowance(args, env []string) metalNeed {
	var projector, draft string
	var loraMiB int
	projectorGPU, draftGPU, modelGPU := true, true, true
	for _, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		switch key {
		case "LLAMA_ARG_MMPROJ":
			projector = value
		case "LLAMA_ARG_SPEC_DRAFT_MODEL":
			draft = value
		case "LLAMA_ARG_MMPROJ_OFFLOAD":
			projectorGPU = value != "0" && value != "false"
		case "LLAMA_ARG_N_GPU_LAYERS_DRAFT":
			draftGPU = value != "0"
		case "LLAMA_ARG_N_GPU_LAYERS":
			modelGPU = value != "0"
		}
	}
	for i := 1; i < len(args); i++ {
		opt, value, inline := strings.Cut(args[i], "=")
		switch opt {
		case "--mmproj-offload", "--no-mmproj-offload":
			projectorGPU = opt == "--mmproj-offload"
			continue
		case "--mmproj", "-mm", "--spec-draft-model", "--model-draft", "-md", "--lora", "--lora-scaled", "--spec-draft-ngl", "-ngld", "--n-gpu-layers-draft", "--gpu-layers-draft", "--gpu-layers", "--n-gpu-layers", "-ngl":
		default:
			continue
		}
		if !inline && i+1 < len(args) {
			i++
			value = args[i]
		}
		switch opt {
		case "--mmproj", "-mm":
			projector = value
		case "--spec-draft-model", "--model-draft", "-md":
			draft = value
		case "--lora", "--lora-scaled":
			for file := range strings.SplitSeq(value, ",") {
				if opt == "--lora-scaled" {
					if pos := strings.LastIndexByte(file, ':'); pos >= 0 {
						file = file[:pos]
					}
				}
				loraMiB += fileMiB(file)
			}
		case "--gpu-layers", "--n-gpu-layers", "-ngl":
			modelGPU = value != "0"
		default:
			draftGPU = value != "0"
		}
	}
	projMiB, draftMiB := fileMiB(projector), fileMiB(draft)
	allowance := metalNeed{host: 256 + projMiB + draftMiB + loraMiB}
	if projectorGPU {
		allowance.gpu += projMiB
	}
	if draftGPU {
		allowance.gpu += draftMiB
	}
	if modelGPU {
		allowance.gpu += loraMiB
	}
	return allowance
}

func fileMiB(name string) int {
	if name != "" {
		if st, err := os.Stat(name); err == nil && st.Mode().IsRegular() {
			return int((st.Size() + (1 << 20) - 1) >> 20)
		}
	}
	return 0
}

func hasContextOption(args []string) bool {
	for _, arg := range args {
		key, _, _ := strings.Cut(arg, "=")
		if key == "-c" || key == "--ctx-size" {
			return true
		}
	}
	return false
}
