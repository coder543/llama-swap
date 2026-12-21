package router

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/router/scheduler"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
	"github.com/stretchr/testify/require"
)

func TestMetalCapacity_AddBackAndExternalPressure(t *testing.T) {
	p := newFakeProcess("a")
	p.markReady()
	// A has allocated 20 GiB, with a 24 GiB reservation. The initial
	// desktop used 2 GiB on Metal and 4 GiB of wired RAM.
	m := metalCapacity{baseline: metalSample{used: 2048, wired: 4096}, ceiling: 60 * 1024, reserve: 1024,
		processes: map[string]process.Process{"a": p}, minimum: map[string]int{"a": 4096},
		loads: map[string]metalLoad{"a": {gpu: 20 * 1024, host: 20 * 1024, reservation: 24 * 1024}}}
	for _, tc := range []struct {
		name                               string
		available, wired, allocated, total int
	}{
		{"managed load", 28, 24, 22, 47},
		{"mapped weights become reclaimable", 40, 12, 22, 47},
		{"outside app allocates 5 GiB", 23, 24, 22, 42},
		{"external GPU drives Metal constraint", 24, 58, 49, 31},
	} {
		t.Run(tc.name, func(t *testing.T) {
			budget := m.budgetLocked(metalSample{limit: 60 * 1024, used: tc.allocated * 1024, available: tc.available * 1024, wired: tc.wired * 1024})
			require.Equal(t, tc.total*1024, budget.shared)
			require.Equal(t, 24*1024, budget.weights["a"])
		})
	}
}

func TestMetalCapacity_RestartAndExclusiveReclaim(t *testing.T) {
	a, b := newFakeProcess("a"), newFakeProcess("b")
	a.markReady()
	m := metalCapacity{readSample: func() (metalSample, error) {
		return metalSample{limit: 60000, used: 20000, available: 20000, elastic: 42000, wired: 24000}, nil
	},
		ceiling: 60000, baseline: metalSample{wired: 4000}, physicalMinimum: map[string]metalNeed{"b": {host: 45000, gpu: 45000}},
		minimum: map[string]int{"a": 20000, "b": 45000}, loads: map[string]metalLoad{"a": {host: 20000, gpu: 20000, reservation: 20000}},
		processes: map[string]process.Process{"a": a, "b": b}}
	p := memorySwapper{solver: newCapacitySolver(60, nil, nil, capacityEvictionLRU), dynamic: &m}
	st := scheduler.PlanningState{Running: []string{"a"}}
	m.physicalMinimum["b"] = metalNeed{host: 45000, gpu: 65000}
	refused := p.EvictionFor("b", st)
	require.ErrorIs(t, refused.Err, swaputil.ErrInsufficientMemory)
	require.Empty(t, refused.Evict)
	m.physicalMinimum["b"] = metalNeed{host: 45000, gpu: 45000}
	require.Equal(t, []string{"a"}, p.EvictionFor("b", st).Evict)
	st.Protected = map[string]struct{}{"a": {}}
	require.True(t, p.EvictionFor("b", st).Blocked)
	a.setState(process.StateStopped)
	b.setState(process.StateStarting)
	m.loads["b"] = metalLoad{host: 32000, gpu: 32000, reservation: 45000}
	_, free, err := m.launchBudget("b")
	require.NoError(t, err)
	require.Equal(t, 20000, free.shared)
	require.Equal(t, 40000, free.physical.gpu)
	require.NotContains(t, m.loads, "b")
	require.Error(t, p.EvictionFor("b", scheduler.PlanningState{}).Err)
}

func TestMetalCapacity_FixedContextAndPageableWeights(t *testing.T) {
	require.True(t, pageableWeights([]string{"server", "--load-mode", "mmap", "--lazy-mode=auto"}, nil))
	require.False(t, pageableWeights([]string{"server", "-lm", "mmap+mlock"}, nil))
	require.False(t, pageableWeights([]string{"server"}, []string{"LLAMA_ARG_LAZY_MODE=off"}))
	var profile metalProfile
	const row = `{"n_ctx":16384,"devices":[{"kind":"device","model":10485760,"total":100000000},{"kind":"host","model":5242880}]}`
	require.NoError(t, json.Unmarshal([]byte(row), &profile.Min))
	profile.Max = profile.Min
	args := []string{"server", "--ctx-size", "16384"}
	got, err := fitMetalContext(context.Background(), args, nil, profile, metalNeed{host: 15, gpu: 15}, metalNeed{}, false)
	require.NoError(t, err)
	require.Equal(t, args, got)
	_, err = fitMetalContext(context.Background(), args, nil, profile, metalNeed{host: 9, gpu: 9}, metalNeed{}, false)
	require.Error(t, err)
	size, err := profile.Max.requirement(true)
	require.NoError(t, err)
	require.Equal(t, metalNeed{host: 10, gpu: 10}, size)
}

