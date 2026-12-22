// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

// Package controller coordinates durable desired state with one direct driver.
package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"sync"
	"time"

	"latere.ai/x/pkg/ulid"

	"latere.ai/x/cella/autosize"
	"latere.ai/x/cella/egress"
	"latere.ai/x/cella/manifest"
	v1 "latere.ai/x/cella/manifest/v1"
	driver "latere.ai/x/cella/runtime"
)

// The phases the controller writes that no driver reports, from the machine of
// design 005. Lost is a desired sandbox with no observed counterpart, and
// Recovering is one being recreated from its desired state.
const (
	PhaseFailed     = v1.SandboxFailed
	PhaseDeleting   = v1.SandboxDeleting
	PhaseLost       = v1.SandboxLost
	PhaseRecovering = v1.SandboxRecovering
	// PhaseQueued is a sandbox a queued environment holds until it fits. No
	// driver holds it (spec 057).
	PhaseQueued = v1.SandboxQueued
	// PhaseStarting is a sandbox the runtime has taken and not yet reported
	// ready. A driver reports it; the controller writes it after a start
	// whose read did not yet show the start (spec 080).
	PhaseStarting = v1.SandboxStarting
	// PhaseStopping is a sandbox whose workload the runtime is ending. A
	// driver reports it.
	PhaseStopping = v1.SandboxStopping
)

var (
	ErrNotFound  = errors.New("sandbox not found")
	ErrNameTaken = errors.New("sandbox name is already in use")
	ErrQuota     = errors.New("sandbox count limit reached")
	ErrPhase     = errors.New("sandbox phase does not allow this operation")
	// ErrVersionConflict is a conditional write whose row moved since it was
	// read. Design 008 answers it with 409 version_conflict.
	ErrVersionConflict = errors.New("the object changed since it was read")
	// ErrPreconditionFailed is a delete conditional on a version the object
	// no longer holds: it was written since the read the version came from,
	// so it is left as it is. Design 008 answers it with 412
	// precondition_failed.
	ErrPreconditionFailed = errors.New("the object's version is not the one the request named")
	// ErrNotWriter is a write refused because this process no longer holds
	// the writer lease (spec 076): another replica is the writer now, and the
	// caller's retry reaches it. Design 008 answers it with 503
	// control_plane_unavailable.
	ErrNotWriter = errors.New("this process is not the writer; another replica holds the writer lease")
)

type Options struct {
	DataDir     string
	Store       Store
	Driver      driver.Driver
	Environment string
	// Clock, Lease and Log are the reaper's collaborators of design 005.
	// Each is optional: the wall clock, the in-process lease and the
	// default logger are what one cellad runs on.
	Clock Clock
	Lease Lease
	Log   *slog.Logger
	// ReapInterval is how often the lifecycle rules run and TouchInterval
	// how often one sandbox's activity reaches the driver. Zero takes the
	// default; CELLA_REAP_INTERVAL and CELLA_TOUCH_INTERVAL set them.
	ReapInterval  time.Duration
	TouchInterval time.Duration
	// Lifecycle is the environment's default deadline set, applied to a
	// sandbox whose manifest sets no lifecycle field at all.
	Lifecycle driver.Lifecycle
	// LostGrace is how long a sandbox the driver no longer has is held as
	// Lost before it is deleted, where the store is not durable. Zero takes
	// the default; CELLA_LOST_GRACE sets it. Where the store is durable the
	// sandbox is recovered instead and no grace is counted.
	LostGrace time.Duration
	// RecoveryAttempts is how many times a lost sandbox is recreated before
	// it is Failed with reason RecoveryExhausted. Zero takes the default.
	RecoveryAttempts int
	// Egress is the environment's connected gateways. It is optional: with
	// none, a sandbox whose boundary needs a gateway is refused and one
	// that needs none is created with EgressEnforced false (spec 018).
	Egress Egress
	// Gateway is where sandboxes of this environment reach the gateway's
	// two doors, from CELLA_GATEWAY and CELLA_GATEWAY_REVERSE.
	Gateway GatewayAddresses
	// GatewayGrace is how long after Open a create, a spawn or an apply
	// whose boundary needs a gateway waits for one to connect while none
	// is, rather than being refused at once, and how long the scheduler
	// keeps a placed sandbox placed rather than failing it for the same
	// reason. A writer that has just been promoted holds no gateway until
	// the previous writer's gateways reconnect to it (spec 076). Zero waits
	// for none; cellad sets CELLA_EGRESS_ACK_TIMEOUT.
	GatewayGrace time.Duration
	// Events is design 009's emission seam, set only where the store keeps
	// no journal of its own. See the Events interface.
	Events Events
	// Tokens mints and revokes the identity every sandbox carries (spec
	// 006). It is optional: with none, no sandbox is given a token and no
	// driver projects one.
	Tokens Tokens
	// Retention forgets what the store keeps only for a window: finished
	// journal records and answered worker operations. The reaper's tick
	// runs it; nil prunes nothing.
	Retention Retention
	// Metrics is design 017's recorder. It is optional: with none the
	// controller counts nothing and behaves the same.
	Metrics Metrics
	// Pool is the environment's prewarmed set: how many entries to keep and
	// what shape they are (spec 020). Size zero runs no pool, which is
	// every environment until an operator asks for one. A size above zero
	// needs a driver that declares the Pool capability.
	Pool v1.PoolSpec
	// Capacity is the ceiling on sandboxes of this environment, which pool
	// entries count against. Zero is no ceiling.
	Capacity int
	// PoolInFlight is how many entries one refill tick prewarms and
	// PoolGrace how long an entry is left alone before the deletion rules
	// read it. Zero takes the defaults.
	PoolInFlight int
	PoolGrace    time.Duration
	// CapacityQuantities are the cpu, memory and disk the environment this
	// cellad drives declares beside Capacity's count, from CELLA_CAPACITY_*.
	// An empty triple with a zero count seeds the word auto: the ceiling is
	// the cluster's or the host's and this control plane does not read it.
	CapacityQuantities v1.Capacity
	// ScheduleInterval is how often the scheduler loop passes over the
	// queued environments when nothing wakes it; zero is the default.
	ScheduleInterval time.Duration
	// SchedulingMode is that environment's placement mode, from
	// CELLA_SCHEDULING_MODE. Empty takes direct.
	SchedulingMode string
	// MaxPreemptions is how many times one sandbox may be stopped to place
	// one of higher priority before it is no longer a victim, which bounds
	// how long a preemptible sandbox can be kept from running. Zero takes
	// DefaultMaxPreemptions and NoPreemptions makes no sandbox a victim;
	// CELLA_MAX_PREEMPTIONS sets it.
	MaxPreemptions int
	// NewDriver builds the driver of an environment a worker serves (spec
	// 021). It is optional: with none, a control plane serves the
	// environment it drives itself and refuses to apply another.
	NewDriver NewDriverFunc
	// ReleaseDriver ends what a deleted environment's driver held, which is
	// the streams its workers opened. It is optional and pairs with
	// NewDriver.
	ReleaseDriver func(obj v1.Environment)
	// Registrations reports the workers holding one environment's stream,
	// which is what the phase loop computes from. It is optional: with
	// none, no environment reports a worker.
	Registrations func(environment string) []Registration
	// EnvironmentOffline is how long an environment is held at its phase
	// with nothing answering before it is Offline. Zero takes the default;
	// CELLA_ENVIRONMENT_OFFLINE sets it.
	EnvironmentOffline time.Duration
	// AutosizeInterval is how often a running sandbox with a ceiling is read
	// for what it uses (spec 078). Zero takes autosize.DefaultInterval;
	// CELLA_AUTOSIZE_INTERVAL sets it.
	AutosizeInterval time.Duration
	// VolumeInterval is how often the volume loop passes over the volumes
	// being filled and deleted when nothing wakes it (spec 019). Zero takes
	// DefaultVolumeInterval.
	VolumeInterval time.Duration
}
type Controller struct {
	mu          sync.Mutex
	store       Store
	durable     Durable
	recovers    bool
	environment string
	// envMu guards the registry below: the environments this control plane
	// holds and the driver serving each. It is taken after the controller's
	// lock and never before it, so every call site reaches one lookup
	// whether it already holds the controller's lock or not.
	envMu         sync.RWMutex
	environments  map[string]v1.Environment
	drivers       map[string]driver.Driver
	objects       map[string]v1.Sandbox
	clock         Clock
	lease         Lease
	log           *slog.Logger
	reapInterval  time.Duration
	touchInterval time.Duration
	lifecycle     driver.Lifecycle
	touchMu       sync.Mutex
	touched       map[string]time.Time
	// The lost rule's own state, which lives in the process because the
	// grace it counts protects an intent that also lives in the process:
	// when the sandbox was first seen missing, how many recreations it has
	// had, and when the next one is due.
	lostGrace        time.Duration
	recoveryAttempts int
	lost             map[string]time.Time
	attempts         map[string]int
	retry            map[string]time.Time
	egress           Egress
	gateway          GatewayAddresses
	// gatewayGrace is Options.GatewayGrace and opened the instant Open
	// returned, which the grace counts from.
	gatewayGrace time.Duration
	opened       time.Time
	events       Events
	tokens       Tokens
	retention    Retention
	metrics      Metrics
	// secrets is the Secret kind's store, and secretObjects this process's
	// copy of the collection. Neither holds a value: what is here is what a
	// read returns, and a plaintext is read per compile through the seam.
	secrets       Secrets
	secretObjects map[string]v1.Secret
	// secretUses is the store's seam for status.lastUsedAt, where it has
	// one: a store without it serves every Secret and stamps no use.
	secretUses SecretUses
	// volumes is the Volume kind's store and volumeObjects this process's
	// copy of the collection (spec 019). filling is every volume the volume
	// loop has in its driver's hands with the controller's lock released,
	// fillWork waits for them, and volumeWake asks the loop for a pass now.
	volumes        Volumes
	volumeObjects  map[string]v1.Volume
	filling        map[string]struct{}
	fillWork       sync.WaitGroup
	volumeWake     chan struct{}
	volumeInterval time.Duration
	// spawner is the spawn ledger of design 022 and journaller the seam a
	// record with a payload of its own is appended through. Both are the
	// store's, taken where it has them: a store that counts no budget
	// creates no child.
	spawner    Spawner
	journaller Journaller
	// The environment's pool: its shape and size, the ceiling entries count
	// against, and the two bounds of the refill loop (spec 020).
	pool         v1.PoolSpec
	capacity     int
	poolInFlight int
	poolGrace    time.Duration
	// The scheduler loop's tick and the wake a released sandbox sends it
	// (spec 057), and how many times one sandbox may be preempted.
	scheduleInterval time.Duration
	wake             chan struct{}
	maxPreemptions   int
	// environmentStore is the Environment kind's store, taken where the
	// store has it; newDriver builds the driver of an environment a worker
	// serves, and registrations reports what its workers sent.
	environmentStore Environments
	newDriver        NewDriverFunc
	releaseDriver    func(v1.Environment)
	registrations    func(string) []Registration
	// offline is how long an environment is held at its phase with nothing
	// answering, and answered when each last answered. The instant lives in
	// the process because the window it bounds is this replica's own view of
	// a data plane.
	offline  time.Duration
	answerMu sync.Mutex
	answered map[string]time.Time
	// phaseMu holds one environment's status write at a time, so the loop's
	// tick and a registration that writes at once never interleave and an
	// older reading never lands after a newer one.
	phaseMu sync.Mutex
	// lifeMu guards closed, which Close sets before it closes the store, and
	// observing counts the environment status writes in flight. A status
	// write begun after Close is refused and one already running is waited
	// for, so nothing writes into the store or the data directory after the
	// controller closed them.
	lifeMu    sync.Mutex
	closed    bool
	observing sync.WaitGroup
	// realizing is every sandbox whose driver create the scheduler loop has
	// in flight with the controller's lock released. A start, a stop or a
	// re-minted identity for one of them is refused rather than crossing the
	// create; a delete is taken, and the settle removes what the create made
	// and then the row.
	realizing map[string]struct{}
	// origins is the context of the request whose create placed a sandbox,
	// kept until the loop realizes it. Its values are the caller's: the
	// records of the start name the caller and the request, as they did when
	// the request ran the create itself. A process that restarts has none,
	// and the start is the control plane's own act.
	origins map[string]context.Context
	// changed is closed and replaced at every write of a sandbox, so a caller
	// that holds a create's answer waits on the write that moves it rather
	// than reading it on a timer.
	changed chan struct{}
	// The sizing of spec 078. size is what is remembered between readings,
	// under its own lock: among it the sandboxes being restarted at a larger
	// size with the controller's lock released, which a start, a stop and
	// the deadline rules leave alone until the move settles and which every
	// read presents as starting. sizeWake carries the sandboxes a failed
	// command, a start or a read asked the loop to read, and sizeCtx and
	// sizeWork bound the work a reading leaves running behind it.
	autosizeInterval time.Duration
	// settleWait and settlePoll are resizeSettle and resizePoll, held here
	// so a test waits a few milliseconds for a verdict rather than seconds.
	settleWait, settlePoll time.Duration
	sizeMu                 sync.Mutex
	size                   sizer
	sizeWake               chan string
	sizeCtx                context.Context
	sizeStop               context.CancelFunc
	sizeWork               sync.WaitGroup
}

