package daemon

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/shaul/mesh/internal/protocol"
	"github.com/shaul/mesh/internal/recovery"
	meshserve "github.com/shaul/mesh/internal/serve"
	"github.com/shaul/mesh/internal/session"
	"github.com/shaul/mesh/internal/storage"
)

type serviceRuntimeStore interface {
	ListServiceRuntime(context.Context) ([]storage.ServiceRuntime, error)
	GetServiceRuntime(context.Context, string) (storage.ServiceRuntime, error)
	CompareServiceRuntime(context.Context, *storage.ServiceRuntime, *storage.ServiceRuntime) error
}

type managedDemandSessions interface {
	reserveLabelled(context.Context) (session.Reservation, error)
	// releaseReserved gives back a reservation whose start launched nothing,
	// and neverLaunched reads from it that nothing was launched.
	releaseReserved(session.Reservation) error
	neverLaunched(*storage.ServiceAttempt) bool
	startReserved(context.Context, session.Reservation, meshserve.Service) (session.CommandProcess, error)
	ownedFate(context.Context, *storage.ServiceAttempt) ownedObservation
	stopOwned(context.Context, *storage.ServiceAttempt) error
}

type runtimeIntent struct {
	before, next *storage.ServiceRuntime
	done         chan struct{}
	uncertain    bool
	definition   bool
	finished     bool
	apply        func()
}

// The acceptance mutex protects only intent admission and brief snapshots. An
// admitted intent excludes later transitions while SQLite runs without the mutex.
type demandPersistence struct {
	mu                sync.Mutex
	pending           *runtimeIntent
	store             serviceRuntimeStore
	records           map[string]storage.ServiceRuntime
	phases            sync.WaitGroup
	sessions          managedDemandSessions
	definitionUnknown bool
}

func (m *demandManager) restoreRuntime(store serviceRuntimeStore) error {
	sessions, ok := m.sessions.(managedDemandSessions)
	if !ok {
		return fmt.Errorf("daemon: exact managed session lifecycle is unavailable")
	}
	records, err := store.ListServiceRuntime(m.ctx)
	if err != nil {
		return fmt.Errorf("daemon: restore service runtime: %w", err)
	}
	if err := confirmRestoredRuntime(m.ctx, store, records); err != nil {
		return err
	}
	p := &demandPersistence{store: store, records: make(map[string]storage.ServiceRuntime), sessions: sessions}
	for _, record := range records {
		p.records[record.Name] = record
	}
	m.persistence = p
	return nil
}

func confirmRestoredRuntime(parent context.Context, store serviceRuntimeStore, records []storage.ServiceRuntime) error {
	ctx, cancel := context.WithTimeout(parent, serviceReconcileTimeout)
	defer cancel()
	for _, record := range records {
		if err := store.CompareServiceRuntime(ctx, &record, &record); err != nil {
			return fmt.Errorf("daemon: confirm restored service runtime %s: %w", record.Name, err)
		}
	}
	return nil
}

func runtimeToken() string {
	var token [16]byte
	_, _ = rand.Read(token[:])
	return hex.EncodeToString(token[:])
}

func (m *demandManager) beginAcceptance(ctx context.Context, definition bool) (*runtimeIntent, error) {
	p := m.persistence
	for {
		p.mu.Lock()
		if m.closed.Load() || p.definitionUnknown && !definition {
			p.mu.Unlock()
			return nil, fmt.Errorf("daemon: service runtime is shut down")
		}
		if p.pending == nil {
			intent := &runtimeIntent{done: make(chan struct{})}
			p.pending = intent
			intent.definition = definition
			p.phases.Add(1)
			p.mu.Unlock()
			return intent, nil
		}
		pending := p.pending
		uncertain := pending.uncertain
		done := pending.done
		p.mu.Unlock()
		if uncertain {
			return nil, fmt.Errorf("daemon: service runtime persistence is uncertain")
		}
		select {
		case <-done:
		case <-ctx.Done():
			return nil, fmt.Errorf("daemon: wait for service acceptance: %w", ctx.Err())
		}
	}
}

func (m *demandManager) endAcceptance(intent *runtimeIntent, uncertain bool) {
	p := m.persistence
	p.mu.Lock()
	intent.uncertain = uncertain
	intent.finished = true
	intent.definition = false
	if !uncertain {
		p.pending = nil
	}
	close(intent.done)
	p.phases.Done()
	p.mu.Unlock()
}