func TestMetalCapacity_AutoFitPageableHostWeights(t *testing.T) {
	var profile metalProfile
	const min = `{"n_ctx":131072,"devices":[{"kind":"device","model":26843545600,"context":2147483648,"total":64424509440},{"kind":"host","model":21474836480,"compute":536870912}]}`
	const max = `{"n_ctx":524288,"devices":[{"kind":"device","model":26843545600,"context":8589934592,"total":64424509440},{"kind":"host","model":21474836480,"compute":1073741824}]}`
	require.NoError(t, json.Unmarshal([]byte(min), &profile.Min))
	require.NoError(t, json.Unmarshal([]byte(max), &profile.Max))
	args := []string{"llama-server", "--load-mode", "mmap", "--lazy-mode", "on"}
	allowance := metalNeed{host: 1024, gpu: 1024}
	budget := metalNeed{host: 48 * 1024, gpu: 35 * 1024}
	got, err := fitMetalContext(context.Background(), args, nil, profile, budget, allowance, true)
	require.NoError(t, err)
	require.Equal(t, append(args, "--ctx-size", "524288"), got)

	_, err = fitMetalContext(context.Background(), args, nil, profile, budget, allowance, false)
	require.ErrorIs(t, err, swaputil.ErrInsufficientMemory)

	// At a fixed context, pageable model bytes do not waive either limit.
	profile.Min = profile.Max
	budget.gpu = 34*1024 - 1
	_, err = fitMetalContext(context.Background(), args, nil, profile, budget, allowance, true)
	require.ErrorIs(t, err, swaputil.ErrInsufficientMemory)
	budget = metalNeed{host: 35*1024 - 1, gpu: 35 * 1024}
	_, err = fitMetalContext(context.Background(), args, nil, profile, budget, allowance, true)
	require.ErrorIs(t, err, swaputil.ErrInsufficientMemory)
}

func TestMetalCapacity_PostEvictionWait(t *testing.T) {
	calls := 0
	m := metalCapacity{didEvict: true, afterEviction: 2048, ceiling: 8000, minimum: map[string]int{"m": 2048}, models: map[string]config.ModelConfig{"m": {Memory: 2}},
		processes: map[string]process.Process{"m": newFakeProcess("m")}, logger: logmon.NewWriter(io.Discard), loads: map[string]metalLoad{},
		readSample: func() (metalSample, error) {
			calls++
			s := metalSample{limit: 8192, available: 1920, elastic: 6000}
			if calls > 1 {
				s.available = 4096
			}
			return s, nil
		}}
	_, err := m.prepare(context.Background(), "m", []string{"mlx-serve"})
	require.NoError(t, err)
	require.Equal(t, 2048, m.loads["m"].reservation)
	require.GreaterOrEqual(t, calls, 3)
}

func TestMetalCapacity_OptionalHintsAndExclusiveLoads(t *testing.T) {
	for _, hint := range []int{0, 128} {
		a, b := newFakeProcess("a"), newFakeProcess("b")
		a.markReady()
		sample := metalSample{limit: 60 * 1024, used: 4096, available: 32 * 1024, elastic: 48 * 1024, wired: 8192}
		m := metalCapacity{ceiling: 24 * 1024, readSample: func() (metalSample, error) { return sample, nil }, minimum: map[string]int{"a": 4096, "b": hint * 1024},
			models: map[string]config.ModelConfig{"b": {Memory: hint}}, processes: map[string]process.Process{"a": a, "b": b}, logger: logmon.NewWriter(io.Discard), loads: map[string]metalLoad{}}
		p := memorySwapper{dynamic: &m, solver: newCapacitySolver(24, nil, nil, capacityEvictionLRU)}
		state := scheduler.PlanningState{Running: []string{"a"}}
		require.Equal(t, []string{"a"}, p.EvictionFor("b", state).Evict)
		state.Protected = map[string]struct{}{"a": {}}
		require.True(t, p.EvictionFor("b", state).Blocked)
		_, err := m.prepare(context.Background(), "b", []string{"mlx-serve"})
		require.ErrorIs(t, err, swaputil.ErrInsufficientMemory)
		a.setState(process.StateStopped)
		b.setState(process.StateStarting)
		_, err = m.prepare(context.Background(), "b", []string{"mlx-serve"})
		require.NoError(t, err)
		b.markReady()
		require.True(t, m.loads["b"].exclusive)
		budget := m.budgetLocked(sample)
		require.Equal(t, budget.shared, budget.weights["b"])
		sample.available = 10 * 1024
		budget = m.budgetLocked(sample)
		require.Equal(t, budget.shared, budget.weights["b"])
		require.Equal(t, []string{"b"}, p.EvictionFor("a", scheduler.PlanningState{Running: []string{"b"}}).Evict)
	}
}