// Open restores desired state from an operator-supplied store, or the provisional
// single-process local file store when DataDir is set. Store is the seam for
// the transactional memory and Postgres adapters specified by design 010.
func Open(ctx context.Context, o Options) (*Controller, error) {
	if o.Driver == nil || o.Environment == "" || (o.Store == nil && o.DataDir == "") {
		return nil, errors.New("controller requires a driver, store or data directory, and environment")
	}
	store := o.Store
	var err error
	if store == nil {
		store, err = OpenFileStore(o.DataDir)
		if err != nil {
			return nil, err
		}
	}
	objects, err := store.Load()
	if err == nil {
		for id, obj := range objects {
			// The environment is not compared to this process's own: one
			// control plane holds every environment it serves and routes
			// each sandbox to the driver of its own. An environment the
			// registry does not hold is ErrNoEnvironment at the act that
			// reaches for its driver, not a snapshot this process refuses
			// to open (spec 021).
			if id == "" || obj.Status.ID != id || obj.Status.Owner == "" || obj.Spec.Environment == "" {
				err = errors.New("invalid controller snapshot object")
				break
			}
		}
	}
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	if objects == nil {
		objects = map[string]v1.Sandbox{}
	}
	c := &Controller{
		store: store, environment: o.Environment, objects: objects,
		environments: map[string]v1.Environment{},
		drivers:      map[string]driver.Driver{o.Environment: o.Driver},
		clock:        o.Clock, lease: o.Lease, log: logger(o.Log),
		reapInterval: o.ReapInterval, touchInterval: o.TouchInterval,
		lifecycle: o.Lifecycle, touched: map[string]time.Time{},
		lostGrace: o.LostGrace, recoveryAttempts: o.RecoveryAttempts,
		lost: map[string]time.Time{}, attempts: map[string]int{}, retry: map[string]time.Time{},
		egress: o.Egress, gateway: o.Gateway, gatewayGrace: o.GatewayGrace,
		events: o.Events, tokens: o.Tokens, retention: o.Retention, metrics: cmp.Or(o.Metrics, Metrics(nopMetrics{})),
		secretObjects: map[string]v1.Secret{},
		volumeObjects: map[string]v1.Volume{}, filling: map[string]struct{}{},
		volumeWake: make(chan struct{}, 1), volumeInterval: cmp.Or(o.VolumeInterval, DefaultVolumeInterval),
		pool: o.Pool, capacity: o.Capacity,
		poolInFlight: o.PoolInFlight, poolGrace: o.PoolGrace,
		scheduleInterval: cmp.Or(o.ScheduleInterval, DefaultScheduleInterval), wake: make(chan struct{}, 1), maxPreemptions: cmp.Or(o.MaxPreemptions, DefaultMaxPreemptions),
		newDriver: o.NewDriver, releaseDriver: o.ReleaseDriver, registrations: o.Registrations,
		offline: o.EnvironmentOffline, answered: map[string]time.Time{},
		realizing: map[string]struct{}{}, changed: make(chan struct{}), origins: map[string]context.Context{},
		autosizeInterval: cmp.Or(o.AutosizeInterval, autosize.DefaultInterval),
		settleWait:       resizeSettle, settlePoll: resizePoll,
		size: newSizer(), sizeWake: make(chan string, sizeWakes),
	}
	// The work a reading leaves behind it, a wait for a verdict or a move,
	// runs on a context of the controller's own: it outlives the request or
	// the tick that began it and ends when the controller closes.
	c.sizeCtx, c.sizeStop = context.WithCancel(context.WithoutCancel(ctx))
	for _, obj := range objects {
		c.watch(obj)
	}
	// A store of design 010 takes one conditional write per object and
	// carries the journal; one that is also durable is what lets the lost
	// rule recover a sandbox rather than reap it.
	if d, ok := store.(Durable); ok {
		c.durable = d
		c.recovers = d.Durable()
	}
	// A store that counts the spawn budget is what makes a sandbox able to
	// create one; one that does not serves every other act.
	if sp, ok := store.(Spawner); ok {
		c.spawner = sp
	}
	if j, ok := store.(Journaller); ok {
		c.journaller = j
	}
	// A store that holds the Secret kind is what makes /v1/secrets and
	// substitution possible; one that does not serves everything else.
	if s, ok := store.(Secrets); ok {
		c.secrets = s
		c.secretUses, _ = store.(SecretUses)
		if c.secretObjects, err = s.LoadSecrets(); err != nil {
			_ = store.Close()
			return nil, err
		}
		if c.secretObjects == nil {
			c.secretObjects = map[string]v1.Secret{}
		}
	}
	// A store that holds the Volume kind is what makes /v1/volumes and a
	// sandbox's mounts possible; one that does not serves everything else.
	if v, ok := store.(Volumes); ok {
		c.volumes = v
		if c.volumeObjects, err = v.LoadVolumes(); err != nil {
			_ = store.Close()
			return nil, err
		}
		if c.volumeObjects == nil {
			c.volumeObjects = map[string]v1.Volume{}
		}
	}
	if c.clock == nil {
		c.clock = wallClock{}
	}
	if c.lease == nil {
		c.lease = LocalLease{}
	}
	if c.reapInterval <= 0 {
		c.reapInterval = DefaultReapInterval
	}
	if c.touchInterval <= 0 {
		c.touchInterval = DefaultTouchInterval
	}
	if c.lostGrace <= 0 {
		c.lostGrace = DefaultLostGrace
	}
	if c.recoveryAttempts <= 0 {
		c.recoveryAttempts = DefaultRecoveryAttempts
	}
	if c.poolInFlight <= 0 {
		c.poolInFlight = DefaultPoolInFlight
	}
	if c.poolGrace <= 0 {
		c.poolGrace = DefaultPoolGrace
	}
	if c.offline <= 0 {
		c.offline = DefaultEnvironmentOffline
	}
	// A store that holds the Environment kind is what makes an environment
	// desired state; one that does not serves the environment this cellad
	// drives itself and refuses to apply another.
	if e, ok := store.(Environments); ok {
		c.environmentStore = e
	}
	if err := c.openEnvironments(ctx, o); err != nil {
		c.sizeStop()
		_ = store.Close()
		return nil, err
	}
	// A pool on a driver that cannot hold one is a deployment that would
	// never accelerate a create and never say why, so it is refused here
	// rather than logged once a tick.
	if c.pool.Size > 0 && !o.Driver.Capabilities().Pool {
		c.sizeStop()
		_ = store.Close()
		return nil, fmt.Errorf("the %s driver declares no Pool capability, so this environment keeps no prewarmed entries", o.Driver.Name())
	}
	c.opened = time.Now()
	return c, nil
}

