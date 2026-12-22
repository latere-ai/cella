// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	v1 "latere.ai/x/cella/manifest/v1"

	driver "latere.ai/x/cella/runtime"
)

// The reasons the reaper writes, from the one transition enum of design 009.
const (
	ReasonExpired      = "Expired"
	ReasonAutoDelete   = "AutoDelete"
	ReasonAutoStop     = "AutoStop"
	ReasonLost         = "Lost"
	ReasonCreateFailed = "CreateFailed"
	// ReasonExited is a workload that ended by itself, where its runtime
	// names no reason of its own.
	ReasonExited = "Exited"
	// ReasonParent is a sandbox the delete of an ancestor ended, which is
	// the cascade of design 022.
	ReasonParent            = "Parent"
	ReasonRecoveryExhausted = "RecoveryExhausted"
	// ReasonVolumeMissing is a recovery that found a volume of the sandbox
	// gone, which design 005 fails the sandbox with.
	ReasonVolumeMissing = "VolumeMissing"
)

// ruleToken names design 005's fifth rule in a log line. It writes no reason
// on the sandbox, because a re-minted identity ends nothing: the four rules
// above end a sandbox and this one keeps it reachable.
const ruleToken = "token"

// ReaperLease is the lease name design 010 gives the reaper and LeaseTTL its
// term. The loop acquires it once per tick instead of holding a handle, so a
// lease that moves to another writer stops this one at its next tick.
const (
	ReaperLease = "reaper"
	LeaseTTL    = 15 * time.Second
)

// The reaper's intervals and bounds when Options leaves them zero.
const (
	DefaultReapInterval  = 30 * time.Second
	DefaultTouchInterval = time.Minute
	// DefaultLostGrace is how long a sandbox the driver no longer has is
	// held as Lost before it is deleted, where no durable store can recover
	// it. CELLA_LOST_GRACE sets it.
	DefaultLostGrace = 10 * time.Minute
	// DefaultRecoveryAttempts is how many recreations a lost sandbox gets
	// before it is Failed with reason RecoveryExhausted.
	DefaultRecoveryAttempts = 5
)

// Clock is the controller's view of time. Now is read once per tick and every
// rule of that tick is evaluated against it; Ticker drives the loop, so a test
// advances time without sleeping.
type Clock interface {
	Now() time.Time
	Ticker(d time.Duration) (ticks <-chan time.Time, stop func())
}

type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now().UTC() }
func (wallClock) Ticker(d time.Duration) (<-chan time.Time, func()) {
	t := time.NewTicker(d)
	return t.C, t.Stop
}

// Retention is the store's sweep of what it keeps only for a window, which
// design 010 runs on the reaper's tick. Prune reports how many rows went.
type Retention interface {
	Prune(ctx context.Context, now time.Time) (int, error)
}

// Lease is the single-writer seam of design 010: the reaper acts only on the
// replica that holds the named lease.
type Lease interface {
	Acquire(ctx context.Context, name string, ttl time.Duration) (held bool, err error)
}

// LocalLease grants every lease. One cellad with one in-process driver is the
// only writer of its environment; the Postgres lease of design 010 replaces
// this where a second replica runs, and renewal is that implementation's.
type LocalLease struct{}

func (LocalLease) Acquire(context.Context, string, time.Duration) (bool, error) { return true, nil }

// reapRule returns the first lifecycle rule the state matches at now, in the
// order of design 005's table, or the empty string for none. First match wins,
// so a sandbox both past its deadline and idle is deleted rather than stopped.
// A zero duration and a zero ExpiresAt are never: the driver contract refuses
// a negative duration, so zero is the only sentinel a rule reads.
func reapRule(s driver.State, now time.Time) string {
	switch {
	case !s.ExpiresAt.IsZero() && !now.Before(s.ExpiresAt):
		return ReasonExpired
	case s.Phase == driver.Stopped && s.AutoDelete > 0 && !s.StoppedAt.IsZero() && !now.Before(s.StoppedAt.Add(s.AutoDelete)):
		return ReasonAutoDelete
	case s.Phase == driver.Running && s.AutoStop > 0 && !now.Before(activityOf(s).Add(s.AutoStop)):
		return ReasonAutoStop
	}
	return ""
}