func TestMetalCapacity_DisplayedReservationFitsPool(t *testing.T) {
	p := newFakeProcess("model")
	m := &metalCapacity{ceiling: 30 * 1024, minimum: map[string]int{"model": 80 * 1024}, processes: map[string]process.Process{"model": p},
		readSample: func() (metalSample, error) {
			return metalSample{limit: 60 * 1024, available: 50 * 1024, elastic: 55 * 1024}, nil
		}}
	matrix := &Matrix{baseRouter: &baseRouter{metal: m}}
	total, reserved, _ := matrix.MetalCapacity()
	require.Equal(t, float64(30), total)
	require.Equal(t, total, reserved["model"])
}

func TestMetalCapacity_SidecarLimits(t *testing.T) {
	file := filepath.Join(t.TempDir(), "sidecar.gguf")
	require.NoError(t, os.WriteFile(file, []byte{0}, 0600))
	args := []string{"llama-server", "--mmproj", file, "--model-draft=" + file}
	require.Equal(t, metalNeed{host: 258, gpu: 2}, runtimeAllowance(args, nil))
	require.Equal(t, metalNeed{host: 258, gpu: 0}, runtimeAllowance(append(args, "--no-mmproj-offload", "-ngld", "0"), nil))
}

func TestMetalCapacity_ExclusiveWaitForDeviceRelease(t *testing.T) {
	calls := 0
	m := metalCapacity{ceiling: 24576, readSample: func() (metalSample, error) {
		calls++
		s := metalSample{limit: 61440, available: 30720, elastic: 57344, used: 30720}
		if calls > 1 {
			s.used = 4096
		}
		return s, nil
	}}
	need := metalNeed{host: 45000, gpu: 44000}
	_, room, err := m.waitForRoom(context.Background(), "target", time.Now().Add(time.Second), func(r launchRoom) bool {
		return need.check("target", r.physical) == nil
	})
	require.NoError(t, err)
	require.Equal(t, 24576, room.shared)
	require.NoError(t, need.check("target", room.physical))
	require.Equal(t, 2, calls)
}

func TestMetalCapacity_MLXServeCommand(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"/opt/bin/mlx-serve", "--serve"}, true},
		{[]string{"wrapper", "-port", "8080", "--", "/opt/bin/mlx-serve", "--serve"}, true},
		{[]string{"wrapper", "--", "python3", "mlx-serve"}, false},
		{[]string{"llama-server", "--model", "mlx-serve"}, false},
		{[]string{"wrapper", "--"}, false},
		{nil, false},
	} {
		require.Equal(t, tc.want, isMLXServe(tc.args), "%v", tc.args)
	}
}

func TestMetalCapacity_SplashFootprint(t *testing.T) {
	const g = mibPerGiB
	q, other := newFakeProcess("splash"), newFakeProcess("other")
	q.markReady()
	s := metalSample{limit: 60 * g, used: 38 * g, available: 14 * g, elastic: 46 * g, wired: 15 * g}
	m := metalCapacity{baseline: metalSample{used: 7 * g, wired: 14 * g}, ceiling: 60 * g, reserve: g,
		loads:     map[string]metalLoad{"splash": {gpu: 31 * g, host: 31 * g, measured: true, exclusive: true, reservation: 32 * g}},
		processes: map[string]process.Process{"splash": q, "other": other}, minimum: map[string]int{"splash": 32 * g},
		readSample: func() (metalSample, error) { return s, nil }}
	matrix := &Matrix{baseRouter: &baseRouter{metal: &m}}
	total, reserved, resident := matrix.MetalCapacity()
	require.Equal(t, 44.0, total) // 14 free + 31 uncompressed footprint - 1 reserve.
	require.Equal(t, 32.0, reserved["splash"])
	require.Equal(t, 31.0, resident["splash"])
	s.available += 8 * g
	s.used -= 8 * g
	m.loads["splash"] = metalLoad{gpu: 23 * g, host: 23 * g, measured: true, reservation: 32 * g}
	total, _, resident = matrix.MetalCapacity()
	require.Equal(t, 44.0, total)
	require.Equal(t, 23.0, resident["splash"])
	other.markReady()
	m.loads["other"] = metalLoad{gpu: 5 * g, host: 5 * g, reservation: 6 * g}
	s.used += 5 * g
	s.available -= 5 * g
	s.wired = m.baseline.wired + 28*g
	total, _, resident = matrix.MetalCapacity()
	require.Equal(t, 44.0, total)
	require.Equal(t, 5.0, resident["other"])
	s.available -= 4 * g // external allocation
	total, _, _ = matrix.MetalCapacity()
	require.Equal(t, 40.0, total)
	// Only 5 GiB of the measured model's 20 GiB Metal allocations are charged.
	m.loads["splash"] = metalLoad{gpu: 20 * g, host: 5 * g, measured: true, reservation: 32 * g}
	m.loads["other"] = metalLoad{gpu: 20 * g, host: 20 * g, reservation: 22 * g}
	s.used = m.baseline.used + 40*g
	s.wired = m.baseline.wired + 25*g
	_, _, resident = matrix.MetalCapacity()
	require.Equal(t, 20.0, resident["other"])

}