// Recovers reports what a sandbox the data plane lost gets: recreation from
// desired state, or the grace and then a delete. The start-up log says it, and
// design 001's State section is why it is said out loud.
func (c *Controller) Recovers() bool      { return c.recovers }
func (c *Controller) Environment() string { return c.environment }

// Close refuses environment status writes from here on and waits for those
// in flight, ends the work sizing left running and waits for it, and closes
// the store. The wait comes before the lock, because that work takes the lock to
// write what it found.
func (c *Controller) Close() error {
	c.lifeMu.Lock()
	c.closed = true
	c.lifeMu.Unlock()
	c.observing.Wait()
	c.stopSizing()
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.store.Close()
}

// persist records one object and the mutation that produced it: one
// conditional write and one journal row where the store is a Durable, the
// whole snapshot where it is not. A write that fails leaves the controller's
// map as it was, so what this process holds and what the store holds do not
// disagree.
func (c *Controller) persist(ctx context.Context, obj v1.Sandbox, mutation string) error {
	id := obj.Status.ID
	previous, held := c.objects[id]
	if err := checkMove(SandboxLifecycle, id, previous.Status.Phase, held, obj.Status.Phase); err != nil {
		return err
	}
	c.objects[id] = clone(obj)
	var err error
	if c.durable != nil {
		err = c.durable.Write(ctx, clone(obj), mutation)
	} else {
		err = c.store.Save(c.objects)
	}
	if err != nil {
		if held {
			c.objects[id] = previous
		} else {
			delete(c.objects, id)
		}
		return err
	}
	// A durable store journaled the record inside the write above. A
	// snapshot store has no journal, so the emitter takes the act here.
	if c.durable == nil {
		c.emit(ctx, mutation, clone(obj))
	}
	if held && releases(previous, &obj) {
		c.wakeScheduler()
	}
	c.watch(obj)
	// A sandbox that just started is a new workload instance. Its count of
	// kills for memory is read now, so a kill in its first interval is a
	// rise over a baseline and not the baseline itself (spec 078).
	if (mutation == MutationStarted || mutation == MutationRecovered) && obj.Spec.Resources.Max.Memory != "" {
		c.wakeSizing(id)
	}
	c.notify()
	return nil
}

// notify tells every caller waiting on Changed that a sandbox was written. It
// runs under the controller's lock.
func (c *Controller) notify() {
	close(c.changed)
	c.changed = make(chan struct{})
}

// Changed returns a channel closed at the next write of any sandbox. A caller
// takes it before it reads the object it waits on, so a write between the two
// is not missed.
func (c *Controller) Changed() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.changed
}

// forget drops one object and records the mutation that ended it.
func (c *Controller) forget(ctx context.Context, id, mutation string) error {
	previous, held := c.objects[id]
	delete(c.objects, id)
	var err error
	if c.durable != nil {
		err = c.durable.Remove(ctx, id, mutation)
	} else {
		err = c.store.Save(c.objects)
	}
	if err != nil {
		if held {
			c.objects[id] = previous
		}
		return err
	}
	delete(c.origins, id)
	c.unwatch(id)
	if c.durable == nil {
		c.emit(ctx, mutation, previous)
	}
	if held && releases(previous, nil) {
		c.wakeScheduler()
	}
	c.notify()
	return nil
}

// Create writes one sandbox's desired state and answers with it, which is
// steps 1 and 2 of design 005's create order: the owner's name and count, the
// placement, and the write. A sandbox placed now answers Pending, and the
// scheduler loop runs steps 3 onward for it, the boundary, the identity, the
// driver's create and the first read, so the answer does not wait for a
// substrate that provisions and attaches storage before a workload starts.
// A queued one answers Queued and a direct environment that cannot fit it
// answers Failed NoCapacity, as before.
//
// Where the environment keeps a pool and one of its entries can carry this
// manifest, the create adopts it on this call and answers after the
// adoption: every step of design 005's order is the same act on the same id,
// and only the driver call at the end differs ([[020-scheduling-and-sets]]).
// An entry another adopter took between the match and the adoption leaves
// nothing behind, and the create takes the slow path under an id of its own,
// which it can only do before the caller has read one.
func (c *Controller) Create(ctx context.Context, obj v1.Sandbox, owner string, max int) (v1.Sandbox, error) {
	c.awaitGateway(ctx, obj)
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.create(ctx, obj, owner, max, nil)
}

// create is the body of one create under the controller's lock, with the
// spawning parent where the actor was a workload and nil where it was a
// subject. Spawn is its other caller.
func (c *Controller) create(ctx context.Context, obj v1.Sandbox, owner string, max int, parent *v1.Sandbox) (v1.Sandbox, error) {
	if owner == "" {
		return obj, errors.New("sandbox owner is required")
	}
	// The resolver's warnings say what this environment could not honor. They
	// are the caller's answer and outlive the status the controller writes.
	warnings := slices.Clone(obj.Status.Warnings)
	lifecycle, err := c.lifecycleFor(obj)
	if err != nil {
		return obj, err
	}
	started := c.clock.Now()
	environment := cmp.Or(obj.Spec.Environment, c.environment)
	if parent != nil {
		// A child runs where its parent runs. Boundary rule 8 of design 022
		// is read through the environment as well: a sandbox cannot place
		// its children anywhere its own boundary was not decided against.
		environment = parent.Status.Environment
		obj.Spec.Environment = environment
	}
	// An environment below Ready takes no sandbox and keeps the ones it
	// holds, which is the gate of spec 021's phase table.
	if err := c.admits(environment); err != nil {
		return obj, err
	}
	// Whether a gateway is connected is known now, so a boundary that needs
	// one while none is connected is refused on the request, with nothing
	// written, rather than failed once the create has answered.
	if environment := c.sandboxEnvironment(obj); c.needsGatewayOn(environment, obj.Spec) && !c.gatewayHolds(environment) {
		return obj, ErrNoGateway
	}
	pool, _ := c.poolOf(environment)
	entries := c.poolEntries(ctx, environment)
	entry := c.matchEntry(pool, entries, obj)
	// A sandbox's place in its tree is create-time identity: the driver
	// stamps the mesh and the parent on objects it cannot rewrite, and an
	// adoption writes only the half of a sandbox a mutation may reach. A
	// spawn and a mesh root therefore take the slow path, so an adopted
	// member is never a member the substrate does not know about.
	if parent != nil || obj.Spec.Mesh.Enabled {
		entry = nil
	}
	// A pool entry was made with no volume mounted, and a container's
	// mounts are fixed when it is made, so a sandbox that mounts one takes
	// the slow path as well.
	if len(obj.Spec.Volumes) > 0 {
		entry = nil
	}
	// A pool entry is taken only by a create placed at once: one that would
	// wait behind others in its queue does not pass them by adopting.
	if c.waiting(environment, obj.Spec.Scheduling.Queue) > 0 {
		entry = nil
	}
	out, err := c.createLocked(ctx, obj, owner, max, warnings, lifecycle, entries, entry, parent)
	if entry != nil && err != nil && adoptionLost(err) {
		c.log.InfoContext(ctx, "the pool entry could not be adopted; this create takes the slow path",
			"entry", entry.ID, "err", err)
		remaining := without(entries, entry.ID)
		entry = nil
		out, err = c.createLocked(ctx, obj, owner, max, warnings, lifecycle, remaining, nil, parent)
	}
	// The pool is counted once the outcome is known. A create refused before
	// step 1 of the create order, for its owner's count, a name already
	// taken or a spent spawn budget, asked nothing of the pool or of a
	// driver, so it is neither an adoption nor a miss and has no duration;
	// one whose adoption was lost took the slow path and is a miss.
	if refused(err) {
		return out, err
	}
	c.countAdoption(pool, entry)
	c.observeCreate(out, poolResult(entry), started)
	return out, err
}

// refused reports whether a create ended before step 1 of the create order
// wrote anything: the owner's count, a name already taken, a spawn budget
// already spent, or a boundary no connected gateway can hold.
func refused(err error) bool {
	return errors.Is(err, ErrQuota) || errors.Is(err, ErrNameTaken) || errors.Is(err, ErrBudgetExhausted) ||
		errors.Is(err, ErrNoGateway) || errors.Is(err, ErrVolumeBusy)
}

// holdsSlot reports whether a sandbox in this phase takes a slot of its
// owner's count ceiling: every phase that runs, or that reaches running with
// no start anyone asks for, which is the scheduler placing a queued sandbox
// and the reaper recovering a lost one (spec 080). A stopped sandbox and a
// failed one run nothing and go back to running only through Start, or an
// Update that gives one killed for memory room, which count them then; a
// deleting one is on its way out. A phase
// this list does not name takes a slot, so a driver's phase the controller
// does not know errs toward refusing. It is not holdsCompute, which asks what
// the environment's resources hold now.
func holdsSlot(phase v1.SandboxPhase) bool {
	switch phase {
	case driver.Stopped, PhaseFailed, PhaseDeleting:
		return false
	case driver.Pending, PhaseQueued, PhaseStarting, driver.Running, PhaseStopping, PhaseLost, PhaseRecovering:
		return true
	}
	return true
}

// countLocked is how many of the owner's sandboxes take a slot of the count
// ceiling, leaving out the one id names. It reads the phase this control
// plane last wrote: a transition the runtime made on its own, a main process
// that exited, is written by the reaper's next pass, so for that long the count
// can hold a slot that no longer runs, and it never misses one that does. It runs
// under the controller's lock, which is what makes the count and the write
// that follows it one act.
func (c *Controller) countLocked(owner, except string) int {
	count := 0
	for id, v := range c.objects {
		if id != except && v.Status.Owner == owner && holdsSlot(v.Status.Phase) {
			count++
		}
	}
	return count
}

