// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	v1 "latere.ai/x/cella/manifest/v1"
	driver "latere.ai/x/cella/runtime"
)

// The recovery backoff of design 005: the first recreation waits half a
// minute and each one after it waits twice as long, to eight minutes.
const (
	recoveryFloor   = 30 * time.Second
	recoveryCeiling = 8 * time.Minute
)

// recoveryBackoff is how long the nth recreation of one sandbox waits. An
// unbounded loop against a driver that refuses every create is a load
// generator, and a fixed delay is one that never gives the driver room.
func recoveryBackoff(attempt int) time.Duration {
	wait := recoveryFloor
	for range attempt - 1 {
		wait *= 2
		if wait >= recoveryCeiling {
			return recoveryCeiling
		}
	}
	return wait
}

// vanished is the lost rule's input: the desired sandboxes of this environment
// with no counterpart in what the driver just listed, or with one the driver
// itself reports Lost: a native main process that ended with the server that
// started it, or a workspace claim whose volume is gone.
//
// A sandbox in Pending, Queued, Failed or Deleting is never lost. Pending and
// Queued have not reached the driver, Failed never will, and Deleting is this
// control plane's own act in flight. That is the hosted reaper's terminal probe restated: a
// sandbox the platform itself ended is not one the data plane lost.
func (c *Controller) vanished(environment string, states []driver.State) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	observed := make(map[string]struct{}, len(states))
	for _, s := range states {
		if s.Phase != driver.Lost {
			observed[s.ID] = struct{}{}
		}
	}
	var out []string
	for id, obj := range c.objects {
		if obj.Status.Environment != environment {
			continue
		}
		if _, held := observed[id]; held {
			// It is back, or it never went: whatever was counted against it
			// is not owed any more.
			delete(c.lost, id)
			delete(c.retry, id)
			delete(c.attempts, id)
			continue
		}
		if !canBeLost(obj.Status.Phase) {
			continue
		}
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// canBeLost reports whether a phase can become Lost.
func canBeLost(phase v1.SandboxPhase) bool {
	switch phase {
	case driver.Pending, PhaseQueued, PhaseFailed, PhaseDeleting:
		return false
	case PhaseStarting, driver.Running, PhaseStopping, driver.Stopped, PhaseLost, PhaseRecovering:
		return true
	}
	return true
}

// enforceLost re-reads one candidate under the controller's lock and acts only
// while the driver still does not have it, or still reports it Lost.
//
// The list is read without the lock, so a create can complete between the list
// and the rule. Only ErrNotFound and a read that says Lost confirm a sandbox
// is lost. Anything else leaves it alone, because recreating a sandbox that
// exists would run it twice, and because the lost record ends its usage.
func (c *Controller) enforceLost(ctx context.Context, id string, now time.Time) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	obj, tracked := c.objects[id]
	if !tracked || !canBeLost(obj.Status.Phase) {
		return false, nil
	}
	d, err := c.driverFor(obj.Status.Environment)
	if err != nil {
		return false, err
	}
	state, err := d.Inspect(ctx, id)
	switch {
	case err == nil && state.Phase != driver.Lost:
		delete(c.lost, id)
		return false, nil
	case err != nil && !errors.Is(err, driver.ErrNotFound):
		return false, err
	}
	if c.recovers {
		return c.recoverLocked(ctx, obj, d, err == nil, now)
	}
	return c.graceLocked(ctx, obj, now)
}

// graceLocked is the lost rule without a durable store: the sandbox is marked
// Lost on the tick that first missed it and deleted once the grace has passed.
//
// The grace is counted in this process because the intent it protects also
// lives in this process. A control plane that restarts has no desired state to
// recover from, which is what the start-up log says out loud.
func (c *Controller) graceLocked(ctx context.Context, obj v1.Sandbox, now time.Time) (bool, error) {
	id := obj.Status.ID
	since, marked := c.lost[id]
	if !marked {
		c.lost[id] = now
		if !SandboxLifecycle.Can(obj.Status.Phase, PhaseLost) {
			return false, nil
		}
		obj.Status.Phase = PhaseLost
		obj.Status.Reason = ReasonLost
		return false, c.persist(ctx, obj, MutationLost)
	}
	if now.Before(since.Add(c.lostGrace)) {
		return false, nil
	}
	c.log.InfoContext(ctx, "reaper ended a lost sandbox", "sandbox", id, "reason", ReasonLost,
		"grace", c.lostGrace)
	c.metrics.ReaperAction(ReasonLost, ActionDeleted)
	return true, c.deleteLocked(ctx, obj.Status.Environment, id, ReasonLost)
}