func TestMetalCapacity_SplashTelemetry(t *testing.T) {
	for _, cmd := range [][]string{{"splash", "serve"}, {"webui-proxy", "-port", "15803", "--", "/path/python3", "-u", "/path/install/launcher.py", "serve", "--model", "a"}} {
		require.True(t, isSplashServe(cmd))
	}
	require.False(t, isSplashServe([]string{"llama-server", "-m", "splash"}))
	for _, tc := range []struct {
		body string
		ok   bool
	}{
		{`{"memory_actual":{"current_bytes":32212254720},"memory_governor":{"host_telemetry":{"phys_footprint_bytes":33285996544,"compressed_bytes":1073741824}}}`, true},
		{`{"memory_actual":{"current_bytes":32212254720}}`, false},
		{`{"memory_actual":{"current_bytes":32212254720},"memory_governor":{"host_telemetry":{"phys_footprint_bytes":33285996544}}}`, false},
		{`{"memory_governor":{"host_telemetry":{"phys_footprint_bytes":33285996544}}}`, false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/status" {
				http.NotFound(w, r)
				return
			}
			io.WriteString(w, tc.body)
		}))
		usage, ok := splashMemory(context.Background(), srv.URL)
		srv.Close()
		require.Equal(t, tc.ok, ok)
		if ok {
			require.Equal(t, liveMetalUsage{gpu: 30720, footprint: 31744, compressed: 1024}, usage)
		}
	}
}

func TestMetalCapacity_UnloadDuringStartReleasesNextModel(t *testing.T) {
	a, b := newFakeProcess("a"), newFakeProcess("b")
	b.autoReady = true
	processes := map[string]process.Process{"a": a, "b": b}
	log := logmon.NewWriter(io.Discard)
	m := &metalCapacity{
		readSample: func() (metalSample, error) { return metalSample{limit: 60000, available: 50000}, nil },
		ceiling:    50000, minimum: map[string]int{"a": 10000, "b": 10000},
		models:    map[string]config.ModelConfig{"a": {Cmd: "fake"}, "b": {Cmd: "fake"}},
		processes: processes, loads: make(map[string]metalLoad),
	}
	planner := &memorySwapper{solver: newCapacitySolver(50, nil, nil, capacityEvictionLRU), dynamic: m, logger: log}
	r, err := newBaseRouter("test", config.Config{HealthCheckTimeout: 5}, processes, log, planner)
	require.NoError(t, err)
	r.metal = m
	r.testProcessed = make(chan struct{}, 16)
	go r.run()
	t.Cleanup(func() { _ = r.Shutdown(time.Second) })
	start := func(model string) <-chan int {
		done := make(chan int, 1)
		go func() { w := httptest.NewRecorder(); r.ServeHTTP(w, newRequest(model)); done <- w.Code }()
		return done
	}
	first := start("a")
	waitSignal(t, a.runStarted, "first model starting")
	second := start("b")
	waitProcessed(t, r.testProcessed, 2)
	require.Zero(t, b.runCalls.Load())
	r.Unload(time.Second, "a")
	waitSignal(t, b.runStarted, "second model starts after cancelled Metal load")
	require.NotEqual(t, http.StatusOK, <-first)
	require.Equal(t, http.StatusOK, <-second)
}