// ruleForLocked is reapRule over what this control plane holds of the
// sandbox. A sandbox the scheduler preempted is stopped on its driver while it
// waits in its queue to run again, and autoDelete, which ends a sandbox stopped
// for good, is not asked of it; its ttl still is. It runs under the
// controller's lock.
func (c *Controller) ruleForLocked(s driver.State, now time.Time) string {
	rule := reapRule(s, now)
	if rule == ReasonAutoDelete && requeued(c.objects[s.ID]) {
		return ""
	}
	return rule
}

// activityOf is the instant the autoStop rule counts from: the stamped
// activity, or the creation of a sandbox that has never been touched, so a
// driver that stamps nothing does not hold a sandbox open forever.
func activityOf(s driver.State) time.Time {
	if s.LastActivityAt.IsZero() {
		return s.CreatedAt
	}
	return s.LastActivityAt
}

// RunReaper ticks every ReapInterval until ctx ends. Each tick runs only while
// the reaper lease is held, so exactly one writer enforces one environment's
// lifecycle.
func (c *Controller) RunReaper(ctx context.Context) {
	ticks, stop := c.clock.Ticker(c.reapInterval)
	defer stop()
	// The first tick runs at once rather than one interval in. It is the
	// start-up reconcile of design 005: desired state has just been read from
	// the store, and everything this environment holds is compared against
	// the driver before the process serves its first request.
	c.tick(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			c.tick(ctx)
		}
	}
}

// tick runs one pass while this replica holds the reaper lease.
func (c *Controller) tick(ctx context.Context) {
	held, err := c.lease.Acquire(ctx, ReaperLease, LeaseTTL)
	c.metrics.LeaseHeld(MetricLeaseReaper, err == nil && held)
	if err != nil {
		c.log.WarnContext(ctx, "reaper lease unavailable", "lease", ReaperLease, "err", err)
		return
	}
	if !held {
		return
	}
	if acted, err := c.Reap(ctx); err != nil {
		c.log.WarnContext(ctx, "reaper tick incomplete", "acted", acted, "err", err)
	}
}

// Reap applies the lifecycle rules once over every placeable environment and
// reports how many sandboxes it acted on. An environment below Ready is left
// alone, which is spec 021's rule: a data plane reporting nothing is not a
// data plane reporting an empty world.
func (c *Controller) Reap(ctx context.Context) (int, error) {
	acted := 0
	var failed error
	for _, environment := range c.placeable() {
		n, err := c.reapEnvironment(ctx, environment)
		acted += n
		failed = errors.Join(failed, err)
	}
	// The revocation list is swept once a tick rather than once an
	// environment: a row outlives the token it ends and nothing more, and
	// the tokens are the control plane's whichever environment ran them
	// (spec 010).
	if err := c.sweepRevocations(ctx, c.clock.Now()); err != nil {
		failed = errors.Join(failed, fmt.Errorf("reaper: %w", err))
	}
	// A volume the driver lost is Lost, read once a tick over every
	// environment, since a volume is the control plane's whichever
	// environment holds it (spec 019).
	if err := c.observeVolumes(ctx); err != nil {
		failed = errors.Join(failed, fmt.Errorf("reaper: %w", err))
	}
	// Retention is the store's own sweep and runs once a tick for the same
	// reason: its rows belong to the control plane, whichever environment
	// wrote them (spec 010).
	if c.retention != nil {
		if _, err := c.retention.Prune(ctx, c.clock.Now()); err != nil {
			failed = errors.Join(failed, fmt.Errorf("reaper: %w", err))
		}
	}
	return acted, failed
}