func (m *demandManager) BeginDefinition(ctx context.Context) (func(), error) {
	if m.persistence == nil {
		return func() {}, nil
	}
	intent, err := m.beginAcceptance(ctx, true)
	if err != nil {
		return nil, err
	}
	return func() {
		m.persistence.mu.Lock()
		finished := intent.finished
		m.persistence.mu.Unlock()
		if !finished {
			m.endAcceptance(intent, false)
		}
	}, nil
}

// Exact asynchronous results belong to the lifecycle owner shared by successive
// definition handles. Controls additionally validate their immutable generation.
func (m *demandManager) currentRuntimeRoute(r *demandRoute) bool {
	name := r.runtimeName()
	m.mu.Lock()
	defer m.mu.Unlock()
	current := m.routes[name]
	if current == nil {
		current = m.retiring[name]
	}
	return current != nil && current.demandRouteState == r.demandRouteState
}

func (r *demandRoute) runtimeName() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.service.Name
}

func cloneRuntime(record storage.ServiceRuntime) storage.ServiceRuntime {
	if record.Attempt != nil {
		attempt := *record.Attempt
		attempt.Launched = cloneRuntimeDefinition(attempt.Launched)
		record.Attempt = &attempt
	}
	if record.Definition != nil {
		definition := cloneRuntimeDefinition(*record.Definition)
		record.Definition = &definition
	}
	return record
}

func cloneRuntimeDefinition(service meshserve.Service) meshserve.Service {
	service.Listens = slices.Clone(service.Listens)
	if service.Demand != nil {
		recipe := *service.Demand
		recipe.Env = slices.Clone(recipe.Env)
		service.Demand = &recipe
	}
	return service
}

func (r *demandRoute) changeRuntime(change func(*storage.ServiceRuntime) error, apply func()) error {
	m := r.manager
	if m.persistence == nil {
		if apply != nil {
			apply()
		}
		return nil
	}
	intent, err := m.beginAcceptance(m.ctx, false)
	if err != nil {
		return err
	}
	if !m.currentRuntimeRoute(r) {
		m.endAcceptance(intent, false)
		return fmt.Errorf("daemon: stale service route")
	}
	p := m.persistence
	record, exists := p.records[r.runtimeName()]
	if exists {
		before := cloneRuntime(record)
		intent.before = &before
	}
	if !exists {
		definition := cloneRuntimeDefinition(r.definition())
		record = storage.ServiceRuntime{Name: definition.Name, Definition: &definition, Generation: runtimeToken(), Phase: storage.ServiceNone}
	}
	next := cloneRuntime(record)
	if err := change(&next); err != nil {
		m.endAcceptance(intent, false)
		return err
	}
	if exists && record.Equal(next) {
		if apply != nil {
			apply()
		}
		m.endAcceptance(intent, false)
		return nil
	}
	next.Version++
	intent.next, intent.apply = &next, apply
	return m.persistIntent(m.ctx, intent)
}

func (m *demandManager) persistIntent(parent context.Context, intent *runtimeIntent) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), serviceReconcileTimeout)
	defer cancel()
	err := m.persistence.store.CompareServiceRuntime(ctx, intent.before, intent.next)
	if err != nil {
		err = m.confirmIntent(ctx, intent, err)
	}
	if err != nil {
		m.endAcceptance(intent, true)
		m.report(fmt.Errorf("daemon: service runtime remains uncertain: %w", err))
		return err
	}
	p := m.persistence
	name := ""
	if intent.before != nil {
		name = intent.before.Name
	}
	p.mu.Lock()
	if intent.next != nil {
		name = intent.next.Name
		p.records[name] = *intent.next
	} else {
		delete(p.records, name)
	}
	p.mu.Unlock()
	if intent.apply != nil {
		intent.apply()
	}
	if !intent.definition {
		m.endAcceptance(intent, false)
	}
	return nil
}

func (m *demandManager) confirmIntent(ctx context.Context, intent *runtimeIntent, cause error) error {
	name := ""
	if intent.before != nil {
		name = intent.before.Name
	}
	if intent.next != nil {
		name = intent.next.Name
	}
	observed, err := m.persistence.store.GetServiceRuntime(ctx, name)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return errors.Join(cause, err)
	}
	matchesOld := err == nil && intent.before != nil && observed.Equal(*intent.before)
	matchesNew := err == nil && intent.next != nil && observed.Equal(*intent.next)
	absent := errors.Is(err, sql.ErrNoRows) && (intent.before == nil || intent.next == nil)
	if !matchesOld && !matchesNew && !absent {
		return errors.Join(cause, storage.ErrServiceRuntimeConflict)
	}
	// Readback alone never acknowledges a failed durability barrier.
	if err := m.persistence.store.CompareServiceRuntime(ctx, intent.before, intent.next); err != nil {
		return fmt.Errorf("daemon: runtime confirmation: %w", err)
	}
	return nil
}