// recoverLocked is the lost rule with a durable store: the sandbox is marked
// Lost, then Recovering, and recreated by the create order with the same id,
// name, labels, annotations and lifecycle.
//
// The annotations and the labels never left: they are the desired state this
// recreation is made from, and so are the volumes it was bound to, which the
// recreation mounts again.
//
// remains says the driver still holds something of the sandbox, which it
// reports Lost. That is removed first: a create over it would take it for the
// sandbox already made and leave it as lost as it was.
func (c *Controller) recoverLocked(ctx context.Context, obj v1.Sandbox, d driver.Driver, remains bool, now time.Time) (bool, error) {
	id := obj.Status.ID
	if next, waiting := c.retry[id]; waiting && now.Before(next) {
		return false, nil
	}
	if SandboxLifecycle.Can(obj.Status.Phase, PhaseLost) {
		obj.Status.Phase = PhaseLost
		obj.Status.Reason = ReasonLost
		if err := c.persist(ctx, obj, MutationLost); err != nil {
			return false, err
		}
	}
	attempt := c.attempts[id] + 1
	if attempt > c.recoveryAttempts {
		obj.Status.Phase = PhaseFailed
		obj.Status.Reason = ReasonRecoveryExhausted
		c.log.WarnContext(ctx, "recovery exhausted", "sandbox", id, "attempts", c.recoveryAttempts)
		c.metrics.RecoveryAttempt(MetricExhausted)
		delete(c.retry, id)
		delete(c.attempts, id)
		delete(c.lost, id)
		return true, c.persist(ctx, obj, MutationFailed)
	}
	if remains {
		if err := d.Delete(ctx, id); err != nil && !errors.Is(err, driver.ErrNotFound) {
			c.attempts[id] = attempt
			c.retry[id] = now.Add(recoveryBackoff(attempt))
			return false, fmt.Errorf("removing what the environment holds of the lost sandbox: %w", err)
		}
	}
	// A volume the sandbox is bound to that is gone, failed or lost took
	// its content with it, so the sandbox is not recreated without it: it
	// fails with VolumeMissing and the volume is named (spec 005).
	if _, err := c.volumesReadyLocked(obj); err != nil {
		obj.Status.Phase = PhaseFailed
		obj.Status.Reason = ReasonVolumeMissing
		obj.Status.Conditions = setCondition(obj.Status.Conditions, volumesUnavailable(err, now))
		c.log.WarnContext(ctx, "recovery found a volume missing", "sandbox", id, "err", err)
		delete(c.retry, id)
		delete(c.attempts, id)
		delete(c.lost, id)
		return true, c.persist(ctx, obj, MutationFailed)
	}
	obj.Status.Phase = PhaseRecovering
	obj.Status.Reason = ReasonLost
	if err := c.persist(ctx, obj, MutationRecovering); err != nil {
		return false, err
	}
	// The attempt is counted once the store holds it: a store that does not
	// answer is no failure of the environment, and it uses up none of them.
	c.attempts[id] = attempt
	lifecycle, err := c.lifecycleFor(obj)
	if err != nil {
		return false, err
	}
	// A create that finds the id already stamped adopts the object rather
	// than making a second one, which is the idempotence of design 005's
	// create order against a crash between the driver call and the write.
	// The boundary is put back in a gateway before the driver is asked, as
	// on create (spec 018): a recovered sandbox runs inside the same map.
	boundary, err := c.pushEgress(ctx, &obj)
	if err != nil {
		c.retry[id] = now.Add(recoveryBackoff(attempt))
		return false, fmt.Errorf("pushing the boundary: %w", err)
	}
	obj.Status.Secrets = boundary.Secrets
	obj.Status.Conditions = setCondition(obj.Status.Conditions, c.egressCondition(obj.Status.Environment, boundary.Map, boundary.Held, now))
	// The recreated sandbox carries a newly minted identity and the one it
	// held is revoked, so a copy of the lost sandbox that is still running
	// somewhere speaks for nobody (spec 006).
	previous := obj.Status.TokenState
	token, state, err := c.mintToken(ctx, obj)
	if err != nil {
		c.retry[id] = now.Add(recoveryBackoff(attempt))
		return false, err
	}
	_, err = d.Create(ctx, specOf(obj, lifecycle, c.egressSpec(c.sandboxEnvironment(obj), boundary.Map), boundary.Env, token))
	switch {
	case errors.Is(err, driver.ErrAlreadyExists):
		// The driver had the sandbox after all and adopted it, which means
		// it is running with the token it was created with. The new one is
		// projected into it before the old one is ended, so the workload is
		// never left holding a revoked token.
		if state != nil {
			if err := d.Update(ctx, id, driver.Change{Token: []byte(token)}); err != nil {
				c.retry[id] = now.Add(recoveryBackoff(attempt))
				return false, errors.Join(fmt.Errorf("re-projecting the token into the adopted %s: %w", id, err),
					c.revokeToken(ctx, state))
			}
		}
	case err != nil:
		c.retry[id] = now.Add(recoveryBackoff(attempt))
		return false, errors.Join(fmt.Errorf("recreating the sandbox: %w", err), c.revokeToken(ctx, state))
	default:
		// An adopted sandbox kept the environment it had; one created
		// again took this one.
		handedEnv(&obj, boundary.Env)
	}
	if state != nil {
		obj.Status.TokenState = state
	}
	delete(c.retry, id)
	delete(c.attempts, id)
	delete(c.lost, id)
	obj, err = c.refresh(ctx, obj)
	c.log.InfoContext(ctx, "recovered a lost sandbox", "sandbox", id, "attempt", attempt, "phase", obj.Status.Phase)
	c.metrics.RecoveryAttempt(MetricRecovered)
	return true, errors.Join(err, c.persist(ctx, obj, MutationRecovered), c.revokeToken(ctx, previous))
}

// forgetLost drops a deleted sandbox's lost bookkeeping, so the maps hold one
// entry per sandbox that still exists.
func (c *Controller) forgetLost(id string) {
	delete(c.lost, id)
	delete(c.retry, id)
	delete(c.attempts, id)
}
