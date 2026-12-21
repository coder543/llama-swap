package scheduler

import (
	"fmt"
	"sort"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// defaultConcurrencyLimit caps simultaneous in-flight requests per model when
// the model config leaves concurrencyLimit unset.
const defaultConcurrencyLimit = 10

// activeSwap tracks one in-flight swap and the callers waiting on it.
type activeSwap struct {
	modelID    string
	generation uint64
	cancel     func()
	evict      []string
	waiters    []HandlerReq
}

// FIFO serves requests in arrival order, allowing consecutive requests to run
// concurrently when their models and concurrency limits permit it.
type FIFO struct {
	name    string
	logger  *logmon.Monitor
	planner Swapper
	effects Effects

	limits   map[string]int
	costs    map[string]int64
	active   map[string]*activeSwap
	reserved map[string]int
	inFlight map[string]int
	queued   []HandlerReq

	nextGeneration uint64
	lastGranted    map[string]uint64
	useCounter     uint64
}

// NewFIFO builds a FIFO scheduler. Per-model concurrency limits are derived
// from models: each model's ConcurrencyLimit overrides defaultConcurrencyLimit
// when set to a value greater than zero.
func NewFIFO(name string, logger *logmon.Monitor, planner Swapper, _ config.FifoConfig, models map[string]config.ModelConfig, eff Effects) *FIFO {
	limits := make(map[string]int, len(models))
	costs := make(map[string]int64, len(models))
	for id, mc := range models {
		costs[id] = mc.EvictCost
		limit := defaultConcurrencyLimit
		if mc.ConcurrencyLimit > 0 {
			limit = mc.ConcurrencyLimit
		}
		limits[id] = limit
	}

	return &FIFO{
		name:        name,
		logger:      logger,
		planner:     planner,
		effects:     eff,
		limits:      limits,
		costs:       costs,
		active:      make(map[string]*activeSwap),
		reserved:    make(map[string]int),
		inFlight:    make(map[string]int),
		lastGranted: make(map[string]uint64),
	}
}

// OnRequest decides what to do with one incoming ServeHTTP request. It never
// blocks indefinitely: any work that has to wait (starting a process, stopping
// siblings, waiting for ready) is deferred to a swap goroutine and reported back
// via OnSwapDone.
//
// The decision tree, in order:
//
//  1. Unknown model — respond with ErrModelNotFound and move on.
//     If earlier work is queued or this model's concurrency limit is full,
//     append to the queue.
//  2. A swap to the same model is already in flight — attach this waiter so
//     one swap serves all callers that asked for the same model.
//  3. Fast path — the target process is already ready, the planner sees
//     nothing to evict, and no in-flight swap is evicting it. Hand back its
//     ServeHTTP immediately.
//  4. The planner cannot make room without a protected model — park in the
//     queue until a swap or serve completes.
//  5. Would collide with an in-flight swap (we'd stop their target, or they're
//     stopping us) — park in the queue for OnSwapDone to drain.
//  6. Would evict a process that is still handling requests — park in the
//     queue. OnServeDone will retry when the busy process drains.
//  7. Otherwise — start a new swap. This may run in parallel with other active
//     swaps when their evict sets don't intersect.
func (s *FIFO) OnRequest(req HandlerReq) {
	// (1) Unknown model.
	processState, ok := s.effects.ModelState(req.Model)
	if !ok {
		s.logger.Debugf("%s: model %s not handled by this router", s.name, req.Model)
		s.rejectAdmission(req, ErrModelNotFound)
		return
	}

	if !s.admit(req) {
		return
	}
	// Once a request is waiting, later requests cannot bypass it, even if
	// their model is already running or is currently loading.
	if len(s.queued) > 0 || s.slotsUsed(req.Model) >= s.limit(req.Model) {
		s.enqueue(req)
		return
	}

	// (2) Join an in-flight swap for the same model.
	if sw, ok := s.active[req.Model]; ok {
		s.logger.Debugf("%s: joining in-flight swap for model %s (%d waiters)", s.name, req.Model, len(sw.waiters)+1)
		sw.waiters = append(sw.waiters, req)
		return
	}

	planning := s.planningState(req.Model)
	decision := s.planner.EvictionFor(req.Model, planning)
	if decision.Err != nil {
		s.grantError(req, decision.Err)
		return
	}
	evict := decision.Evict

	// (3) Fast path: ready, nothing to evict, and nobody is evicting us.
	if processState == process.StateReady && !decision.Blocked && len(evict) == 0 && !collidesWith(req.Model, evict, s.active) {
		s.logger.Debugf("%s: fast-path serving model %s (already ready)", s.name, req.Model)
		s.grantHandler(req, req.Model)
		return
	}

	if req.NoAutoload {
		s.grantError(req, swaputil.ErrAutoloadDisabled)
		return
	}

	// Capacity-based planners can distinguish "nothing to evict" from "no
	// currently evictable combination can make room". Wait for a protected
	// model's swap or request to finish, both of which re-drain the queue.
	if decision.Blocked {
		s.logger.Debugf("%s: queuing request for model %s (eviction plan blocked by active model)", s.name, req.Model)
		s.enqueue(req)
		return
	}

	// (5) Collision with an in-flight swap — queue.
	if collidesWith(req.Model, evict, s.active) {
		s.logger.Debugf("%s: queuing request for model %s (collides with in-flight swap)", s.name, req.Model)
		s.enqueue(req)
		return
	}

	// (6) Would evict a busy process — queue until it drains.
	if conflictsWithInFlight(evict, s.inFlight) {
		s.logger.Debugf("%s: queuing request for model %s (would evict in-flight process)", s.name, req.Model)
		s.enqueue(req)
		return
	}

	// (7) Start a new (possibly parallel) swap.
	s.logger.Debugf("%s: starting swap for model %s, evicting %v", s.name, req.Model, evict)
	s.startSwap(req, evict, planning)
}

// OnCancel removes a request whose client has disconnected from the queue and
// from every in-flight swap's waiters. If the request was the sole waiter of an
// active swap, the swap goroutine is left to complete on its own — OnSwapDone
// will find no waiters and simply clean up. This prevents drainQueue from ever
// starting a model load for a caller that is no longer there.
func (s *FIFO) OnCancel(req HandlerReq) {
	removed := false

	// Prune from the queue.
	if len(s.queued) > 0 {
		kept := s.queued[:0]
		for _, q := range s.queued {
			if q.Respond == req.Respond {
				removed = true
				s.release(q.Model)
				continue
			}
			kept = append(kept, q)
		}
		s.queued = kept
	}

	// Prune from any active swap's waiters.
	for _, sw := range s.active {
		filtered := sw.waiters[:0]
		for _, w := range sw.waiters {
			if w.Respond == req.Respond {
				removed = true
				s.release(w.Model)
				continue
			}
			filtered = append(filtered, w)
		}
		sw.waiters = filtered
	}

	if removed {
		s.logger.Debugf("%s: cancelled request for model %s pruned from scheduler", s.name, req.Model)
		broadcastQueuePositions(s.queued)
		s.drainQueue()
	}
}

// OnSwapDone fans the result out to every waiter that joined this swap, removes
// the swap from the active map, then walks the queue once, promoting any items
// that no longer collide with the remaining active set. FIFO order is preserved:
// items still blocked stay in place.
func (s *FIFO) OnSwapDone(ev SwapDone) {
	sw, ok := s.active[ev.ModelID]
	if !ok || sw.generation != ev.Generation {
		return
	}
	sw.cancel()
	delete(s.active, ev.ModelID)

	for _, w := range sw.waiters {
		if ev.Err != nil {
			s.grantError(w, ev.Err)
		} else {
			s.grantHandler(w, ev.ModelID)
		}
	}

	s.drainQueue()
}

// OnServeDone decrements the per-model in-flight count and retries the queue,
// allowing a waiting request to use a newly freed slot or an idle model to be
// evicted.
func (s *FIFO) OnServeDone(ev ServeDoneEvent) {
	s.inFlight[ev.ModelID]--
	s.release(ev.ModelID)
	if s.inFlight[ev.ModelID] <= 0 {
		delete(s.inFlight, ev.ModelID)
	}
	s.drainQueue()
}

// OnUnload reconciles router-owned state with the impending Stop, performs the
// Stop (synchronously, via Effects) so callers of Unload remain blocked until
// each targeted process has exited, then drains the queue.
func (s *FIFO) OnUnload(targets []string, timeout time.Duration) {
	unloadErr := fmt.Errorf("%s: model unloaded", s.name)

	targetSet := make(map[string]bool, len(targets))
	for _, id := range targets {
		targetSet[id] = true
	}

	// Cancel and join swaps before stopping their targets: otherwise a swap
	// still evicting siblings could restart its target after the unload.
	for id := range targetSet {
		sw, ok := s.active[id]
		if !ok {
			continue
		}
		sw.cancel()
		for _, w := range sw.waiters {
			s.grantError(w, unloadErr)
		}
		delete(s.active, id)
	}

	// Drop queued requests addressed to unloaded models. Requests for other
	// models stay queued and may benefit from drainQueue at the end.
	if len(s.queued) > 0 {
		kept := s.queued[:0]
		for _, w := range s.queued {
			if targetSet[w.Model] {
				s.grantError(w, unloadErr)
				continue
			}
			kept = append(kept, w)
		}
		s.queued = kept
	}

	// Stop the targeted processes. Done synchronously so Unload's caller can
	// rely on "after Unload returns, the process is stopped". inFlight is
	// intentionally NOT cleared here: each dying handler will fire its tracked
	// serve and reach OnServeDone in the normal way.
	s.effects.StopProcesses(timeout, targets)

	// Removing entries from active above may have unblocked queued requests
	// that previously collided with the now-cancelled swaps.
	s.drainQueue()
}

// Evictions plans each target with the same inputs as OnRequest.
func (s *FIFO) Evictions(targets []string) map[string]Eviction {
	out := make(map[string]Eviction, len(targets))
	for _, target := range targets {
		state, ok := s.effects.ModelState(target)
		if !ok {
			continue
		}
		// A request for a target with a swap in flight joins that swap
		// (OnRequest step 2), so it stops nothing beyond what is committed.
		if _, swapping := s.active[target]; swapping {
			if state != process.StateReady {
				state = process.StateStarting
			}
			out[target] = Eviction{State: state}
			continue
		}
		decision := s.planner.EvictionFor(target, s.planningState(target))
		if decision.Blocked || decision.Err != nil {
			continue
		}
		evict := decision.Evict
		var cost int64
		for _, id := range evict {
			cost += s.costs[id]
		}
		out[target] = Eviction{Models: evict, Cost: cost, State: state}
	}
	return out
}

// OnShutdown grants err to every waiter still held by the scheduler.
func (s *FIFO) OnShutdown(err error) {
	for _, sw := range s.active {
		sw.cancel()
		for _, w := range sw.waiters {
			s.grantError(w, err)
		}
	}
	for _, w := range s.queued {
		s.grantError(w, err)
	}
}

// grantHandler hands the caller a tracked handler for modelID and, only if the
// caller was still there to receive it, bumps the in-flight count. Incrementing
// when the grant failed would strand the counter and block future evictions.
func (s *FIFO) grantHandler(req HandlerReq, modelID string) {
	if s.effects.GrantServe(req, modelID) {
		s.inFlight[modelID]++
		s.useCounter++
		s.lastGranted[modelID] = s.useCounter
	} else {
		s.release(modelID)
	}
}

// grantError reports a post-admission error to the caller and releases the
// request's reserved concurrency slot.
func (s *FIFO) grantError(req HandlerReq, err error) {
	s.release(req.Model)
	s.effects.GrantError(req, err)
}

// admit acknowledges that the scheduler accepted the request. Reservations
// track all accepted work until it completes, is cancelled, or fails.
func (s *FIFO) admit(req HandlerReq) bool {
	if !sendAdmission(req, nil) {
		return false
	}
	s.reserved[req.Model]++
	return true
}

func (s *FIFO) slotsUsed(modelID string) int {
	n := s.inFlight[modelID]
	if sw := s.active[modelID]; sw != nil {
		n += len(sw.waiters)
	}
	return n
}

func (s *FIFO) rejectAdmission(req HandlerReq, err error) {
	sendAdmission(req, err)
}

func sendAdmission(req HandlerReq, err error) bool {
	if req.Admit == nil {
		return true
	}
	done := reqDone(req)
	select {
	case <-done:
		return false
	default:
	}
	select {
	case req.Admit <- err:
		return true
	case <-done:
		return false
	}
}

func reqDone(req HandlerReq) <-chan struct{} {
	if req.Ctx == nil {
		return nil
	}
	return req.Ctx.Done()
}

func (s *FIFO) release(modelID string) {
	if s.reserved[modelID] <= 0 {
		panic(fmt.Sprintf("%s: release without reservation for model %s", s.name, modelID))
	}
	s.reserved[modelID]--
	if s.reserved[modelID] == 0 {
		delete(s.reserved, modelID)
	}
}

// limit returns the per-model concurrency cap, defaulting to
// defaultConcurrencyLimit when the model has no explicit entry.
func (s *FIFO) limit(modelID string) int {
	if l, ok := s.limits[modelID]; ok {
		return l
	}
	return defaultConcurrencyLimit
}

// startSwap records the swap as active and launches it via Effects. It passes
// the same running set and in-flight counts to the planner for logging.
func (s *FIFO) startSwap(initial HandlerReq, evict []string, state PlanningState) {
	s.nextGeneration++
	sw := &activeSwap{
		modelID:    initial.Model,
		generation: s.nextGeneration,
		evict:      evict,
		waiters:    []HandlerReq{initial},
	}
	s.active[initial.Model] = sw
	s.planner.OnSwapStart(initial.Model, state)
	sw.cancel = s.effects.StartSwap(initial.Model, sw.generation, evict)
}

// enqueue appends to the end of the arrival-ordered queue.
func (s *FIFO) enqueue(req HandlerReq) {
	s.queued = append(s.queued, req)
	sendQueuePosition(req, len(s.queued))
}

// drainQueue walks the queued requests in order, re-running the OnRequest
// decision tree against the (now smaller) active set. Items that can now start
// or join become satisfied; items still blocked remain queued in original order
// so they get another chance on the next swap completion.
func (s *FIFO) drainQueue() {
	if len(s.queued) == 0 {
		return
	}
	pending := s.queued
	var remaining []HandlerReq
	for i, req := range pending {
		if reqDone(req) != nil && req.Ctx.Err() != nil {
			s.release(req.Model)
			continue
		}
		if s.slotsUsed(req.Model) >= s.limit(req.Model) {
			remaining = append(remaining, pending[i:]...)
			break
		}
		state, ok := s.effects.ModelState(req.Model)
		if !ok {
			s.grantError(req, ErrModelNotFound)
			continue
		}
		if sw, ok := s.active[req.Model]; ok {
			s.logger.Debugf("%s: queued request for model %s now joining in-flight swap", s.name, req.Model)
			sw.waiters = append(sw.waiters, req)
			continue
		}
		planning := s.planningState(req.Model)
		decision := s.planner.EvictionFor(req.Model, planning)
		if decision.Err != nil {
			s.grantError(req, decision.Err)
			continue
		}
		evict := decision.Evict
		if state == process.StateReady && !decision.Blocked && len(evict) == 0 && !collidesWith(req.Model, evict, s.active) {
			s.logger.Debugf("%s: queued request for model %s now served fast-path", s.name, req.Model)
			s.grantHandler(req, req.Model)
			continue
		}
		// A model permitted at the HTTP layer may have been evicted by
		// an earlier request. Only joining or serving an existing load is safe.
		if req.NoAutoload {
			s.grantError(req, swaputil.ErrAutoloadDisabled)
			continue
		}
		if decision.Blocked {
			remaining = append(remaining, pending[i:]...)
			break
		}
		if collidesWith(req.Model, evict, s.active) {
			remaining = append(remaining, pending[i:]...)
			break
		}
		if conflictsWithInFlight(evict, s.inFlight) {
			remaining = append(remaining, pending[i:]...)
			break
		}
		s.logger.Debugf("%s: queued request for model %s now starting swap, evicting %v", s.name, req.Model, evict)
		s.startSwap(req, evict, planning)
	}
	s.queued = remaining
	broadcastQueuePositions(s.queued)
}

// planningState is the live model state handed to the Swapper: every process the
// baseRouter reports as running, unioned with the targets of in-flight swaps
// (excluding excludeActive, the model whose own swap is being decided — its
// in-flight entry must not count as "already running"). The result is sorted so
// eviction decisions derived from it are deterministic.
func (s *FIFO) planningState(excludeActive string) PlanningState {
	seen := make(map[string]struct{})
	var out []string
	add := func(id string) {
		if _, dup := seen[id]; dup {
			return
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	for id := range s.effects.RunningModels() {
		add(id)
	}
	for _, id := range activeTargets(s.active, excludeActive) {
		add(id)
	}
	sort.Strings(out)

	protected := make(map[string]struct{})
	for id, count := range s.inFlight {
		if count > 0 {
			protected[id] = struct{}{}
		}
	}
	for _, id := range activeTargets(s.active, excludeActive) {
		protected[id] = struct{}{}
	}

	return PlanningState{
		Running:     out,
		Protected:   protected,
		LastGranted: s.lastGranted,
		InFlight:    s.inFlight,
	}
}

// activeTargets returns the IDs of every in-flight swap target except exclude.
// The planner uses this to account for models committed to but not yet reflected
// in process state.
func activeTargets(active map[string]*activeSwap, exclude string) []string {
	if len(active) == 0 {
		return nil
	}
	out := make([]string, 0, len(active))
	for id := range active {
		if id == exclude {
			continue
		}
		out = append(out, id)
	}
	return out
}

// collidesWith reports whether a new swap with this target and evict set can
// safely run alongside the currently active swaps. Same-target callers should
// JOIN (handled before this) — they do not collide with themselves.
func collidesWith(target string, evict []string, active map[string]*activeSwap) bool {
	for id, sw := range active {
		if id == target {
			continue
		}
		if containsString(evict, id) {
			return true
		}
		if containsString(sw.evict, target) {
			return true
		}
		if slicesOverlap(evict, sw.evict) {
			return true
		}
	}
	return false
}

// slicesOverlap reports whether xs and ys share any common element.
func slicesOverlap(xs, ys []string) bool {
	for _, x := range xs {
		if containsString(ys, x) {
			return true
		}
	}
	return false
}

// conflictsWithInFlight reports whether any model in evict is still handling
// requests. Stopping a busy process would cancel its callers' connections, so
// the scheduler defers the swap until those callers finish.
func conflictsWithInFlight(evict []string, inFlight map[string]int) bool {
	for _, m := range evict {
		if inFlight[m] > 0 {
			return true
		}
	}
	return false
}

func containsString(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// broadcastQueuePositions sends each queued request its current 1-indexed
// position. Sends are non-blocking: if the channel is full, the old value is
// drained first so the consumer always sees the latest position.
func broadcastQueuePositions(queued []HandlerReq) {
	for i, req := range queued {
		sendQueuePosition(req, i+1)
	}
}

func sendQueuePosition(req HandlerReq, pos int) {
	select {
	case req.PositionCh <- pos:
	default:
		select {
		case <-req.PositionCh:
		default:
		}
		select {
		case req.PositionCh <- pos:
		default:
		}
	}
}