func (m *demandManager) reconcileRuntime() {
	p := m.persistence
	if p == nil || m.closed.Load() {
		return
	}
	p.mu.Lock()
	intent := p.pending
	if m.closed.Load() || intent == nil || !intent.uncertain {
		p.mu.Unlock()
		return
	}
	intent.uncertain = false
	intent.finished = false
	intent.done = make(chan struct{})
	p.phases.Add(1)
	p.mu.Unlock()
	_ = m.persistIntent(m.ctx, intent)
}

func (r *demandRoute) runtimeControl(stop bool, apply func()) error {
	if r.manager.persistence == nil {
		r.mu.Lock()
		defer r.unlock()
		if err := r.unavailableLocked(); err != nil {
			return err
		}
		apply()
		return nil
	}
	return r.changeRuntime(func(record *storage.ServiceRuntime) error {
		r.mu.Lock()
		unknown := r.owned == ownsUnknown
		unavailable := r.unavailableLocked()
		r.mu.Unlock()
		if unavailable != nil {
			return unavailable
		}
		if record.Version == 0 && unknown {
			return fmt.Errorf("daemon: prior service launch is unresolved")
		}
		if stop && record.Attempt != nil {
			oweRuntimeStop(record, causeStopRequested)
		}
		if !stop {
			record.Failures = 0
			record.RestartAt = time.Time{}
			record.Restarts = 0
		}
		return nil
	}, func() {
		r.mu.Lock()
		apply()
		r.unlock()
	})
}

func oweRuntimeStop(record *storage.ServiceRuntime, cause demandCause) {
	if record.Attempt == nil {
		return
	}
	if record.Phase != storage.ServiceCleanup {
		record.Attempt.StopToken = runtimeToken()
		record.Attempt.StopCause = string(cause)
	}
	record.Phase = storage.ServiceCleanup
}

func (r *demandRoute) runtimeRecord() (storage.ServiceRuntime, bool) {
	p := r.manager.persistence
	p.mu.Lock()
	defer p.mu.Unlock()
	record, ok := p.records[r.runtimeName()]
	return cloneRuntime(record), ok
}

func (r *demandRoute) prepareRuntimeStart(transition *demandTransition, service meshserve.Service, cause demandCause) (session.Reservation, error) {
	var reference session.Reservation
	err := r.changeRuntime(func(record *storage.ServiceRuntime) error {
		r.mu.Lock()
		allowed := r.pending == transition && !r.removed && !r.stopRequested && sameLaunch(r.service.Demand, service.Demand) && r.service.Label() == service.Label()
		r.mu.Unlock()
		if !allowed || record.Attempt != nil {
			return fmt.Errorf("daemon: launch superseded or still owns an attempt")
		}
		var err error
		reference, err = r.manager.persistence.sessions.reserveLabelled(r.manager.ctx)
		if err != nil {
			return err
		}
		if err := reference.Validate(); err != nil {
			return fmt.Errorf("daemon: invalid managed reference: %w", err)
		}
		now := r.manager.now()
		record.Phase = storage.ServiceStarting
		record.Attempt = &storage.ServiceAttempt{Reference: reference, Launched: cloneRuntimeDefinition(service), StartedAt: now, Deadline: now.Add(service.Demand.ReadyTimeout)}
		if cause == causeKeptRestart {
			record.Restarts++
		}
		return nil
	}, nil)
	return reference, err
}

func (r *demandRoute) runtimePhase(ref session.Reservation, phase storage.ServicePhase, process session.CommandProcess) error {
	var superseded error
	err := r.changeRuntime(func(record *storage.ServiceRuntime) error {
		if record.Attempt == nil || record.Attempt.Reference != ref {
			return fmt.Errorf("daemon: stale managed attempt")
		}
		// A stop can be accepted while launch is publishing the worker.
		// Save the identity for cleanup without advancing to readiness.
		record.Attempt.Process = process
		if record.Phase == storage.ServiceCleanup {
			superseded = fmt.Errorf("daemon: managed attempt owes cleanup")
			return nil
		}
		record.Phase = phase
		if phase == storage.ServiceReady {
			record.Attempt.ReadyAt = r.manager.now()
		}
		return nil
	}, nil)
	if err != nil {
		return err
	}
	return superseded
}