// observeCreate records one create's duration where the driver was asked for
// the sandbox. One that was queued, placed for the loop, or refused for
// capacity asked no driver; the loop records it when it realizes it.
func (c *Controller) observeCreate(out v1.Sandbox, pool string, started time.Time) {
	if out.Status.Phase == PhaseQueued || out.Status.Reason == ReasonNoCapacity || placed(out) {
		return
	}
	c.metrics.SandboxCreated(pool, c.clock.Now().Sub(started))
}

// countAdoption records what the pool did for this create. An environment
// that keeps no pool is not a miss: there was nothing to hit.
func (c *Controller) countAdoption(pool v1.PoolSpec, entry *driver.State) {
	switch {
	case entry != nil:
		c.metrics.PoolAdoption(MetricAdopted)
	case pool.Size > 0:
		c.metrics.PoolAdoption(MetricMiss)
	}
}

// poolResult is the create's own label: what the driver was asked for.
func poolResult(entry *driver.State) string {
	if entry != nil {
		return PoolHit
	}
	return PoolMiss
}

// createLocked is design 005's create order over one placement: an entry to
// adopt, or nothing and a driver create. It runs under the controller's lock
// and is called at most twice per create, the second time with no entry.
func (c *Controller) createLocked(ctx context.Context, obj v1.Sandbox, owner string, max int,
	warnings []string, lifecycle driver.Lifecycle, entries []driver.State, entry *driver.State,
	parent *v1.Sandbox,
) (v1.Sandbox, error) {
	// An adopted sandbox takes the entry's id. The id is the object's name
	// on a container driver, which cannot be renamed, so carrying it forward
	// is what makes the boundary's principal, the token's subject and the
	// driver's stamped identity name one thing.
	// The environment the manifest names is where this sandbox is placed,
	// and the driver serving it is what every step below calls. A manifest
	// that named none is on the environment cellad drives itself.
	environment := cmp.Or(obj.Spec.Environment, c.environment)
	d, err := c.driverFor(environment)
	if err != nil {
		return obj, err
	}
	var id string
	if entry != nil {
		id = entry.ID
	} else {
		id = newID()
	}
	if obj.Metadata.Name == "" {
		obj.Metadata.Name = "sandbox-" + id[len(id)-10:]
	}
	for _, v := range c.objects {
		if v.Status.Owner == owner && v.Metadata.Name == obj.Metadata.Name {
			return obj, ErrNameTaken
		}
	}
	// A new sandbox runs once it is placed, so a create takes a slot of the
	// owner's count (spec 080).
	if count := c.countLocked(owner, ""); max > 0 && count >= max {
		return obj, fmt.Errorf("%w: the owner runs %d sandboxes of a ceiling of %d", ErrQuota, count, max)
	}
	// Step 2 of the create order. An adoption always fits: it turns one
	// entry into one sandbox and moves nothing. A real create may not, and
	// where entries hold what it needs the oldest give it up.
	placement := placeNow
	if entry == nil {
		if placement, err = c.place(ctx, environment, obj, entries); err != nil {
			return obj, err
		}
	}
	now := time.Now().UTC()
	obj.Spec.Environment = environment
	obj.Status = v1.SandboxStatus{ID: id, Owner: owner, Environment: environment, Driver: d.Name(), Isolation: d.Isolation(), Phase: driver.Pending, CreatedAt: now, Warnings: warnings}
	if placement == placeQueued {
		obj.Status.Phase = PhaseQueued
		obj.Status.Conditions = setCondition(obj.Status.Conditions, waitingCondition(v1.ReasonQueued, now))
	}
	// The mounts are bound before the row is written, under this lock,
	// which is the authoritative attach of spec 019: a single volume another
	// sandbox holds is refused here with nothing written.
	if err := c.bindVolumesLocked(&obj); err != nil {
		return obj, err
	}
	// The tree position is written before the object is: a child's parent,
	// root and mesh are what the debit, the boundary and the driver all read.
	spawnStatus(&obj, parent)
	// The debit is inside the write, so two spawns racing for one remaining
	// unit yield one child and one refusal.
	if err := c.debit(ctx, obj, parent); err != nil {
		return obj, err
	}
	switch placement {
	case placeQueued:
		// A queued sandbox stops here and resumes at step 3 when the loop
		// places it. The loop is woken rather than left to its tick, so a
		// head that preemption can place is placed now.
		c.wakeScheduler()
		return c.positioned(export(obj)), nil
	case placeNoCapacity:
		// A direct environment starts a sandbox now or fails it. Nothing
		// past step 1 ran, so the failure is the whole of the undo.
		obj.Status.Phase = PhaseFailed
		obj.Status.Reason = ReasonNoCapacity
		obj.Status.Conditions = setCondition(obj.Status.Conditions, waitingCondition(v1.ReasonNoCapacity, now))
		return export(obj), errors.Join(c.persist(ctx, obj, MutationFailed), c.credit(ctx, parent))
	}
	if entry == nil {
		// Steps 3 onward are the scheduler loop's. It is woken rather than
		// left to its tick, so the driver is asked as soon as this answer is
		// written.
		c.origins[id] = context.WithoutCancel(ctx)
		c.wakeScheduler()
		return export(obj), nil
	}
	return c.adopt(ctx, obj, d, lifecycle)
}

// adopt is steps 3 onward of design 005's create order for a create that
// takes a pool entry, on the request that made it and under the controller's
// lock: the boundary, the identity, and the adoption. obj carries the entry's
// id, which is what names the entry to the driver. It runs before the
// answer because an adoption that loses the entry is undone whole and the
// create is made again under an id of its own, which is only possible before
// the caller has read the entry's. A spawn never adopts, so there is no
// parent's unit to credit.
func (c *Controller) adopt(ctx context.Context, obj v1.Sandbox, d driver.Driver, lifecycle driver.Lifecycle) (v1.Sandbox, error) {
	id, environment, now := obj.Status.ID, obj.Status.Environment, time.Now().UTC()
	// The undo and the record of what became of the sandbox run to the end
	// whether or not the caller is still there. A caller that hangs up mid
	// create leaves a sandbox half made, and the store, the journal and the
	// token list must still say what happened to it; the driver's own work
	// stops with the caller.
	settle := context.WithoutCancel(ctx)
	// The boundary is put in a gateway before the driver is called, so a
	// sandbox never starts before a gateway knows it (spec 018). A boundary
	// that no gateway acknowledges is a refusal here, with nothing created.
	boundary, err := c.pushEgress(ctx, &obj)
	if err != nil {
		// The map may already sit in a gateway that took the put and never
		// answered, so the principal is purged with the object: every map a
		// gateway holds is a map desired state has.
		c.purgeEgress(settle, id)
		return obj, errors.Join(err, c.forget(settle, id, MutationDeleted))
	}
	obj.Status.Secrets = boundary.Secrets
	obj.Status.Conditions = setCondition(obj.Status.Conditions, c.egressCondition(environment, boundary.Map, boundary.Held, now))
	// The identity is minted after the boundary and before the driver, which
	// is step 5 of design 005's create order: a sandbox that never starts
	// leaves a token nobody holds, and the undo below ends it.
	token, tokenState, err := c.mintToken(ctx, obj)
	if err != nil {
		obj.Status.Phase = PhaseFailed
		obj.Status.Reason = ReasonCreateFailed
		c.purgeEgress(settle, id)
		return export(obj), errors.Join(err, c.persist(settle, obj, MutationFailed))
	}
	obj.Status.TokenState = tokenState
	adoption := adoptionOf(obj, lifecycle, c.egressSpec(c.sandboxEnvironment(obj), boundary.Map), boundary.Env, token)
	if err = d.Update(ctx, id, driver.Change{Adopt: &adoption}); err != nil {
		c.purgeEgress(settle, id)
		revoked := c.revokeToken(settle, tokenState)
		obj.Status.TokenState = nil
		if adoptionLost(err) {
			// The entry is another caller's now, or it cannot carry this
			// manifest. Nothing of this attempt survives: no map, no
			// identity and no row, so the create that follows is an
			// ordinary first create under an id of its own.
			return obj, errors.Join(err, revoked, c.forget(settle, id, MutationDeleted))
		}
		obj.Status.Phase = PhaseFailed
		obj.Status.Reason = ReasonCreateFailed
		return export(obj), errors.Join(err, revoked, c.persist(settle, obj, MutationFailed))
	}
	handedEnv(&obj, boundary.Env)
	obj.Status.Conditions = setCondition(obj.Status.Conditions, scheduledCondition(true, c.clock.Now()))
	obj, err = c.refresh(settle, obj)
	return export(obj), errors.Join(err, c.persist(settle, obj, phaseMutation(obj.Status.Phase)))
}