// reapEnvironment is one pass over one environment. A List that fails is no
// list rather than an empty one: an environment the controller cannot read
// reports nothing, and treating silence as emptiness would end every sandbox
// in it.
func (c *Controller) reapEnvironment(ctx context.Context, environment string) (int, error) {
	d, err := c.driverFor(environment)
	if err != nil {
		return 0, err
	}
	states, err := d.List(ctx, driver.Filter{})
	if err != nil {
		return 0, fmt.Errorf("reaper: reading the environment %s: %w", environment, err)
	}
	now := c.clock.Now()
	acted := 0
	var failed error
	// The deletes this pass finishes are the ones a previous act left
	// Deleting, read before this pass's own rules write any: a delete the
	// rules below start and cannot finish is retried at the next tick, not
	// twice in this one.
	cutShort := c.deleting(environment)
	for _, s := range states {
		if s.Pool {
			// A pool entry is not a sandbox: nobody owns it, it carries no
			// deadline, and its lifecycle is the refill loop's (spec 020).
			// The rules are not asked of it at all, so a driver that
			// stamped a deadline on an entry cannot have it ended by a rule
			// that was never meant to see it.
			continue
		}
		c.mu.Lock()
		rule := c.ruleForLocked(s, now)
		c.mu.Unlock()
		if rule == "" {
			done, err := c.recordEnd(ctx, s)
			if err != nil {
				failed = errors.Join(failed, fmt.Errorf("reaper: recording the end of %s: %w", s.ID, err))
			}
			if done {
				acted++
			}
			// The token rule is last in design 005's table and first match
			// wins, so it is asked only of a sandbox no deadline rule
			// claimed: a sandbox about to be deleted is not one whose
			// identity is worth renewing.
			done, err = c.enforceToken(ctx, s, now)
			if err != nil {
				failed = errors.Join(failed, fmt.Errorf("reaper: %s on %s: %w", ruleToken, s.ID, err))
			}
			if done {
				acted++
			}
			continue
		}
		done, err := c.enforce(ctx, environment, s.ID, rule, now)
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("reaper: %s on %s: %w", rule, s.ID, err))
			continue
		}
		if done {
			c.log.InfoContext(ctx, "reaper ended a sandbox", "sandbox", s.ID, "reason", rule)
			acted++
		}
	}
	finished, err := c.finishDeletes(ctx, cutShort)
	acted += finished
	failed = errors.Join(failed, err)
	for _, id := range c.vanished(environment, states) {
		done, err := c.enforceLost(ctx, id, now)
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("reaper: %s on %s: %w", ReasonLost, id, err))
			continue
		}
		if done {
			acted++
		}
	}
	return acted, failed
}

// finishDeletes ends the sandboxes whose rows said Deleting when the pass
// began.
// A delete writes Deleting and then calls the driver, all under the
// controller's lock, so a Deleting row read under that lock is no delete in
// flight: it is one a driver failure, a restart or a writer handing off to
// another replica cut short (spec 076). The delete is run again, which deletes
// an object the driver still has and takes an absent one as already deleted,
// and then ends the identity, the ledger row and the row itself, each with the
// reason the row was written with. A row whose create the scheduler has in
// flight is the settle's to finish and is left alone.
func (c *Controller) finishDeletes(ctx context.Context, ids []string) (int, error) {
	finished := 0
	var failed error
	for _, id := range ids {
		done, err := c.finishDelete(ctx, id)
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("reaper: finishing the delete of %s: %w", id, err))
			continue
		}
		if done {
			c.log.InfoContext(ctx, "reaper finished a delete that was cut short", "sandbox", id)
			finished++
		}
	}
	return finished, failed
}