func (r *demandRoute) runRuntimeStart(transition *demandTransition, service meshserve.Service, cause demandCause) {
	m := r.manager
	defer m.goroutines.Done()
	ref, err := r.prepareRuntimeStart(transition, service, cause)
	if err != nil {
		m.finishPhase()
		r.markUnlaunched(ref)
		r.runtimeFailedAdmission()
		r.settleUnlaunched()
		r.finishStart(transition, "", err, cause)
		return
	}
	process, err := m.persistence.sessions.startReserved(m.ctx, ref, service)
	m.finishPhase()
	if errors.As(err, new(publicationError)) {
		m.report(err)
		err = nil
	}
	if err != nil {
		var noStart *recovery.LaunchFailure
		if errors.As(err, &noStart) {
			r.markUnlaunched(ref)
			r.settleUnlaunched()
			err = demandFailure{summary: err.Error(), message: err.Error(), ended: true}
		}
	} else {
		err = r.runtimePhase(ref, storage.ServiceReadiness, process)
		if err == nil {
			err = r.awaitRuntimeReady(service, ref)
		}
	}
	if err == nil {
		err = r.runtimePhase(ref, storage.ServiceReady, process)
	}
	r.finishStart(transition, ref.ID, err, cause)
	if err == nil {
		m.sessions.pruneLabelled(m.ctx, service.Label(), ref.ID)
	}
}

func (r *demandRoute) markUnlaunched(ref session.Reservation) {
	// A start refused before it reserved anything adds no attempt, and must
	// not hide one that is still waiting to be given back.
	if ref == (session.Reservation{}) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unlaunched = ref
}

// settleUnlaunched gives back an attempt no process was made for, because no
// session will ever end to clear it: first its reservation, then its place in
// the record. Until both are done it returns false, the attempt stays marked,
// and the supervisor tries again. A daemon that restarts in between reads the
// same from the reservation.
func (r *demandRoute) settleUnlaunched() bool {
	r.mu.Lock()
	ref := r.unlaunched
	r.mu.Unlock()
	if ref == (session.Reservation{}) {
		return true
	}
	releaseErr := r.manager.persistence.sessions.releaseReserved(ref)
	err := r.changeRuntime(func(record *storage.ServiceRuntime) error {
		if record.Attempt != nil && record.Attempt.Reference == ref {
			consumeRuntimeObservation(record, ownedObservation{fate: sessionEnded}, true, r.manager.now())
		}
		return nil
	}, r.mirrorRuntimeSchedule)
	if err != nil || releaseErr != nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.unlaunched == ref {
		r.unlaunched = session.Reservation{}
	}
	return true
}

func (r *demandRoute) awaitRuntimeReady(service meshserve.Service, ref session.Reservation) error {
	ctx := r.manager.ctx
	record, ok := r.runtimeRecord()
	if !ok || record.Attempt == nil || record.Attempt.Reference != ref {
		return fmt.Errorf("daemon: readiness lost its exact attempt")
	}
	deadline := record.Attempt.Deadline
	wallDeadline := time.Now().Add(min(max(deadline.Sub(r.manager.now()), 0), service.Demand.ReadyTimeout))
	ports := service.UpstreamPorts()
	numPorts := parseNumericPorts(ports)
	attr, hasAttr := r.manager.sessions.(attributedDemandSessions)
	requireAttribution := hasAttr && service.Kind == meshserve.Proxy && len(numPorts) > 0 && r.manager.verifyListeners != nil
	for {
		done, err := r.pollRuntimeReadiness(ctx, service, record.Attempt, deadline, wallDeadline, ports, numPorts, attr, requireAttribution)
		if done || err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("route %s: readiness: %w", service.Route(), ctx.Err())
		case <-time.After(r.manager.poll):
		}
	}
}