// realize is steps 3 onward of design 005's create order for a sandbox the
// scheduler loop took: one a create placed and answered at once, one the loop
// placed from its queue, or one a process that stopped left placed. It is
// called under the controller's lock and returns under it.
//
// The boundary, the identity and a status write come first, under the lock.
// The write puts what the driver is about to be given in the store, so a
// second run after a crash pushes the same map with the same credential and
// placeholders and ends the token the first run minted. The driver's create
// and the first read then run with the lock released: on a substrate that
// provisions and attaches a volume before the workload starts they take as
// long as that does, and every other request would otherwise wait with them.
// The result is settled against the row as it stands after the call, which a
// delete, an apply or a spawn may have changed in the meantime.
func (c *Controller) realize(ctx context.Context, id string) error {
	obj, held := c.objects[id]
	if _, busy := c.realizing[id]; !held || busy || !placed(obj) {
		return nil
	}
	// Every attach waits on Available (spec 019). A sandbox bound to a
	// volume still being filled stays placed, with the request that placed
	// it kept for the pass that takes it, and the volume loop wakes this
	// loop when the fill settles. One bound to a volume that failed or is
	// gone cannot wait it out and fails below, before anything is pushed
	// or minted for it.
	ready, unavailable := c.volumesReadyLocked(obj)
	if unavailable == nil && !ready {
		return nil
	}
	// A worker's registration makes its environment Ready before the
	// worker opens its stream, and nothing reaches the worker until it does.
	// A sandbox placed in between stays placed, and the loop takes it again
	// shortly, rather than failing on a worker that is about to connect.
	if c.streamOpening(obj.Status.Environment) {
		time.AfterFunc(streamRetry, c.wakeScheduler)
		return nil
	}
	d, err := c.driverFor(obj.Status.Environment)
	if err != nil {
		return err
	}
	lifecycle, err := c.lifecycleFor(obj)
	if err != nil {
		return err
	}
	loop := ctx
	if origin, held := c.origins[id]; held {
		delete(c.origins, id)
		var cancel context.CancelFunc
		ctx, cancel = carried(loop, origin)
		defer cancel()
	}
	started, now, environment := c.clock.Now(), time.Now().UTC(), obj.Status.Environment
	parent := c.parentOf(obj)
	// The records of what became of the sandbox are written whether or not
	// the loop is still running, so the store never holds a half-told
	// create.
	settle := context.WithoutCancel(ctx)
	// A row a previous run wrote carries the identity that run minted. It
	// is replaced below and ended once this run has settled.
	previous := obj.Status.TokenState
	if unavailable != nil {
		obj.Status.Conditions = setCondition(obj.Status.Conditions, volumesUnavailable(unavailable, now))
		return errors.Join(unavailable, c.failCreate(settle, obj, parent, previous))
	}
	boundary, err := c.pushEgress(ctx, &obj)
	if err != nil && c.gatewayGraceHolds(err) {
		// No gateway is connected yet to a writer that was just promoted.
		// The row stays placed and the loop takes it again shortly, once
		// the previous writer's gateways have reconnected.
		c.purgeEgress(settle, id)
		time.AfterFunc(gatewayRetry, c.wakeScheduler)
		return nil
	}
	if err != nil {
		// A gateway that went away between the create's admission and this
		// pass, or one that took the put and never answered. The map may sit
		// in it, so the principal is purged with the failure.
		c.purgeEgress(settle, id)
		if errors.Is(err, ErrNoGateway) {
			obj.Status.Conditions = setCondition(obj.Status.Conditions, v1.Condition{
				Type: v1.ConditionEgressEnforced, Status: v1.ConditionFalse, Reason: v1.ReasonNoGateway, Since: now,
				Message: "No gateway of this environment acknowledged the sandbox's map, so it was not created.",
			})
		}
		return errors.Join(err, c.failCreate(settle, obj, parent, nil, previous))
	}
	obj.Status.Secrets = boundary.Secrets
	obj.Status.Conditions = setCondition(obj.Status.Conditions, c.egressCondition(environment, boundary.Map, boundary.Held, now))
	token, tokenState, err := c.mintToken(ctx, obj)
	if err != nil {
		c.purgeEgress(settle, id)
		return errors.Join(err, c.failCreate(settle, obj, parent, nil, previous))
	}
	obj.Status.TokenState = tokenState
	handedEnv(&obj, boundary.Env)
	if err := c.persist(settle, obj, MutationStatus); err != nil {
		// The row still says what the store holds, so the next pass takes
		// it again from there, with a map and an identity of its own.
		c.purgeEgress(settle, id)
		return errors.Join(err, c.revokeToken(settle, tokenState))
	}
	spec := specOf(obj, lifecycle, c.egressSpec(c.sandboxEnvironment(obj), boundary.Map), boundary.Env, token)
	c.realizing[id] = struct{}{}
	c.mu.Unlock()
	out := drive(ctx, d, spec, token)
	c.mu.Lock()
	delete(c.realizing, id)
	if loop.Err() != nil {
		// The loop is stopping. The row is left as the status write left
		// it, placed and unrealized, and the next process takes it from
		// there: its driver create finds the object this one made, and its
		// settle ends the token this one minted.
		return errors.Join(loop.Err(), out.created)
	}
	return c.settleCreate(settle, id, d, out, tokenState, previous, parent, started)
}

// carried is a context with the values of the request that placed a
// sandbox and the cancellation of the loop that realizes it: the records name
// the caller, and a loop that stops still stops the driver's call.
func carried(loop, origin context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(origin))
	stop := context.AfterFunc(loop, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

// leftWindow is how long a start, a stop or a delete goes on after its caller
// left. It covers a driver that waits a workload out, and it ends one that
// never answers, because the act holds the controller's lock.
const leftWindow = 2 * time.Minute

// outliving is the context of an act once it has begun: the request's own
// while the caller waits, and leftWindow longer when the caller leaves, so the
// record says what the driver did.
func outliving(ctx context.Context) (context.Context, context.CancelFunc) {
	act, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(leftWindow, cancel) })
	return act, func() {
		stop()
		cancel()
	}
}

// driven is what the driver's half of a realize ended with: the create's
// error, and the first read with its own.
type driven struct {
	state   driver.State
	created error
	read    error
}

// drive is the part of realize that runs without the controller's lock: the
// driver's create and its first read. ErrAlreadyExists is a create that
// reached the driver before a restart and whose result was never written; ids
// are never reused, so the object is this sandbox's, and it is taken the way
// recovery takes one, with the new identity projected into it.
func drive(ctx context.Context, d driver.Driver, spec driver.CreateSpec, token string) driven {
	_, err := d.Create(ctx, spec)
	if errors.Is(err, driver.ErrAlreadyExists) {
		err = nil
		if token != "" {
			err = d.Update(ctx, spec.ID, driver.Change{Token: []byte(token)})
		}
	}
	if err != nil {
		return driven{created: err}
	}
	state, read := d.Inspect(ctx, spec.ID)
	return driven{state: state, read: read}
}

// settleCreate writes what one realize ended with, against the row as it
// stands after the driver's call. It runs under the controller's lock.
func (c *Controller) settleCreate(ctx context.Context, id string, d driver.Driver, out driven,
	token, previous *v1.TokenState, parent *v1.Sandbox, started time.Time,
) error {
	created, read := out.created, out.read
	cur, held := c.objects[id]
	switch {
	case !held:
		// The sandbox's worker environment was deleted during the call, and
		// its row with it. What the create made goes now, with the map and
		// the identity it was given.
		gone := d.Delete(ctx, id)
		if errors.Is(gone, driver.ErrNotFound) {
			gone = nil
		}
		c.purgeEgress(ctx, id)
		return errors.Join(gone, c.revokeToken(ctx, token), c.revokeToken(ctx, previous))
	case cur.Status.Phase == PhaseDeleting:
		// A delete, a cascade or a deadline took the sandbox during the call
		// and left the driver to this settle, so the two never cross. What
		// the create made goes now, and the row that owns it after it. A
		// driver that refuses leaves the row Deleting, and the reaper runs
		// the delete again.
		return errors.Join(created, c.revokeToken(ctx, previous), c.deleteOne(ctx, &cur))
	case created != nil:
		c.purgeEgress(ctx, id)
		if refusedBy, ok := hostRefusal(cur, created, c.clock.Now()); ok {
			return errors.Join(created, c.failCreateFor(ctx, refusedBy, refusedBy.Status.Reason, parent, token, previous))
		}
		return errors.Join(created, c.failCreate(ctx, cur, parent, token, previous))
	}
	cur = hostApproved(cur, c.clock.Now())
	cur.Status.Conditions = setCondition(cur.Status.Conditions, scheduledCondition(false, c.clock.Now()))
	// A sandbox with a ceiling reports the size it holds from its first
	// read: what the manifest asked for, and what the driver says it gave
	// where the driver reports that (spec 078).
	if sized(cur) && cur.Status.Resources == (v1.Size{}) {
		cur.Status.Resources = sizeAsked(cur)
		if read == nil {
			cur.Status.Resources = sizeHeld(cur.Status.Resources, out.state.Resources)
		}
	}
	switch {
	case read == nil:
		// The first read is written as every read is answered: a workload
		// killed for memory before it was first read, with room under its
		// ceiling, is a sandbox being started again and not one that
		// failed, and no failed record is written for it (spec 078).
		cur = c.present(cur, out.state, d)
	case errors.Is(read, driver.ErrNotFound):
		// The driver took the create and does not report it yet. The
		// sandbox is written Pending and handed on, and the next read says
		// what it is.
		read = nil
	}
	// The driver made the sandbox with every volume it is bound to.
	markAttached(&cur, c.clock.Now())
	err := errors.Join(read, c.persist(ctx, cur, phaseMutation(cur.Status.Phase)))
	if err == nil {
		c.recordAttachments(ctx, cur, MutationVolumeAttached)
	}
	if parent != nil {
		err = errors.Join(err, c.spawned(ctx, cur, parent.Status.ID))
	}
	c.observeCreate(cur, PoolMiss, started)
	return errors.Join(err, c.revokeToken(ctx, previous))
}

// failCreate is the undo of a create the loop could not finish: the sandbox
// is Failed with CreateFailed, every identity minted for it is ended, and a
// spawn's unit is credited back to its parent. The caller has purged the map.
func (c *Controller) failCreate(ctx context.Context, obj v1.Sandbox, parent *v1.Sandbox, tokens ...*v1.TokenState) error {
	return c.failCreateFor(ctx, obj, ReasonCreateFailed, parent, tokens...)
}

// failCreateFor is failCreate with the reason the sandbox fails for, which is
// the host's where the host refused the create (spec 082).
func (c *Controller) failCreateFor(ctx context.Context, obj v1.Sandbox, reason string, parent *v1.Sandbox, tokens ...*v1.TokenState) error {
	obj.Status.Phase = PhaseFailed
	obj.Status.Reason = reason
	obj.Status.TokenState = nil
	var revoked error
	for _, token := range tokens {
		revoked = errors.Join(revoked, c.revokeToken(ctx, token))
	}
	return errors.Join(revoked, c.persist(ctx, obj, MutationFailed), c.credit(ctx, parent))
}

