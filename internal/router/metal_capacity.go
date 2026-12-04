package router

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/event"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
	"golang.org/x/sync/singleflight"
)

const mibPerGiB = 1024

// All internal sizes are MiB. The two headroom estimates overlap on unified memory.
type metalSample struct{ limit, used, available, elastic, wired int }
type metalLoad struct {
	host, gpu, reservation int
	exclusive              bool
	before                 metalSample
}
type metalCapacity struct {
	readSample        func() (metalSample, error)
	mu                sync.Mutex
	sample            metalSample
	ceiling, reserve  int
	maximum           map[string]int
	probes            singleflight.Group
	minimum           map[string]int
	physicalMinimum   map[string]metalNeed
	loads             map[string]metalLoad
	loading           string
	displayDuringLoad int
	afterEviction     int
	didEvict          bool
	baseline          metalSample
	models            map[string]config.ModelConfig
	processes         map[string]process.Process
	logger            *logmon.Monitor
}

func newMetalCapacity(cfg *config.MatrixConfig, models map[string]config.ModelConfig, processes map[string]process.Process, logger *logmon.Monitor) (*metalCapacity, error) {
	s, err := sampleMetal()
	if err != nil {
		return nil, err
	}
	m := &metalCapacity{
		readSample: sampleMetal, sample: s,
		ceiling: cfg.Capacity * mibPerGiB, reserve: 1024,
		maximum: make(map[string]int), minimum: make(map[string]int),
		physicalMinimum: make(map[string]metalNeed), loads: make(map[string]metalLoad),
		models: models, processes: processes, logger: logger,
	}
	if cfg.SystemReserveMiB != nil {
		m.reserve = *cfg.SystemReserveMiB
	}
	for id, model := range models {
		m.minimum[id] = model.Memory * mibPerGiB
	}
	return m, nil
}

// Driver allocations can remain live while a GGUF's clean pages become
// reclaimable. Credit only the wired part of those allocations to the host.
type metalBudget struct {
	shared     int       // Ordinary co-residency budget in MiB.
	physical   metalNeed // Headroom after managed models have exited.
	weights    map[string]int
	wiredShare float64
}

func (m *metalCapacity) budgetLocked(s metalSample) metalBudget {
	weights := maps.Clone(m.minimum)
	var managedGPU, hostOnly int
	var exclusive string
	for id, l := range m.loads {
		st := m.processes[id].State()
		if st == process.StateStopped || st == process.StateShutdown {
			continue
		}
		managedGPU += l.gpu
		hostOnly += max(0, l.host-l.gpu)
		weights[id] = l.reservation
		if l.exclusive {
			exclusive = id
		}
	}
	otherGPU := max(0, s.used-m.baseline.used-managedGPU)
	managedWired := min(managedGPU, max(0, s.wired-m.baseline.wired-otherGPU))
	hostCredit := hostOnly + managedWired - m.reserve
	gpu := max(0, s.limit-max(0, s.used-managedGPU))
	shared := max(0, min(m.ceiling, s.available+hostCredit, gpu))
	if exclusive != "" {
		weights[exclusive] = shared
	}
	return metalBudget{
		shared: shared, physical: metalNeed{host: max(0, s.elastic+hostCredit), gpu: gpu},
		weights: weights, wiredShare: float64(managedWired) / float64(max(managedGPU, 1)),
	}
}

type launchRoom struct {
	shared   int
	physical metalNeed
	alone    bool
}

func (n metalNeed) check(id string, room metalNeed) error {
	if n == (metalNeed{}) && (room.host <= 0 || room.gpu <= 0) {
		return fmt.Errorf("%w: no launch headroom for unprofiled model %s", swaputil.ErrInsufficientMemory, id)
	}
	if n.host > room.host || n.gpu > room.gpu {
		return fmt.Errorf("%w: %s needs an estimated %d MiB unified and %d MiB Metal, with %d and %d MiB available", swaputil.ErrInsufficientMemory, id, n.host, n.gpu, room.host, room.gpu)
	}
	return nil
}