func (r *demandRoute) pollRuntimeReadiness(
	ctx context.Context,
	service meshserve.Service,
	attempt *storage.ServiceAttempt,
	deadline, wallDeadline time.Time,
	ports []string,
	numPorts []uint16,
	attr attributedDemandSessions,
	requireAttribution bool,
) (bool, error) {
	ref := attempt.Reference
	observation := r.manager.persistence.sessions.ownedFate(ctx, attempt)
	if observation.fate == sessionEnded {
		return true, r.terminalRuntimeFailure(service, ref, observation)
	}
	if !r.manager.now().Before(deadline) || !time.Now().Before(wallDeadline) {
		reason := fmt.Sprintf("%s did not accept before its original readiness deadline", portList(ports))
		return true, r.runtimeReadinessFailure(ctx, ref, service, reason)
	}
	if observation.fate != sessionLive {
		return false, nil
	}
	ready, fatal := r.manager.probeReadyOnce(ctx, service, ref.ID, ports, numPorts, attr, requireAttribution)
	if fatal != nil {
		return true, r.runtimeReadinessFailure(ctx, ref, service, fatal.Error())
	}
	return ready, nil
}

func (r *demandRoute) terminalRuntimeFailure(service meshserve.Service, ref session.Reservation, observation ownedObservation) error {
	if err := r.consumeRuntime(ref, observation); err != nil {
		return err
	}
	return r.manager.startFailure(r.manager.ctx, service, ref.ID, exitDescription(observation.code), false)
}

func (r *demandRoute) runtimeReadinessFailure(ctx context.Context, ref session.Reservation, service meshserve.Service, reason string) error {
	err := r.changeRuntime(func(record *storage.ServiceRuntime) error {
		if record.Attempt == nil || record.Attempt.Reference != ref {
			return fmt.Errorf("daemon: stale readiness result")
		}
		oweRuntimeStop(record, causeReadiness)
		return nil
	}, nil)
	if err != nil {
		return err
	}
	stopCtx, cancel := context.WithTimeout(ctx, demandStopTimeout)
	stopErr := r.stopRuntime(stopCtx, causeReadiness)
	cancel()
	reason, ended := readinessCleanupReason(reason, stopErr)
	diagnostic := r.manager.startFailure(ctx, service, ref.ID, reason, false)
	return demandFailure{summary: reason, message: diagnostic.Error(), ended: ended}
}

func (r *demandRoute) consumeRuntime(ref session.Reservation, observation ownedObservation) error {
	return r.changeRuntime(func(record *storage.ServiceRuntime) error {
		if record.Attempt == nil {
			return nil
		}
		if record.Attempt.Reference != ref {
			return fmt.Errorf("daemon: stale terminal attempt")
		}
		consumeRuntimeObservation(record, observation, true, r.manager.now())
		return nil
	}, func() { r.mirrorRuntimeSchedule() })
}

func consumeRuntimeObservation(record *storage.ServiceRuntime, observation ownedObservation, failure bool, now time.Time) {
	if failure && record.Attempt.Launched.Demand.Kept() {
		scheduleRuntimeFailure(record, observation, now)
	}
	record.Phase, record.Attempt = storage.ServiceNone, nil
}

func scheduleRuntimeFailure(record *storage.ServiceRuntime, observation ownedObservation, now time.Time) {
	stable := record.Phase == storage.ServiceReady && !observation.exitedAt.IsZero() && !record.Attempt.ReadyAt.IsZero() && observation.exitedAt.Sub(record.Attempt.ReadyAt) >= keptStableRun
	if stable {
		record.Failures = 0
	}
	record.Failures = min(record.Failures+1, keptRestartSteps)
	origin := observation.exitedAt
	if origin.IsZero() || observation.interrupted {
		origin = now
	}
	record.RestartAt = origin.Add(keptRestartDelay(record.Failures))
}

func (r *demandRoute) mirrorRuntimeSchedule() {
	// Called while an acceptance owns the map, before admitting its successor.
	record := r.manager.persistence.records[r.runtimeName()]
	r.mu.Lock()
	r.restartFailures, r.restartAt = record.Failures, record.RestartAt
	r.mu.Unlock()
}

func (r *demandRoute) prepareRuntimeStop(cause demandCause) (*storage.ServiceAttempt, error) {
	var attempt *storage.ServiceAttempt
	err := r.changeRuntime(func(record *storage.ServiceRuntime) error {
		// The supervisor may have durably consumed the exit while the
		// idle timer was admitting this stop.
		if record.Attempt == nil {
			return nil
		}
		oweRuntimeStop(record, cause)
		attempt = record.Attempt
		return nil
	}, nil)
	return attempt, err
}