// phaseMutation is the act the first driver read after a create observed. A
// sandbox the driver brought up is Running, and that is the transition
// design 009 names started; one that came up Failed is that transition; one
// still coming up is a status write and no event. Without this a sandbox
// that runs from creation would never say it started, and a meter that opens
// its interval there would read it as never having run.
func phaseMutation(phase v1.SandboxPhase) string {
	switch phase {
	case driver.Running:
		return MutationStarted
	case PhaseFailed:
		return MutationFailed
	case driver.Pending, PhaseQueued, PhaseStarting, PhaseStopping, driver.Stopped, PhaseLost, PhaseRecovering, PhaseDeleting:
		return MutationStatus
	}
	return MutationStatus
}

// specOf derives the driver's create spec from one resolved manifest, the
// deadline set it runs under, and the boundary its gateway holds. It is the
// one place the manifest's vocabulary meets the driver's, so a create and a
// recovery of the same sandbox ask for the same object.
func specOf(obj v1.Sandbox, lifecycle driver.Lifecycle, boundary driver.Egress, secrets map[string]string, token string) driver.CreateSpec {
	return driver.CreateSpec{
		ID: obj.Status.ID, Name: obj.Metadata.Name, Owner: obj.Status.Owner, Image: obj.Spec.Image,
		Command: obj.Spec.Command, Args: obj.Spec.Args, Env: withSecretEnv(obj.Spec.Env, secrets),
		Workdir: obj.Spec.Workdir, Labels: obj.Metadata.Labels, User: obj.Spec.User,
		Annotations: obj.Metadata.Annotations,
		Resources:   sizeFor(obj),
		Workspace:   driver.Workspace{Path: obj.Spec.Workspace.Path, Host: obj.Spec.Workspace.Host},
		Volumes:     mountsOf(obj),
		Isolation:   obj.Status.Isolation,
		Lifecycle:   lifecycle,
		Egress:      boundary,
		Display:     geometryOf(obj.Spec.Display),
		Ports:       portsOf(obj.Spec.Network.Ports),
		Mesh:        driver.Mesh{ID: obj.Status.Mesh},
		Parent:      obj.Status.Parent,
		Token:       []byte(token),
	}
}

// withSecretEnv is the manifest's own environment with each mounted secret's
// placeholder beside it, and the companion key that says where to put it.
// The placeholder is a projection and never a field of the manifest, so what
// a caller reads back is what it wrote and what the workload holds is what
// the boundary minted.
func withSecretEnv(env, secrets map[string]string) map[string]string {
	if len(secrets) == 0 {
		return env
	}
	out := make(map[string]string, len(env)+len(secrets))
	maps.Copy(out, env)
	maps.Copy(out, secrets)
	return out
}

// purgeEgress drops a principal from every gateway of the environment. It
// runs on a delete and on a create whose driver refused, so no gateway holds
// a map for an object that does not exist.
func (c *Controller) purgeEgress(ctx context.Context, id string) {
	if c.egress == nil {
		return
	}
	c.egress.Purge(ctx, egress.Principal(id))
}
func (c *Controller) Get(ctx context.Context, key, owner string) (v1.Sandbox, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	obj, ok := c.objects[key]
	if !ok {
		for _, v := range c.objects {
			if v.Status.Owner == owner && v.Metadata.Name == key {
				obj = v
				ok = true
				break
			}
		}
	}
	if !ok {
		return v1.Sandbox{}, ErrNotFound
	}
	return c.withUsage(c.positioned(export(obj))), nil
}

// List returns desired records. Runtime refresh is deferred until after API authorization.
func (c *Controller) Refresh(ctx context.Context, obj v1.Sandbox) (v1.Sandbox, error) {
	return c.refresh(ctx, clone(obj))
}
func (c *Controller) List() []v1.Sandbox {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]v1.Sandbox, 0, len(c.objects))
	for _, obj := range c.objects {
		out = append(out, c.withUsage(c.positioned(export(obj))))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Status.ID < out[j].Status.ID })
	return out
}
func (c *Controller) refresh(ctx context.Context, obj v1.Sandbox) (v1.Sandbox, error) {
	out, _, err := c.read(ctx, obj)
	return out, err
}

// read is the sandbox as a reader is given it, the stored object with its
// driver's state read over it, and whether the driver holds the sandbox: its
// read found the workspace, and whatever became of the workload. A sandbox
// no driver is asked about, and one its driver does not know, are not held.
func (c *Controller) read(ctx context.Context, obj v1.Sandbox) (out v1.Sandbox, held bool, err error) {
	// Deleting is this control plane's own act in flight, and no driver
	// holds a Queued sandbox: asking one would read its absence as a loss.
	// A placed sandbox's create is the loop's until its own read is written,
	// and a driver that already runs the workload has not finished making
	// it: a read that said Running there would invite a stop, a dial or a
	// screenshot the sandbox cannot take yet.
	if obj.Status.Phase == PhaseDeleting || obj.Status.Phase == PhaseQueued || placed(obj) {
		return obj, false, nil
	}
	d, err := c.driverFor(obj.Status.Environment)
	if err != nil {
		return obj, false, err
	}
	state, err := d.Inspect(ctx, obj.Status.ID)
	if errors.Is(err, driver.ErrNotFound) {
		if obj.Status.Phase != driver.Pending && obj.Status.Phase != PhaseFailed {
			obj.Status.Phase = PhaseLost
		}
		return obj, false, nil
	}
	if err != nil {
		return obj, false, err
	}
	return c.present(obj, state, d), true, nil
}

// observe writes one driver read onto the sandbox: the phase and its reason,
// the conditions the driver owns, the ports it probed, and its instants. It
// is the driver's own account. What a reader of the sandbox is given is
// present, which is this with the one phase the control plane knows better.
func observe(obj v1.Sandbox, state driver.State) v1.Sandbox {
	// A driver names the reason for a transition it made itself and names
	// none for one it was told to make, so a reason the controller wrote
	// stands until the phase it was written for changes. Without that the
	// first read after an autoStop would erase AutoStop.
	if state.Reason != "" || state.Phase != obj.Status.Phase {
		obj.Status.Reason = state.Reason
	}
	obj.Status.Phase = state.Phase
	obj.Status.ExitCode = state.ExitCode
	// The driver owns the conditions it writes and the probe of every
	// declared port, so a read of the sandbox carries what the environment
	// actually built rather than what the manifest asked for.
	for _, condition := range state.Conditions {
		obj.Status.Conditions = setCondition(obj.Status.Conditions, condition)
	}
	obj.Status.Ports = portStatusOf(state.Ports)
	// The scratch directories a driver that cannot remap paths reports are
	// where a caller places a file of its own (spec 081).
	if state.Paths != nil {
		paths := *state.Paths
		obj.Status.Paths = &paths
	}
	obj.Status.StartedAt = state.StartedAt
	obj.Status.StoppedAt = state.StoppedAt
	obj.Status.LastActivityAt = state.LastActivityAt
	obj.Status.ExpiresAt = state.ExpiresAt
	return obj
}

// lifecycleFor is the deadline set one sandbox runs under: its own manifest's,
// or the environment default where the manifest names none. An explicit never
// is a set field and stays the zero duration the drivers read as no bound.
func (c *Controller) lifecycleFor(obj v1.Sandbox) (driver.Lifecycle, error) {
	lifecycle, err := lifecycleOf(obj.Spec.Lifecycle)
	if err != nil {
		return lifecycle, err
	}
	if obj.Spec.Lifecycle == (v1.Lifecycle{}) {
		return c.lifecycle, nil
	}
	return lifecycle, nil
}

// lifecycleOf turns the resolved manifest's durations into the driver's, where
// never and absent are both the zero duration the drivers read as no bound.
func lifecycleOf(l v1.Lifecycle) (driver.Lifecycle, error) {
	var out driver.Lifecycle
	for _, field := range []struct {
		value v1.Duration
		into  *time.Duration
	}{{l.AutoStop, &out.AutoStop}, {l.TTL, &out.TTL}, {l.AutoDelete, &out.AutoDelete}} {
		if field.value == "" {
			continue
		}
		value, never, err := manifest.ParseDuration(field.value)
		if err != nil {
			return out, err
		}
		if !never {
			*field.into = value
		}
	}
	return out, nil
}