// deleting is every sandbox of one environment whose row says Deleting and
// whose create the scheduler does not have in flight, in id order.
func (c *Controller) deleting(environment string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var ids []string
	for id, obj := range c.objects {
		_, busy := c.realizing[id]
		if !busy && !c.isMoving(id) && obj.Status.Phase == PhaseDeleting && obj.Status.Environment == environment {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// finishDelete re-reads one Deleting row under the controller's lock and ends
// it, descendants first, as the delete that wrote it would have.
func (c *Controller) finishDelete(ctx context.Context, id string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	obj, held := c.objects[id]
	_, busy := c.realizing[id]
	if !held || busy || c.isMoving(id) || obj.Status.Phase != PhaseDeleting {
		return false, nil
	}
	if err := c.cascade(ctx, id); err != nil {
		return false, err
	}
	obj = clone(obj)
	return true, c.deleteOne(ctx, &obj)
}

// enforceToken is design 005's token rule: a live sandbox whose token has
// passed two thirds of its lifetime is re-minted, re-projected and the token
// it held revoked, in one act.
//
// A sandbox on its way out is left alone. Deleting is this control plane's
// own act in flight, and a Lost sandbox has no driver object to project into;
// recovery mints for that one.
func (c *Controller) enforceToken(ctx context.Context, state driver.State, now time.Time) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	obj, tracked := c.objects[state.ID]
	if !tracked || !rotatable(obj.Status) {
		return false, nil
	}
	// A create the loop has not settled holds the identity it was just
	// given, and its driver call may be in flight: a re-projection would
	// cross it.
	if c.creating(obj) {
		return false, nil
	}
	if !dueForRotation(obj.Status.TokenState, state.ExpiresAt, now) {
		return false, nil
	}
	return true, c.rotateLocked(ctx, obj)
}

// rotatable reports whether a sandbox its driver holds is one whose identity
// is renewed. A stopped sandbox is, and so is a failed one a start would take:
// its files and its record are intact, it starts again with what it holds, and
// a token that expired meanwhile would leave it unable to call back.
func rotatable(status v1.SandboxStatus) bool {
	switch status.Phase {
	case PhaseDeleting, PhaseLost, PhaseRecovering:
		return false
	case PhaseFailed:
		return restartable(status, true) == nil
	case driver.Pending, PhaseQueued, PhaseStarting, driver.Running, PhaseStopping, driver.Stopped:
		return true
	}
	return true
}

// enforce re-reads the candidate under the controller's lock and acts only
// while the same rule still matches the fresh state, so a sandbox touched or
// retimed between the list and the action keeps running.
func (c *Controller) enforce(ctx context.Context, environment, id, rule string, now time.Time) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	d, err := c.driverFor(environment)
	if err != nil {
		return false, err
	}
	// A sandbox being moved to a larger size is stopped for a moment by the
	// control plane itself. Its deadline rules are asked again at the next
	// tick, when the move has settled (spec 078).
	if c.isMoving(id) {
		return false, nil
	}
	state, err := d.Inspect(ctx, id)
	if errors.Is(err, driver.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if c.ruleForLocked(state, now) != rule {
		return false, nil
	}
	if rule == ReasonAutoStop {
		c.metrics.ReaperAction(rule, ActionStopped)
		return true, c.stopLocked(ctx, environment, id, rule)
	}
	c.metrics.ReaperAction(rule, ActionDeleted)
	return true, c.deleteLocked(ctx, environment, id, rule)
}

// recordEnd writes that a sandbox's workload ended, where the listed state says
// so and the record still has the sandbox running or on its way there: Stopped
// or Failed as its runtime reports it, with the exit code and the runtime's
// reason, or Exited where the runtime names none. That write is what gives back the owner's slot
// and the environment's capacity, and it wakes the scheduler for what waits
// behind them.
//
// The sandbox is read again under the controller's lock, and the end is
// written only where a reader of the sandbox is told of one: one the control
// plane is starting again has not ended, and one it is still creating is
// Pending to every reader, and its end is the create's own first read's to
// write. A Pending sandbox whose create returned is one that read did not
// find, and its end is written here. A sandbox its runtime no longer has is
// the lost rule's.
func (c *Controller) recordEnd(ctx context.Context, listed driver.State) (bool, error) {
	if !ended(listed.Phase) {
		return false, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	obj, tracked := c.objects[listed.ID]
	unread := obj.Status.Phase == driver.Pending && !placed(obj)
	if !tracked || (obj.Status.Phase != driver.Running && obj.Status.Phase != PhaseStarting && !unread) {
		return false, nil
	}
	d, err := c.driverFor(obj.Status.Environment)
	if err != nil {
		return false, err
	}
	state, err := d.Inspect(ctx, listed.ID)
	if errors.Is(err, driver.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if since := obj.Status.StoppedAt; obj.Status.Phase == PhaseStarting && !since.IsZero() && state.StoppedAt.Equal(since) {
		// The end the start began from: the runtime does not report the
		// start yet.
		return false, nil
	}
	read := c.present(clone(obj), state, d)
	if !ended(read.Status.Phase) {
		return false, nil
	}
	if state.Phase == driver.Stopped && state.ExitCode == nil {
		// The runtime was told to make this stop. Where the scheduler would
		// stop the sandbox now, it is a preemption whose write was lost,
		// and the scheduler's next pass finishes it.
		preempted, err := c.wouldPreempt(obj)
		if err != nil || preempted {
			return false, err
		}
	}
	if read.Status.Reason == "" {
		read.Status.Reason = ReasonExited
	}
	mutation := MutationStopped
	if read.Status.Phase == PhaseFailed {
		mutation = MutationFailed
	}
	if err := c.persist(ctx, read, mutation); err != nil {
		return false, err
	}
	c.log.InfoContext(ctx, "a sandbox's workload ended", "sandbox", listed.ID, "phase", read.Status.Phase, "reason", read.Status.Reason)
	return true, nil
}

// ended reports whether a phase is one a workload that ran and ended is in.
func ended(phase v1.SandboxPhase) bool {
	return phase == driver.Stopped || phase == PhaseFailed
}

// stopLocked stops the sandbox and records the phase the driver reports with
// the rule's reason. A driver object with no desired record is stopped all the
// same: the substrate is what the rules read, and there is no status to write.
func (c *Controller) stopLocked(ctx context.Context, environment, id, reason string) error {
	d, err := c.driverFor(environment)
	if err != nil {
		return err
	}
	if err := d.Stop(ctx, id); err != nil {
		return err
	}
	obj, tracked := c.objects[id]
	if !tracked {
		return nil
	}
	obj, err = c.refresh(ctx, obj)
	if err != nil {
		return err
	}
	obj.Status.Reason = reason
	return c.persist(ctx, obj, MutationStopped)
}

// deleteLocked writes the Deleting intent with its reason before it calls the
// driver, so a crash between the two leaves a record that names why, and
// removes the record once the object is gone.
//
// A deadline ends a tree the way a request does: the descendants go first,
// deepest generation before the one above it, each with reason Parent, so a
// sandbox never outlives the ancestor whose boundary it ran inside (spec 022).
func (c *Controller) deleteLocked(ctx context.Context, environment, id, reason string) error {
	obj, tracked := c.objects[id]
	if tracked {
		if err := c.cascade(ctx, id); err != nil {
			return err
		}
		intent := clone(obj)
		intent.Status.Phase = PhaseDeleting
		intent.Status.Reason = reason
		if err := c.persist(ctx, intent, MutationDeleting); err != nil {
			return err
		}
		obj = intent
		return c.deleteOne(ctx, &obj)
	}
	d, err := c.driverFor(environment)
	if err != nil {
		return err
	}
	if err := d.Delete(ctx, id); err != nil && !errors.Is(err, driver.ErrNotFound) {
		return err
	}
	c.forgetTouch(id)
	c.forgetLost(id)
	return nil
}

// Touch stamps activity on a sandbox, coalesced per sandbox: the first call
// reaches the driver and the calls inside TouchInterval after it do not, so an
// interactive session writes the substrate once an interval rather than once a
// keystroke. A suppressed call is dropped and not deferred, so the stamped
// activity lags the real activity by up to one interval.
func (c *Controller) Touch(ctx context.Context, id string) error {
	if !c.openTouchWindow(id) {
		return nil
	}
	d, err := c.driverOf(id)
	if err != nil {
		return err
	}
	return d.Touch(ctx, id)
}

// openTouchWindow reports whether this touch is the one that reaches the
// driver and, when it is, closes the window for TouchInterval. The window
// closes before the driver call, so a driver that fails every touch is asked
// no more often than one that succeeds.
func (c *Controller) openTouchWindow(id string) bool {
	c.touchMu.Lock()
	defer c.touchMu.Unlock()
	now := c.clock.Now()
	if next, ok := c.touched[id]; ok && now.Before(next) {
		return false
	}
	c.touched[id] = now.Add(c.touchInterval)
	return true
}

// forgetTouch drops a deleted sandbox's window, so the map holds one entry per
// sandbox that still exists.
func (c *Controller) forgetTouch(id string) {
	c.touchMu.Lock()
	defer c.touchMu.Unlock()
	delete(c.touched, id)
}

// logger is the reaper's log: an operator sees every sandbox it ends and every
// tick it could not finish.
func logger(l *slog.Logger) *slog.Logger {
	if l == nil {
		return slog.Default()
	}
	return l
}