func (r *demandRoute) stopRuntime(ctx context.Context, cause demandCause) error {
	attempt, err := r.prepareRuntimeStop(cause)
	if err != nil || attempt == nil {
		return err
	}
	if err := r.manager.persistence.sessions.stopOwned(ctx, attempt); err != nil {
		return err
	}
	return r.changeRuntime(func(record *storage.ServiceRuntime) error {
		if record.Attempt == nil {
			return nil
		}
		if record.Attempt.Reference != attempt.Reference || record.Attempt.StopToken != attempt.StopToken {
			return fmt.Errorf("daemon: stale managed stop result")
		}
		if record.Attempt.Launched.Demand.Kept() && (record.Attempt.StopCause == string(causeFailedStart) || record.Attempt.StopCause == string(causeReadiness)) {
			record.Failures = min(record.Failures+1, keptRestartSteps)
			record.RestartAt = r.manager.now().Add(keptRestartDelay(record.Failures))
		}
		record.Phase, record.Attempt = storage.ServiceNone, nil
		return nil
	}, r.mirrorRuntimeSchedule)
}

func (r *demandRoute) runtimeFailedAdmission() {
	_ = r.changeRuntime(func(record *storage.ServiceRuntime) error {
		if record.Attempt != nil {
			return nil
		}
		r.mu.Lock()
		kept := r.service.Demand.Kept()
		r.mu.Unlock()
		if kept {
			record.Failures = min(record.Failures+1, keptRestartSteps)
			record.RestartAt = r.manager.now().Add(keptRestartDelay(record.Failures))
		}
		return nil
	}, r.mirrorRuntimeSchedule)
}

func (r *demandRoute) adoptRuntime(ctx context.Context, transition *demandTransition) {
	defer close(transition.done)
	record, exists := r.runtimeRecord()
	if !exists {
		r.discoverRuntime(ctx, transition)
		return
	}
	observation := ownedObservation{}
	if record.Attempt != nil {
		observation = r.manager.persistence.sessions.ownedFate(ctx, record.Attempt)
	}
	if record.Attempt != nil && observation.fate == sessionUnknown && r.manager.persistence.sessions.neverLaunched(record.Attempt) {
		r.markUnlaunched(record.Attempt.Reference)
		observation = ownedObservation{fate: sessionEnded}
	}
	r.restoreObservedRuntime(transition, record, observation)
}

func (r *demandRoute) runtimeAbsent() {
	r.mu.Lock()
	r.pending = nil
	r.owned, r.state = ownsNothing, protocol.DemandStopped
	r.finishStopWithoutWorkerLocked()
	r.continueLocked()
	r.unlock()
}

func (r *demandRoute) discoverRuntime(parent context.Context, transition *demandTransition) {
	label := r.definition().Label()
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	candidate, found, err := r.manager.sessions.findLabelled(ctx, label)
	if err == nil && found {
		err = fmt.Errorf("session %s may run this route; its complete launched environment is unknown", candidate.ID)
	}
	intent, acceptErr := r.manager.beginAcceptance(parent, false)
	if acceptErr != nil {
		r.runtimeAdoptionUnknown(transition, acceptErr)
		return
	}
	defer r.manager.endAcceptance(intent, false)
	if !r.currentRuntimeAdoption(transition) {
		transition.err = fmt.Errorf("daemon: stale discovery result")
		return
	}
	if _, exists := r.runtimeRecord(); exists || r.definition().Label() != label {
		err = fmt.Errorf("daemon: service ownership changed during discovery")
	}
	if err != nil {
		r.runtimeAdoptionUnknown(transition, err)
		return
	}
	r.runtimeAbsent()
}