// Start starts a stopped sandbox, or a failed one whose workload ran and
// ended, under its owner's count ceiling, max, zero being no ceiling: the
// ceiling a create is held to holds the start that brings a sandbox back to
// running (spec 080). The count, the driver's start and the record of it are
// one act under the controller's lock, so two starts racing for the last slot
// start one. It is one start: a workload that ends again leaves the sandbox
// as its driver then reports it, and nothing starts it a second time.
func (c *Controller) Start(ctx context.Context, id string, max int) (v1.Sandbox, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	obj, ok := c.objects[id]
	if !ok {
		return obj, ErrNotFound
	}
	if err := ctx.Err(); err != nil {
		return obj, err
	}
	ctx, done := outliving(ctx)
	defer done()
	d, err := c.driverFor(obj.Status.Environment)
	if err != nil {
		return obj, err
	}
	if c.creating(obj) {
		return obj, ErrPhase
	}
	recorded := obj.Status
	obj, held, err := c.read(ctx, obj)
	if err != nil {
		return obj, err
	}
	switch obj.Status.Phase {
	case driver.Stopped:
	case PhaseFailed:
		if err := restartable(recorded, held); err != nil {
			return obj, err
		}
	case driver.Pending, PhaseQueued, PhaseStarting, driver.Running, PhaseStopping, PhaseLost, PhaseRecovering, PhaseDeleting:
		return obj, ErrPhase
	}
	owner := obj.Status.Owner
	if count := c.countLocked(owner, id); max > 0 && count >= max {
		return obj, fmt.Errorf("%w: starting %s would make %d running sandboxes of a ceiling of %d", ErrQuota, id, count+1, max)
	}
	if err := d.Start(ctx, id); err != nil {
		return obj, err
	}
	// The record is what the next count reads, so it must hold the slot
	// whatever the read after the start says. A read that fails, or a runtime
	// whose read does not yet show a start it took, is written Starting, the
	// phase design 005 gives a start. A read that says Failed after a start
	// the driver took is either that or a workload that ended again at
	// once: the record holds the slot and keeps the instant of the end the
	// start began from, and the reaper writes only a later end.
	read, rerr := c.refresh(ctx, obj)
	if rerr != nil {
		c.log.WarnContext(ctx, "a started sandbox could not be read after its start", "sandbox", id, "err", rerr)
		read = obj
	}
	// A client's start is a fresh attempt: the starts the control plane
	// made of the sandbox at this size are counted anew, and one it had
	// given up on is its to start again (spec 078).
	c.recount(id)
	c.reopen(&read)
	if rerr != nil || read.Status.Phase == driver.Stopped || read.Status.Phase == PhaseFailed {
		read.Status.Phase, read.Status.Reason, read.Status.ExitCode = PhaseStarting, "", nil
		read.Status.StoppedAt = obj.Status.StoppedAt
	}
	if err := c.persist(ctx, read, MutationStarted); err != nil {
		// The record still says Stopped or Failed, which take no slot, so
		// the sandbox is stopped again: none runs that the count does not
		// hold.
		if serr := d.Stop(ctx, id); serr != nil {
			return obj, errors.Join(err, fmt.Errorf("stopping %s after its start could not be recorded: %w", id, serr))
		}
		return obj, err
	}
	return export(read), nil
}

// unstartedFailures are the reasons this control plane fails a sandbox with
// itself: a create that made nothing or was undone, a queue that never placed
// the sandbox, and a recovery that gave up on one its driver lost or found a
// volume of it gone. Each leaves nothing to start, and the identity and the
// boundary a create minted are ended with it, so a start is refused whatever
// a driver may still hold under the id.
var unstartedFailures = []string{
	ReasonCreateFailed, ReasonNoCapacity, ReasonStartDeadline, ReasonRecoveryExhausted, ReasonVolumeMissing,
}

// restartable reports why a failed sandbox cannot be started, or nil where it
// can. A failure is one of two kinds, told apart by who reported it. A
// workload that ran and ended, with a non-zero exit, a kill for memory or
// whatever else its driver names, is reported by the driver, which still
// holds the workspace: a start runs the workload again on it. A failure the
// control plane recorded itself left nothing behind. recorded is the status
// as stored before this read, and held whether the driver's read found the
// sandbox.
func restartable(recorded v1.SandboxStatus, held bool) error {
	if recorded.Phase == PhaseFailed && slices.Contains(unstartedFailures, recorded.Reason) {
		return fmt.Errorf("%w: the sandbox failed with reason %s, which leaves nothing to start", ErrPhase, recorded.Reason)
	}
	if !held {
		return fmt.Errorf("%w: the environment holds nothing of this failed sandbox to start", ErrPhase)
	}
	return nil
}

// creating reports whether a sandbox's create is still the scheduler loop's:
// placed and not yet handed to a driver, or with its driver call in flight.
// Such a sandbox has nothing a driver can start or stop yet, and its driver
// call must not be crossed by another, so a start or a stop is phase_conflict
// until the create settles. A delete is accepted in every phase, and the
// create's settle removes what it made. It runs under the controller's lock.
func (c *Controller) creating(obj v1.Sandbox) bool {
	_, busy := c.realizing[obj.Status.ID]
	// A sandbox being moved to a larger size is between a stop and a start
	// the control plane made itself, with the lock released, and is left
	// alone for the same reason (spec 078).
	return busy || c.isMoving(obj.Status.ID) || placed(obj)
}