func (m *metalCapacity) launchBudget(id string) (metalSample, launchRoom, error) {
	s, err := m.readSample()
	if err != nil {
		return s, launchRoom{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sample = s
	delete(m.loads, id)
	var siblings []string
	for other, p := range m.processes {
		st := p.State()
		if other != id && st != process.StateStopped && st != process.StateShutdown {
			siblings = append(siblings, other)
		}
	}
	if len(siblings) == 0 {
		m.baseline = s
	}
	budget := m.budgetLocked(s)
	free := budget.shared
	for _, other := range siblings {
		free -= budget.weights[other]
	}
	return s, launchRoom{shared: max(0, free), physical: budget.physical, alone: len(siblings) == 0}, nil
}

// Device allocations can outlive the evicted process briefly. The same
// deadline bounds the pre-fit wait and the last check immediately before exec.
func (m *metalCapacity) waitForRoom(ctx context.Context, id string, deadline time.Time, enough func(launchRoom) bool) (metalSample, launchRoom, error) {
	for {
		s, room, err := m.launchBudget(id)
		if err != nil || enough(room) || !time.Now().Before(deadline) {
			return s, room, err
		}
		select {
		case <-ctx.Done():
			return s, room, ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
}

func (m *metalCapacity) prepare(ctx context.Context, id string, args []string) ([]string, error) {
	m.mu.Lock()
	floor := m.minimum[id]
	expected := m.afterEviction
	if upper := max(floor, m.maximum[id]); upper > 0 {
		expected = min(expected, upper)
	}
	var deadline time.Time
	if m.didEvict {
		deadline = time.Now().Add(12 * time.Second)
	}
	m.mu.Unlock()
	_, room, err := m.waitForRoom(ctx, id, deadline, func(r launchRoom) bool {
		return r.shared >= min(floor, expected) && r.shared+256 >= expected
	})
	if err != nil {
		return nil, err
	}
	model := m.models[id]
	hint := model.Memory * mibPerGiB
	shared := hint
	var physical metalNeed
	if filepath.Base(args[0]) == "llama-server" {
		profile, err := probeMetalModel(ctx, args, model.Env)
		if err != nil {
			return nil, err
		}
		env := append(os.Environ(), model.Env...)
		extra := runtimeAllowance(args, env)
		pageable := pageableWeights(args, env)
		fitPageable := room.alone && pageable
		fitBudget := metalNeed{host: room.shared, gpu: room.shared}
		if fitPageable {
			// Use the launch check's budget for a lone mmap model.
			fitBudget = room.physical
		} else if room.alone {
			minSize, err := profile.Min.requiredMiB()
			if err != nil {
				return nil, err
			}
			minimum := max(room.shared, minSize+extra.host)
			fitBudget = metalNeed{host: minimum, gpu: minimum}
		}
		originalLen := len(args)
		args, err = fitMetalContext(ctx, args, model.Env, profile, fitBudget, extra, fitPageable)
		if err != nil {
			return nil, err
		}
		chosen := profile.Max
		if len(args) != originalLen {
			exact, err := probeMetalModel(ctx, args, model.Env)
			if err != nil {
				return nil, err
			}
			chosen = exact.Max
		}
		size, err := chosen.requiredMiB()
		if err != nil {
			return nil, err
		}
		shared = max(hint, size+extra.host)
		physical, err = chosen.requirement(pageable)
		if err != nil {
			return nil, err
		}
		physical.host += extra.host
		physical.gpu += extra.gpu
	}
	sample, room, err := m.waitForRoom(ctx, id, deadline, func(r launchRoom) bool {
		if r.alone {
			return physical.check(id, r.physical) == nil
		}
		return shared > 0 && shared <= r.shared
	})
	if err != nil {
		return nil, err
	}
	exclusive := shared == 0 || shared > room.shared
	if exclusive && !room.alone {
		return nil, fmt.Errorf("%w: %s requires exclusive use of the model pool", swaputil.ErrInsufficientMemory, id)
	}
	if room.alone {
		if err := physical.check(id, room.physical); err != nil {
			return nil, err
		}
	}
	reservation := shared
	if exclusive {
		reservation = room.shared
	}
	m.mu.Lock()
	m.loads[id] = metalLoad{before: sample, reservation: reservation, exclusive: exclusive}
	m.mu.Unlock()
	m.logger.Infof("matrix: %s admitted with %d MiB reserved (exclusive=%t)", id, reservation, exclusive)
	return args, nil
}

func (m *metalCapacity) finish(id string, success bool) {
	s, err := m.readSample()
	m.mu.Lock()
	defer m.mu.Unlock()

	l, ok := m.loads[id]
	if !success || !ok {
		delete(m.loads, id)
		return
	}
	if err == nil {
		m.sample = s
		// External allocations can race a load. Bound attribution by its plan.
		limit := l.reservation
		if l.exclusive {
			limit = max(l.before.limit, l.before.elastic)
		}
		l.host = min(limit, max(0, l.before.available-s.available))
		l.gpu = min(limit, max(0, s.used-l.before.used))
	}
	m.loads[id] = l
}

func mlxActive(ctx context.Context, base string) (int, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+"/props", nil)
	if err != nil {
		return 0, false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, false
	}
	defer resp.Body.Close()
	var props struct {
		Memory struct {
			Active int64 `json:"active_bytes"`
			Cache  int64 `json:"cache_bytes"`
		}
	}
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&props) != nil || props.Memory.Active <= 0 {
		return 0, false
	}
	return int((props.Memory.Active + props.Memory.Cache) >> 20), true
}

func (m *metalCapacity) monitor(ctx context.Context) {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		s, err := m.readSample()
		if err != nil {
			continue
		}
		m.mu.Lock()
		if m.loading != "" {
			m.mu.Unlock()
			continue
		}
		m.sample = s
		m.mu.Unlock()
		for id, model := range m.models {
			status := m.processes[id].Status()
			if status.State != process.StateReady {
				continue
			}
			args, err := model.SanitizedCommand()
			if err != nil || len(args) == 0 || filepath.Base(args[0]) != "mlx-serve" {
				continue
			}
			probe, cancel := context.WithTimeout(ctx, time.Second)
			active, ok := mlxActive(probe, model.Proxy)
			cancel()
			m.mu.Lock()
			l, exists := m.loads[id]
			if now := m.processes[id].Status(); ok && exists && m.loading == "" && now.State == process.StateReady && now.ReadySince == status.ReadySince {
				l.host = max(0, l.host+active-l.gpu)
				l.gpu = active
				l.reservation = max(m.minimum[id], active, l.host)
				m.loads[id] = l
			}
			m.mu.Unlock()
		}
		event.Emit(swaputil.CapacityChangedEvent{})
	}
}

// Probe outside the scheduler loop. Concurrent requests for a cold model
// share the same dry run. Reloading the configuration discards its profile.
func (m *metalCapacity) profile(ctx, lifetime context.Context, id string) error {
	model := m.models[id]
	args, err := model.SanitizedCommand()
	if err != nil {
		return err
	}
	if len(args) == 0 {
		return fmt.Errorf("empty command for %s", id)
	}
	if filepath.Base(args[0]) != "llama-server" {
		return nil
	}
	m.mu.Lock()
	_, ok := m.maximum[id]
	m.mu.Unlock()
	if ok {
		return nil
	}
	result := m.probes.DoChan(id, func() (any, error) {
		profile, err := probeMetalModel(lifetime, args, model.Env)
		if err != nil {
			return nil, err
		}
		floor, err := profile.Min.requiredMiB()
		if err != nil {
			return nil, err
		}
		env := append(os.Environ(), model.Env...)
		allowance := runtimeAllowance(args, env)
		upper, err := profile.Max.requiredMiB()
		if err != nil {
			return nil, err
		}
		pageable := pageableWeights(args, env)
		physical, err := profile.Min.requirement(pageable)
		if err != nil {
			return nil, err
		}
		// Auto-fit can change device placement as well as context. Either
		// projected placement could fit after the other children have exited.
		upperNeed, err := profile.Max.requirement(pageable)
		if err != nil {
			return nil, err
		}
		physical.host = min(physical.host, upperNeed.host)
		physical.gpu = min(physical.gpu, upperNeed.gpu)
		physical.host += allowance.host
		physical.gpu += allowance.gpu
		m.mu.Lock()
		m.physicalMinimum[id] = physical
		m.maximum[id] = max(model.Memory*mibPerGiB, upper+allowance.host)
		m.minimum[id] = max(model.Memory*mibPerGiB, min(floor, upper)+allowance.host)
		m.mu.Unlock()
		return nil, nil
	})
	select {
	case r := <-result:
		return r.Err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// MetalCapacity reports a common snapshot for the UI in GiB.
func (r *Matrix) MetalCapacity() (float64, map[string]float64, map[string]float64) {
	m := r.metal
	if m == nil {
		return 0, nil, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.loading == "" {
		if fresh, err := m.readSample(); err == nil {
			m.sample = fresh
		}
	}
	budget := m.budgetLocked(m.sample)
	total, weights, wiredShare := budget.shared, budget.weights, budget.wiredShare
	if m.loading != "" {
		total = m.displayDuringLoad
	}
	used, reserved := map[string]float64{}, map[string]float64{}
	for id, load := range m.loads {
		if m.processes[id].State() == process.StateReady {
			used[id] = (float64(max(0, load.host-load.gpu)) + float64(load.gpu)*wiredShare) / mibPerGiB
		}
	}
	for id, n := range weights {
		// A stopped model with a large hint or projection would take this entire pool.
		state := m.processes[id].State()
		if state == process.StateStopped || state == process.StateShutdown {
			n = min(n, total)
		}
		reserved[id] = float64(n) / mibPerGiB
	}
	return float64(total) / mibPerGiB, reserved, used
}