func (r *demandRoute) currentRuntimeAdoption(transition *demandTransition) bool {
	if !r.manager.currentRuntimeRoute(r) {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pending == transition
}

func (r *demandRoute) runtimeAdoptionUnknown(transition *demandTransition, err error) {
	transition.err = err
	r.mu.Lock()
	defer r.unlock()
	if r.pending != transition {
		return
	}
	r.pending = nil
	r.markAdoptionUnknownLocked(r.service.Label(), err)
}

func (r *demandRoute) restoreObservedRuntime(transition *demandTransition, observed storage.ServiceRuntime, observation ownedObservation) {
	var current storage.ServiceRuntime
	err := r.changeRuntime(func(record *storage.ServiceRuntime) error {
		if !r.currentRuntimeAdoption(transition) || !sameRuntimeAttempt(record.Attempt, observed.Attempt) {
			return fmt.Errorf("daemon: stale adoption result")
		}
		if record.Attempt != nil && observation.fate == sessionLive {
			record.Attempt.Process = observation.process
		}
		if record.Attempt != nil && observation.fate == sessionEnded {
			consumeRuntimeObservation(record, observation, record.Phase != storage.ServiceCleanup, r.manager.now())
		}
		current = cloneRuntime(*record)
		return nil
	}, func() { r.applyRuntimeObservation(transition, current, observation) })
	if err != nil {
		r.runtimeAdoptionUnknown(transition, err)
	}
}

func sameRuntimeAttempt(a, b *storage.ServiceAttempt) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Reference == b.Reference
}

func (r *demandRoute) applyRuntimeObservation(transition *demandTransition, record storage.ServiceRuntime, observation ownedObservation) {
	if !r.currentRuntimeAdoption(transition) {
		return
	}
	if record.Attempt == nil {
		r.mirrorRuntimeSchedule()
		r.runtimeAbsent()
		return
	}
	if observation.fate == sessionUnknown {
		r.runtimeAdoptionUnknown(transition, fmt.Errorf("session %s exact instance is unresolved", record.Attempt.Reference.ID))
		return
	}
	r.applyLiveRuntime(record)
}

func (r *demandRoute) applyLiveRuntime(record storage.ServiceRuntime) {
	a := record.Attempt
	r.mu.Lock()
	r.pending = nil
	r.sessionID = a.Reference.ID
	r.restartFailures, r.restartAt = record.Failures, record.RestartAt
	changed := !sameLaunch(r.service.Demand, a.Launched.Demand) || r.service.Label() != a.Launched.Label()
	if r.removed || changed || r.restart || r.stopRequested || record.Phase == storage.ServiceCleanup {
		r.owned, r.state = ownsUncertain, protocol.DemandStopping
		r.stopCause, r.retryAt = demandCause(a.StopCause), time.Time{}
		if r.stopCause == "" {
			r.stopCause = adoptedStopCause(r.removed, r.stopRequested)
		}
		r.beginStopLocked(r.stopCause)
		r.unlock()
		return
	}
	if record.Phase == storage.ServiceReady {
		r.owned, r.state = ownsLive, protocol.DemandRunning
		r.readyAt, r.readyID = a.ReadyAt, a.Reference.ID
		r.armIdleLocked()
		route := r.service.Route()
		r.unlock()
		r.manager.logEvent("route %s: adopted session %s from an earlier daemon", route, a.Reference.ID)
		return
	}
	transition := &demandTransition{starting: true, done: make(chan struct{})}
	r.pending, r.state = transition, protocol.DemandStarting
	r.manager.goroutines.Go(func() {
		err := r.awaitRuntimeReady(a.Launched, a.Reference)
		if err == nil {
			err = r.runtimePhase(a.Reference, storage.ServiceReady, a.Process)
		}
		r.finishStart(transition, a.Reference.ID, err, causeKeptStartup)
	})
	r.unlock()
}

func (m *demandManager) syncRuntimeBindings(services []meshserve.Service) {
	p := m.persistence
	if p == nil {
		return
	}
	p.mu.Lock()
	intent := p.pending
	active := intent != nil && intent.definition && !intent.finished
	p.mu.Unlock()
	if !active {
		return
	}
	wanted := make(map[string]meshserve.Service)
	for _, service := range services {
		wanted[service.Name] = service
	}
	for name, record := range p.records {
		if _, isApp := meshserve.ParseAppRouteName(name); isApp {
			continue
		}
		service, exists := wanted[name]
		var definition *meshserve.Service
		if exists {
			definition = &service
		}
		next := runtimeBinding(record, definition)
		if next == nil {
			continue
		}
		intent.before, intent.next, intent.apply = &record, next, nil
		if err := m.persistIntent(m.ctx, intent); err != nil {
			return
		}
	}

	intent.before, intent.next = nil, nil
}

func runtimeBinding(record storage.ServiceRuntime, definition *meshserve.Service) *storage.ServiceRuntime {
	if sameRuntimeDefinition(record.Definition, definition) {
		return nil
	}
	next := cloneRuntime(record)
	next.Definition = definition
	if definition != nil {
		copied := cloneRuntimeDefinition(*definition)
		next.Definition = &copied
	}
	if record.Definition != nil && definition != nil && operationalChange(*record.Definition, *definition) {
		next.Failures, next.Restarts, next.RestartAt = 0, 0, time.Time{}
	}
	if definition == nil {
		oweRuntimeStop(&next, causeRemoved)
	}
	next.Version++
	return &next
}