// Act stops or deletes one sandbox; a delete that fails keeps the desired
// record. A start is Start, which takes the owner's ceiling, so no caller
// starts a sandbox past one by leaving the figure out.
func (c *Controller) Act(ctx context.Context, id, verb string) (v1.Sandbox, error) {
	if verb == "start" {
		return v1.Sandbox{}, fmt.Errorf("%w: a start is Controller.Start, which takes the owner's count ceiling", ErrPhase)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	obj, ok := c.objects[id]
	if !ok {
		return obj, ErrNotFound
	}
	if err := ctx.Err(); err != nil {
		return obj, err
	}
	ctx, done := outliving(ctx)
	defer done()
	d, err := c.driverFor(obj.Status.Environment)
	if err != nil {
		return obj, err
	}
	if verb == "stop" && c.creating(obj) {
		return obj, ErrPhase
	}
	switch verb {
	case "stop":
		obj, err = c.refresh(ctx, obj)
		if err != nil {
			return obj, err
		}
		if obj.Status.Phase != driver.Running {
			return obj, ErrPhase
		}
		err = d.Stop(ctx, id)
	case "delete":
		old := obj
		// The tree below this sandbox goes first, deepest generation
		// before the one above it, so no sandbox outlives the ancestor
		// that bounded it (design 022).
		if err = c.cascade(ctx, id); err != nil {
			return old, err
		}
		obj.Status.Phase = PhaseDeleting
		if err = c.persist(ctx, obj, MutationDeleting); err != nil {
			return old, err
		}
		err = c.deleteOne(ctx, &obj)
		if err == nil {
			return export(obj), nil
		}
	default:
		return obj, ErrPhase
	}
	if err != nil {
		return obj, err
	}
	obj, err = c.refresh(ctx, obj)
	if err != nil {
		return obj, err
	}
	return export(obj), c.persist(ctx, obj, MutationStopped)
}

// deleteOne ends one sandbox: the driver's object, the touch and lost
// bookkeeping, the gateway's map, the identity, the ledger row and the
// desired row. A sandbox the driver no longer has is already ended by the
// driver's lights, so its absence is not an error.
//
// A sandbox whose create the scheduler loop has in flight keeps its Deleting
// row, and that create's settle deletes what it made and then the row. A
// delete sent beside the create could take the workspace from under a workload
// about to start, which then never does, and would leave whatever is made next
// with no row that owns it. The create is not cancelled either: a cancelled
// call returns while the engine, the cluster or the worker behind it may still
// carry it out.
func (c *Controller) deleteOne(ctx context.Context, obj *v1.Sandbox) error {
	id := obj.Status.ID
	if _, busy := c.realizing[id]; busy {
		return nil
	}
	d, err := c.driverFor(obj.Status.Environment)
	if err != nil {
		return err
	}
	err = d.Delete(ctx, id)
	if errors.Is(err, driver.ErrNotFound) {
		err = nil
	}
	if err != nil {
		return err
	}
	return c.forgetOne(ctx, obj)
}

// forgetOne ends everything the control plane holds of one sandbox whose
// driver object is gone: its activity, its map, its identity, its ledger
// row, its row, and the volumes it held.
func (c *Controller) forgetOne(ctx context.Context, obj *v1.Sandbox) error {
	id := obj.Status.ID
	c.forgetTouch(id)
	c.forgetLost(id)
	c.purgeEgress(ctx, id)
	// The token dies with the sandbox rather than with its own exp, so a
	// deleted sandbox's identity is refused at once (spec 006).
	revoked := c.revokeToken(ctx, obj.Status.TokenState)
	var forgotten error
	if c.spawner != nil {
		forgotten = c.spawner.ForgetSpawns(ctx, id)
	}
	if err := c.forget(ctx, id, MutationDeleted); err != nil {
		return errors.Join(revoked, forgotten, err)
	}
	// The volumes are released once the row is gone, so a volume that does
	// not retain is deleted with its last sandbox and with no other.
	c.releaseVolumesLocked(ctx, *obj)
	return errors.Join(revoked, forgotten)
}

// cascade deletes every descendant of one sandbox, deepest generation first,
// each with reason Parent. The sandbox the request named keeps the request's
// own reason and is deleted by the caller after this returns.
func (c *Controller) cascade(ctx context.Context, id string) error {
	for _, child := range c.descendants(id) {
		child.Status.Phase = PhaseDeleting
		child.Status.Reason = ReasonParent
		if err := c.persist(ctx, child, MutationDeleting); err != nil {
			return err
		}
		if err := c.deleteOne(ctx, &child); err != nil {
			return err
		}
	}
	return nil
}

// Exec runs one command in a sandbox. The command is counted as a session
// open in it until it ends, which is what a move to a larger size waits out,
// and a command that ends badly in a sandbox with a memory ceiling has the
// sandbox read before its exit is reported (spec 078).
func (c *Controller) Exec(ctx context.Context, id string, req driver.ExecRequest) (driver.Exec, error) {
	d, err := c.driverOf(id)
	if err != nil {
		return nil, err
	}
	running, err := d.Exec(ctx, id, req)
	if err != nil {
		return nil, err
	}
	return &trackedExec{Exec: running, c: c, id: id, closed: c.session(id)}, nil
}

// export is the object as a caller reads it: everything clone carries, less
// the control plane's own record of the boundary. The credential in it is
// what both gateway doors authenticate, so it leaves the process only toward
// a gateway and inside the sandbox it belongs to, never in an API response.
func export(obj v1.Sandbox) v1.Sandbox {
	out := clone(obj)
	out.Status.EgressState = nil
	// The identity's record is the control plane's own, like the boundary's:
	// a caller reads what the sandbox is, not the key by which its token is
	// ended (spec 006).
	out.Status.TokenState = nil
	return out
}
func clone(obj v1.Sandbox) v1.Sandbox {
	obj.Metadata.Labels = maps.Clone(obj.Metadata.Labels)
	obj.Metadata.Annotations = maps.Clone(obj.Metadata.Annotations)
	obj.Spec.Command = slices.Clone(obj.Spec.Command)
	obj.Spec.Args = slices.Clone(obj.Spec.Args)
	obj.Spec.Env = maps.Clone(obj.Spec.Env)
	obj.Spec.Network.Egress.AllowedHosts = slices.Clone(obj.Spec.Network.Egress.AllowedHosts)
	obj.Spec.Network.Egress.DeniedHosts = slices.Clone(obj.Spec.Network.Egress.DeniedHosts)
	obj.Spec.Network.Ports = slices.Clone(obj.Spec.Network.Ports)
	obj.Spec.Secrets = slices.Clone(obj.Spec.Secrets)
	if obj.Spec.Display != nil {
		display := *obj.Spec.Display
		obj.Spec.Display = &display
	}
	obj.Status.Conditions = slices.Clone(obj.Status.Conditions)
	obj.Status.Ports = slices.Clone(obj.Status.Ports)
	obj.Status.Secrets.Mounted = slices.Clone(obj.Status.Secrets.Mounted)
	obj.Status.Secrets.NotInjectable = slices.Clone(obj.Status.Secrets.NotInjectable)
	obj.Status.Warnings = slices.Clone(obj.Status.Warnings)
	if obj.Status.EgressState != nil {
		state := *obj.Status.EgressState
		state.Secrets = slices.Clone(obj.Status.EgressState.Secrets)
		obj.Status.EgressState = &state
	}
	if obj.Status.TokenState != nil {
		state := *obj.Status.TokenState
		obj.Status.TokenState = &state
	}
	if obj.Status.ExitCode != nil {
		code := *obj.Status.ExitCode
		obj.Status.ExitCode = &code
	}
	if obj.Status.Usage != nil {
		usage := *obj.Status.Usage
		obj.Status.Usage = &usage
	}
	return obj
}

// ids mints every prefixed id of this control plane: the prefix of design 001
// and a lowercase ULID, so ids sort by the instant the object was made.
var ids ulid.Generator

// newID mints one sandbox's id.
func newID() string { return ids.New("sbx_") }

// Update replaces one sandbox's desired state with what an apply resolved.
// The status is the controller's and is carried over whole: an apply writes
// the specification and never the record of what the sandbox is.
//
// The boundary reaches a gateway before desired state claims it, which is the
// order design 018 fixes for a create and holds for an update: a map no
// gateway will hold is a refusal, and an update that fails after its map was
// compiled puts back the boundary the object already had, so that every map
// a gateway holds is a map desired state has. The update is compiled on a
// copy of the status, so the object held is the one put back.
// Design 003 marks every field a running sandbox would have to be recreated
// for immutable, so the driver is called only for what it can carry: a new
// size, and the environment when the secrets mounted changed it.
//
// An update that gives a sandbox killed for memory the room to run again is
// its start, so it is held to the owner's count ceiling, max, as Start is, and
// takes the slot and leaves the started record in this act.
func (c *Controller) Update(ctx context.Context, obj v1.Sandbox, max int) (v1.Sandbox, error) {
	c.awaitGateway(ctx, obj)
	c.mu.Lock()
	defer c.mu.Unlock()
	held, ok := c.objects[obj.Status.ID]
	if !ok {
		return v1.Sandbox{}, ErrNotFound
	}
	obj.Status = clone(held).Status
	// A live descendant's boundary is its parent's to keep: an update that
	// would leave one outside is refused before anything else runs, so a
	// refusal here leaves nothing to put back.
	if err := c.narrowingRefusal(obj); err != nil {
		return v1.Sandbox{}, err
	}
	revives, err := c.revives(ctx, held, obj)
	if err != nil {
		return v1.Sandbox{}, err
	}
	if count := c.countLocked(held.Status.Owner, held.Status.ID); revives && max > 0 && count >= max {
		return v1.Sandbox{}, fmt.Errorf("%w: raising the memory of %s would start it and make %d running sandboxes of a ceiling of %d", ErrQuota, held.Status.ID, count+1, max)
	}
	// The grant is what the next spawn is held to, so it follows what the
	// manifest declares; what the sandbox has already given out stays counted.
	obj.Status.Spawn.Budget, obj.Status.Spawn.Depth = obj.Spec.Mesh.Spawn.Budget, obj.Spec.Mesh.Spawn.Depth
	boundary, err := c.pushEgress(ctx, &obj)
	if err != nil {
		return v1.Sandbox{}, c.restoreEgress(ctx, held, obj, err)
	}
	obj.Status.Secrets = boundary.Secrets
	obj.Status.Conditions = setCondition(obj.Status.Conditions, c.egressCondition(obj.Status.Environment, boundary.Map, boundary.Held, time.Now().UTC()))
	if err := c.resize(ctx, held, &obj); err != nil {
		return v1.Sandbox{}, c.restoreEgress(ctx, held, obj, err)
	}
	if err := c.carryBoundary(ctx, held, obj, boundary.Map); err != nil {
		return v1.Sandbox{}, c.restoreEgress(ctx, held, obj, err)
	}
	// The environment is the workload's from its next start, so a driver
	// that did not take it fails no apply: the digest stays where it was,
	// and the next apply or secret change hands it again.
	if err := c.carryEnv(ctx, &obj, boundary.Env); err != nil {
		c.log.WarnContext(ctx, "the sandbox's environment was not handed to its driver",
			"sandbox", obj.Status.ID, "err", err)
	}
	if err := c.persist(ctx, obj, MutationUpdated); err != nil {
		return v1.Sandbox{}, c.restoreEgress(ctx, held, obj, err)
	}
	if revives {
		obj.Status.Phase, obj.Status.Reason, obj.Status.ExitCode, obj.Status.StoppedAt = PhaseStarting, "", nil, time.Time{}
		if err := c.persist(ctx, obj, MutationStarted); err != nil {
			return v1.Sandbox{}, err
		}
	}
	// What the driver made of a new size is read at once and not at the
	// next interval, so status.resources follows the update.
	if sized(obj) {
		c.wakeSizing(obj.Status.ID)
	}
	return export(obj), nil
}

// revives reports whether an update brings back a sandbox the record says
// ended: it changes the memory of one killed for memory so that there is room
// under its ceiling, which the sizing loop answers with a start.
func (c *Controller) revives(ctx context.Context, held, obj v1.Sandbox) (bool, error) {
	from, to := held.Spec.Resources, obj.Spec.Resources
	if held.Status.Phase != PhaseFailed || from.Memory == to.Memory && from.Max.Memory == to.Max.Memory {
		return false, nil
	}
	d, err := c.driverFor(held.Status.Environment)
	if err != nil {
		return false, err
	}
	state, err := d.Inspect(ctx, held.Status.ID)
	if errors.Is(err, driver.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return c.raises(obj, state, d), nil
}

// resize carries an update's change of size to the driver: a CPU ceiling
// that moved, and an amount the manifest now names, which sets the size
// explicitly and replaces whatever the sandbox had been raised to. The
// driver gives a running sandbox the size in place where it can and records
// it for the next start otherwise; what the sandbox then holds is written by
// the next reading, with its record. An update that changes no size calls no
// driver, as before. obj is the update, with the status it will be stored
// with; it runs under the controller's lock.
func (c *Controller) resize(ctx context.Context, held v1.Sandbox, obj *v1.Sandbox) error {
	if !sized(*obj) {
		// A sandbox with no ceiling left reports no size of its own.
		obj.Status.Resources, obj.Status.Usage = v1.Size{}, nil
		obj.Status.Conditions = slices.DeleteFunc(obj.Status.Conditions, func(cond v1.Condition) bool {
			return cond.Type == v1.ConditionMemoryAtCeiling || cond.Type == v1.ConditionMemoryUnplaced
		})
	}
	if held.Spec.Resources.Memory != obj.Spec.Resources.Memory || held.Spec.Resources.Max.Memory != obj.Spec.Resources.Max.Memory {
		// A new amount or a new ceiling is a new question to the
		// environment: what was counted against the old one is over.
		c.recount(obj.Status.ID)
		c.reopen(obj)
	}
	explicit := held.Spec.Resources.Memory != obj.Spec.Resources.Memory
	if explicit {
		// The amount is the size from now on: the memory the sandbox had
		// been raised to is forgotten.
		obj.Status.Resources.Memory = ""
	}
	before, want := sizeFor(held), sizeFor(*obj)
	if sized(*obj) && obj.Status.Resources == (v1.Size{}) {
		obj.Status.Resources = sizeAsked(*obj)
	}
	if explicit {
		obj.Status.Resources.Memory = held.Status.Resources.Memory
	}
	if before == want {
		return nil
	}
	d, err := c.driverFor(obj.Status.Environment)
	if err != nil {
		return err
	}
	want.Disk = ""
	if explicit {
		c.sizeMu.Lock()
		c.size.reasons[obj.Status.ID] = autosize.ReasonUpdate
		c.sizeMu.Unlock()
	}
	switch held.Status.Phase {
	case PhaseQueued, PhaseLost, PhaseRecovering, PhaseDeleting:
		// No driver holds the sandbox now. The size reaches it with the
		// create or the start that brings it back, which reads sizeFor.
		return nil
	case driver.Pending, PhaseStarting, driver.Running, PhaseStopping, driver.Stopped, PhaseFailed:
		// A driver holds it, and the size goes to the driver below.
	}
	if placed(held) {
		return nil
	}
	err = d.Update(ctx, obj.Status.ID, driver.Change{Resources: &want})
	if err == nil || errors.Is(err, driver.ErrNotFound) {
		return nil
	}
	// A driver that recorded the size and could not give it to the running
	// sandbox in place has taken the update: the sandbox holds the size at
	// its next start, and its state says so until then. Only a size the
	// driver did not record refuses the update.
	if state, readErr := d.Inspect(ctx, obj.Status.ID); readErr == nil && asksFor(state, want) {
		c.log.WarnContext(ctx, "a change of size was recorded and not taken in place", "sandbox", obj.Status.ID, "err", err)
		return nil
	}
	return fmt.Errorf("changing the size of %s: %w", obj.Status.ID, err)
}