func sameRuntimeDefinition(a, b *meshserve.Service) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

func (m *demandManager) restoreRetiringRuntime() {
	p := m.persistence
	if p == nil {
		return
	}
	for name, record := range p.records {
		if _, isApp := meshserve.ParseAppRouteName(name); isApp {
			continue
		}
		if m.routes[name] != nil || m.retiring[name] != nil {
			continue
		}
		service := meshserve.Service{Name: name}
		if record.Attempt != nil {
			service = record.Attempt.Launched
		}
		m.retiring[name] = newDemandRoute(m, service, true)
	}
}

func (r *demandRoute) initRuntime() {
	if r.manager.persistence == nil {
		r.adopt(r.manager.ctx)
		return
	}
	record, exists := r.runtimeRecord()
	r.mu.Lock()
	if exists {
		r.restartFailures, r.restartAt = record.Failures, record.RestartAt
		if record.RestartAt.After(r.manager.now().Add(keptRestartMax)) {
			r.restartAt = r.manager.now().Add(keptRestartMax)
		}
	}
	transition := &demandTransition{adopting: true, done: make(chan struct{})}
	r.pending, r.owned = transition, ownsUnknown
	r.unlock()
	r.manager.goroutines.Go(func() { r.adoptRuntime(r.manager.ctx, transition) })
}

func (m *demandManager) deleteRuntimeRoute(r *demandRoute) {
	if m.persistence == nil {
		return
	}
	m.goroutines.Go(func() { m.deleteRuntime(r) })
}

func (m *demandManager) deleteRuntime(r *demandRoute) {
	intent, err := m.beginAcceptance(m.ctx, false)
	if err != nil {
		return
	}
	m.mu.Lock()
	removable := m.retiring[r.runtimeName()] == r && m.routes[r.runtimeName()] == nil
	m.mu.Unlock()
	record, exists := m.persistence.records[r.runtimeName()]
	if !removable || !exists || record.Attempt != nil {
		m.endAcceptance(intent, false)
		return
	}
	intent.before = &record
	intent.apply = func() {
		m.mu.Lock()
		if m.retiring[r.runtimeName()] == r {
			delete(m.retiring, r.runtimeName())
		}
		m.mu.Unlock()
	}
	_ = m.persistIntent(m.ctx, intent)
}

func (r *demandRoute) checkRuntimeSession() {
	record, exists := r.runtimeRecord()
	if !exists || record.Phase != storage.ServiceReady {
		return
	}
	r.mu.Lock()
	running := r.pending == nil && r.owned == ownsLive
	r.mu.Unlock()
	if !running {
		return
	}
	observation := r.manager.persistence.sessions.ownedFate(r.manager.ctx, record.Attempt)
	if observation.fate != sessionEnded {
		return
	}
	ref := record.Attempt.Reference
	_ = r.changeRuntime(func(current *storage.ServiceRuntime) error {
		if current.Phase != storage.ServiceReady || current.Attempt.Reference != ref {
			return fmt.Errorf("daemon: stale ready session %s", ref.ID)
		}
		consumeRuntimeObservation(current, observation, true, r.manager.now())
		return nil
	}, func() { r.finishRuntimeExit(ref.ID, observation) })
}

func (r *demandRoute) finishRuntimeExit(id string, observation ownedObservation) {
	r.mirrorRuntimeSchedule()
	r.mu.Lock()
	if r.sessionID != id || r.pending != nil {
		r.mu.Unlock()
		return
	}

	r.cancelIdleLocked()
	r.owned, r.state = ownsNothing, protocol.DemandFailed
	r.readyID = ""
	r.failure = exitDescription(observation.code)
	if observation.interrupted && !r.service.Demand.Kept() {
		r.state, r.failure = protocol.DemandStopped, ""
	}
	route := r.service.Route()
	next := "the next connection through Mesh starts it again"
	if r.service.Demand.Kept() {
		next = "restarting in " + keptRestartDelay(r.restartFailures).String()
	}
	r.unlock()
	r.manager.logEvent("route %s: session %s ended (%s); %s", route, id, exitDescription(observation.code), next)
}
