// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	v1 "latere.ai/x/cella/manifest/v1"
	driver "latere.ai/x/cella/runtime"
	"latere.ai/x/cella/runtime/native"
)

// durableStore is design 010's store as the controller reads it: one row per
// object with the mutation that wrote it. The adapters of internal/store are
// the real ones; this is the contract, so a controller test states what it
// needs from a store and not how Postgres holds it.
type durableStore struct {
	mu      sync.Mutex
	objects map[string]v1.Sandbox
	journal []journalRow

	durable             bool
	writeErr, removeErr error
	// live refuses a write under an ended context, as a database connection
	// does, where the zero store takes any context.
	live bool
}

type journalRow struct{ object, mutation string }

func newDurable(durable bool) *durableStore {
	return &durableStore{objects: map[string]v1.Sandbox{}, durable: durable}
}

func (s *durableStore) Load() (map[string]v1.Sandbox, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.objects), nil
}

func (s *durableStore) Save(objects map[string]v1.Sandbox) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects = maps.Clone(objects)
	return nil
}

func (s *durableStore) Close() error  { return nil }
func (s *durableStore) Durable() bool { return s.durable }
func (s *durableStore) Write(ctx context.Context, obj v1.Sandbox, mutation string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writeErr != nil {
		return s.writeErr
	}
	if s.live && ctx.Err() != nil {
		return ctx.Err()
	}
	s.objects[obj.Status.ID] = obj
	s.journal = append(s.journal, journalRow{obj.Status.ID, mutation})
	return nil
}

func (s *durableStore) Remove(ctx context.Context, id, mutation string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.removeErr != nil {
		return s.removeErr
	}
	if s.live && ctx.Err() != nil {
		return ctx.Err()
	}
	delete(s.objects, id)
	s.journal = append(s.journal, journalRow{id, mutation})
	return nil
}

// mutations is one object's journal in the order it was written.
func (s *durableStore) mutations(id string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, row := range s.journal {
		if row.object == id {
			out = append(out, row.mutation)
		}
	}
	return out
}

// recovering opens a controller over the durable store and a fake driver.
func recovering(t *testing.T, durable bool, o Options) (*Controller, *fakeDriver, *fakeClock, *durableStore) {
	t.Helper()
	st := newDurable(durable)
	o.Store = st
	c, d, clock := newFake(t, o)
	return c, d, clock, st
}

// vanish removes the driver's object without telling the controller, which is
// a node drain, an operator with a shell, or a cluster that evicted a pod.
func vanish(d *fakeDriver, id string) {
	d.set(func(d *fakeDriver) {
		delete(d.states, id)
		d.order = slices.DeleteFunc(d.order, func(other string) bool { return other == id })
	})
}

// TestLostForVanishedSandbox is the hosted reaper's
// TestReaperEmitsLostForVanishedSandbox restated: there, a sandbox missing from
// this sweep and present in the last one was lost; here the desired record is
// the baseline, which is what a store buys and why the rule waited for one.
func TestLostForVanishedSandbox(t *testing.T) {
	c, d, _, st := recovering(t, false, Options{})
	obj := created(t, c, "work")
	id := obj.Status.ID
	vanish(d, id)

	if _, err := c.Reap(t.Context()); err != nil {
		t.Fatalf("the tick failed: %v", err)
	}
	got, err := c.Get(t.Context(), id, "alice")
	if err != nil {
		t.Fatalf("the desired record went with the driver's object: %v", err)
	}
	if got.Status.Phase != PhaseLost || got.Status.Reason != ReasonLost {
		t.Fatalf("the vanished sandbox is %s/%s, want Lost/Lost", got.Status.Phase, got.Status.Reason)
	}
	if last := st.mutations(id); len(last) == 0 || last[len(last)-1] != MutationLost {
		t.Fatalf("the journal of the vanished sandbox is %v", last)
	}
}

// TestLostSuppressedForEndedSandbox is the hosted reaper's
// TestReaperSuppressesLostWhenProbeMatches restated: there, a sandbox with a
// recent terminal audit was not reported lost; here a phase the control plane
// itself wrote is what says the sandbox was ended rather than lost. A Deleting
// one whose object is already gone is a delete cut short between the driver
// and the row, and the reaper finishes it rather than keeping it (spec 076).
func TestLostSuppressedForEndedSandbox(t *testing.T) {
	for _, phase := range []v1.SandboxPhase{driver.Pending, PhaseFailed, PhaseDeleting} {
		t.Run(string(phase), func(t *testing.T) {
			c, d, _, st := recovering(t, false, Options{})
			obj := created(t, c, "work")
			id := obj.Status.ID
			vanish(d, id)
			c.mu.Lock()
			ended := c.objects[id]
			ended.Status.Phase = phase
			c.objects[id] = ended
			c.mu.Unlock()

			if _, err := c.Reap(t.Context()); err != nil {
				t.Fatalf("the tick failed: %v", err)
			}
			if slices.Contains(st.mutations(id), MutationLost) {
				t.Errorf("a %s sandbox was reported lost", phase)
			}
			got, err := c.Get(t.Context(), id, "alice")
			if phase == PhaseDeleting {
				if !errors.Is(err, ErrNotFound) {
					t.Fatalf("a Deleting sandbox whose object is gone was kept: %v", err)
				}
				if last := st.mutations(id); len(last) == 0 || last[len(last)-1] != MutationDeleted {
					t.Errorf("the finished delete's journal is %v", last)
				}
				return
			}
			if err != nil {
				t.Fatalf("the record went: %v", err)
			}
			if got.Status.Phase != phase {
				t.Fatalf("a %s sandbox was moved to %s", phase, got.Status.Phase)
			}
		})
	}
}

// TestLostRevalidatesBeforeActing: the list is read without the controller's
// lock, so a create can land between the list and the rule. Only a driver that
// reports the object gone confirms a sandbox is lost; anything else leaves it,
// because recreating a sandbox that exists would run it twice.
func TestLostRevalidatesBeforeActing(t *testing.T) {
	c, d, _, st := recovering(t, true, Options{})
	obj := created(t, c, "work")
	id := obj.Status.ID
	// The object is not in the list this tick and is there when the rule
	// re-reads it, which is what a create finishing in between looks like.
	d.set(func(d *fakeDriver) { d.order = nil })

	if _, err := c.Reap(t.Context()); err != nil {
		t.Fatalf("the tick failed: %v", err)
	}
	got, err := c.Get(t.Context(), id, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase == PhaseLost || got.Status.Phase == PhaseRecovering {
		t.Fatalf("a sandbox the driver still has was declared %s", got.Status.Phase)
	}
	if m := st.mutations(id); slices.Contains(m, MutationLost) || slices.Contains(m, MutationRecovering) {
		t.Fatalf("the journal reports a sandbox that never went: %v", m)
	}
}

// TestLostRevalidationReportsADriverFailure: an Inspect that fails for any
// other reason is not evidence of anything, so the tick reports it and acts on
// nothing.
func TestLostRevalidationReportsADriverFailure(t *testing.T) {
	c, d, _, st := recovering(t, false, Options{})
	obj := created(t, c, "work")
	id := obj.Status.ID
	vanish(d, id)
	boom := errors.New("the driver is unreachable")
	d.set(func(d *fakeDriver) { d.inspectErr = boom })

	if _, err := c.Reap(t.Context()); !errors.Is(err, boom) {
		t.Fatalf("the tick returned %v, want the driver's failure", err)
	}
	if slices.Contains(st.mutations(id), MutationLost) {
		t.Error("a sandbox was reported lost on a driver that did not answer")
	}
}

// TestLostGraceReaps is the rule without a durable store: the sandbox is Lost
// at once and deleted once the grace has passed, and not one tick before.
func TestLostGraceReaps(t *testing.T) {
	const grace = 10 * time.Minute
	c, d, clock, st := recovering(t, false, Options{LostGrace: grace})
	obj := created(t, c, "work")
	id := obj.Status.ID
	vanish(d, id)

	if _, err := c.Reap(t.Context()); err != nil {
		t.Fatal(err)
	}
	clock.Advance(grace - time.Second)
	if acted, err := c.Reap(t.Context()); err != nil || acted != 0 {
		t.Fatalf("the sandbox was ended one second before its grace: acted=%d err=%v", acted, err)
	}
	if _, err := c.Get(t.Context(), id, "alice"); err != nil {
		t.Fatalf("the record went inside the grace: %v", err)
	}
	clock.Advance(time.Second)
	acted, err := c.Reap(t.Context())
	if err != nil || acted != 1 {
		t.Fatalf("the grace passed and the sandbox was not ended: acted=%d err=%v", acted, err)
	}
	if _, err := c.Get(t.Context(), id, "alice"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the lost record outlived its grace: %v", err)
	}
	want := []string{MutationCreated, MutationStatus, MutationStarted, MutationLost, MutationDeleting, MutationDeleted}
	if got := st.mutations(id); !slices.Equal(got, want) {
		t.Fatalf("the journal reads %v, want %v", got, want)
	}
}

// TestRecoveryRecreates is the rule with a durable store: the sandbox is Lost,
// then Recovering, then recreated with the same id, name and labels.
func TestRecoveryRecreates(t *testing.T) {
	c, d, _, st := recovering(t, true, Options{})
	obj := created(t, c, "work")
	id := obj.Status.ID
	vanish(d, id)

	acted, err := c.Reap(t.Context())
	if err != nil || acted != 1 {
		t.Fatalf("the lost sandbox was not recovered: acted=%d err=%v", acted, err)
	}
	state, err := d.Inspect(t.Context(), id)
	if err != nil {
		t.Fatalf("the driver does not have the recovered sandbox: %v", err)
	}
	if state.ID != id || state.Name != obj.Metadata.Name || state.Owner != "alice" ||
		!maps.Equal(state.Labels, obj.Metadata.Labels) {
		t.Fatalf("the recovered object is %+v, want the id, name, owner and labels of %+v", state, obj)
	}
	got, err := c.Get(t.Context(), id, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != driver.Running {
		t.Fatalf("the recovered sandbox is %s, want Running", got.Status.Phase)
	}
	want := []string{MutationLost, MutationRecovering, MutationRecovered}
	if got := st.mutations(id); !slices.Equal(got[len(got)-3:], want) {
		t.Fatalf("the journal reads %v, want it to end %v", got, want)
	}
}

// adopting is a driver whose Create reports that the object is already there,
// which is a second writer that got to it first. Design 005's create order
// adopts such an object rather than making a second one. It answers that way
// once armed, so the sandbox the case starts from is created normally.
type adopting struct {
	*fakeDriver
	err   error
	armed *bool
}

func (d adopting) Create(ctx context.Context, s driver.CreateSpec) (driver.Ref, error) {
	if d.err != nil {
		return driver.Ref{}, d.err
	}
	if _, err := d.fakeDriver.Create(ctx, s); err != nil {
		return driver.Ref{}, err
	}
	if d.armed != nil && *d.armed {
		return driver.Ref{ID: s.ID}, driver.ErrAlreadyExists
	}
	return driver.Ref{ID: s.ID}, nil
}

// withDriver opens a controller over one driver of the test's choosing.
func withDriver(t *testing.T, st Store, d driver.Driver, clock *fakeClock, o Options) *Controller {
	t.Helper()
	o.Store, o.Driver, o.Clock, o.Environment, o.Log = st, d, clock, "default", slog.New(slog.DiscardHandler)
	c, err := Open(t.Context(), o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// TestRecoveryAdopts: a create that finds the object already stamped is an
// adoption, so a recovery racing a second writer leaves one sandbox running
// and not two.
func TestRecoveryAdopts(t *testing.T) {
	clock := newClock()
	fake := newDriver(clock)
	st := newDurable(true)
	armed := false
	c := withDriver(t, st, adopting{fakeDriver: fake, armed: &armed}, clock, Options{})
	obj := created(t, c, "work")
	id := obj.Status.ID
	vanish(fake, id)
	armed = true

	acted, err := c.Reap(t.Context())
	if err != nil || acted != 1 {
		t.Fatalf("an adopted object was not a recovery: acted=%d err=%v", acted, err)
	}
	got, err := c.Get(t.Context(), id, "alice")
	if err != nil || got.Status.Phase != driver.Running {
		t.Fatalf("the adopted sandbox is %+v: %v", got.Status, err)
	}
}

// TestRecoveryExhausts: recreations back off and end in Failed with reason
// RecoveryExhausted, so a driver that refuses every create is not a loop.
func TestRecoveryExhausts(t *testing.T) {
	clock := newClock()
	fake := newDriver(clock)
	st := newDurable(true)
	refuses := errors.New("the driver refuses to create")
	c := withDriver(t, st, adopting{fakeDriver: fake, err: refuses}, clock, Options{RecoveryAttempts: 2})
	// The sandbox is desired and the driver never had it, which is what a
	// recovery against a failing driver looks like from the second tick on.
	obj := workspace()
	obj.Status = v1.SandboxStatus{ID: "sbx_exhausted", Owner: "alice", Environment: "default", Phase: driver.Running}
	c.mu.Lock()
	c.objects[obj.Status.ID] = obj
	c.mu.Unlock()

	for attempt := range 2 {
		if _, err := c.Reap(t.Context()); !errors.Is(err, refuses) {
			t.Fatalf("attempt %d returned %v, want the driver's failure", attempt+1, err)
		}
		got, err := c.Get(t.Context(), obj.Status.ID, "alice")
		if err != nil || got.Status.Phase != PhaseRecovering {
			t.Fatalf("attempt %d left %s: %v", attempt+1, got.Status.Phase, err)
		}
		// The next attempt waits out the backoff of design 005.
		clock.Advance(recoveryCeiling)
	}
	acted, err := c.Reap(t.Context())
	if err != nil || acted != 1 {
		t.Fatalf("the attempts were not exhausted: acted=%d err=%v", acted, err)
	}
	got, err := c.Get(t.Context(), obj.Status.ID, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != PhaseFailed || got.Status.Reason != ReasonRecoveryExhausted {
		t.Fatalf("the exhausted sandbox is %s/%s, want Failed/RecoveryExhausted", got.Status.Phase, got.Status.Reason)
	}
}

// TestRecoveryWaitsOutTheBackoff: a tick inside the backoff does not ask the
// driver again, which is what keeps a failing environment from being asked
// once per tick forever.
func TestRecoveryWaitsOutTheBackoff(t *testing.T) {
	clock := newClock()
	fake := newDriver(clock)
	st := newDurable(true)
	refuses := errors.New("the driver refuses to create")
	c := withDriver(t, st, adopting{fakeDriver: fake, err: refuses}, clock, Options{})
	obj := workspace()
	obj.Status = v1.SandboxStatus{ID: "sbx_backoff", Owner: "alice", Environment: "default", Phase: driver.Running}
	c.mu.Lock()
	c.objects[obj.Status.ID] = obj
	c.mu.Unlock()

	if _, err := c.Reap(t.Context()); !errors.Is(err, refuses) {
		t.Fatalf("the first attempt returned %v", err)
	}
	before := len(st.mutations(obj.Status.ID))
	clock.Advance(recoveryFloor - time.Second)
	if _, err := c.Reap(t.Context()); err != nil {
		t.Fatalf("a tick inside the backoff returned %v", err)
	}
	if after := len(st.mutations(obj.Status.ID)); after != before {
		t.Fatalf("a tick inside the backoff wrote %d mutation(s)", after-before)
	}
	if got := recoveryBackoff(9); got != recoveryCeiling {
		t.Fatalf("the ninth backoff is %s, want the ceiling %s", got, recoveryCeiling)
	}
}

// TestAStoreThatDoesNotAnswerUsesUpNoAttempt: the lost rule writes what it is
// about to do before it asks the driver, so with the store gone nothing is
// recreated and nothing is reported lost. The ticks that found the store gone
// are not attempts, so the sandbox still recovers once the store answers.
func TestAStoreThatDoesNotAnswerUsesUpNoAttempt(t *testing.T) {
	c, d, clock, st := recovering(t, true, Options{RecoveryAttempts: 3})
	obj := created(t, c, "work")
	id := obj.Status.ID
	gone := errors.New("the store is unreachable")
	answers := func(err error) {
		st.mu.Lock()
		defer st.mu.Unlock()
		st.writeErr = err
	}
	vanish(d, id)
	answers(gone)
	if _, err := c.Reap(t.Context()); !errors.Is(err, gone) {
		t.Fatalf("the tick returned %v, want the store's failure", err)
	}
	if got, _ := c.Get(t.Context(), id, "alice"); got.Status.Phase == PhaseLost {
		t.Error("a sandbox was reported lost and the store does not hold it")
	}

	// The first attempt is refused by the environment, so the row says
	// Recovering while the store is gone again.
	answers(nil)
	d.set(func(d *fakeDriver) { d.createErr = errors.New("no room") })
	if _, err := c.Reap(t.Context()); err == nil {
		t.Fatal("the recreation was refused and the tick reported nothing")
	}
	d.set(func(d *fakeDriver) { d.createErr = nil })
	answers(gone)
	creates := d.createdCount()
	for range 2 {
		clock.Advance(recoveryCeiling)
		if _, err := c.Reap(t.Context()); !errors.Is(err, gone) {
			t.Fatalf("the tick returned %v, want the store's failure", err)
		}
	}
	if n := d.createdCount(); n != creates {
		t.Errorf("the driver was asked %d time(s) for a sandbox the store could not record", n-creates)
	}
	answers(nil)
	clock.Advance(recoveryCeiling)
	if _, err := c.Reap(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, err := c.Get(t.Context(), id, "alice"); err != nil || got.Status.Phase != driver.Running {
		t.Fatalf("the sandbox is %s %s after the store came back: %v", got.Status.Phase, got.Status.Reason, err)
	}
}

// lose has the driver report a sandbox Lost and go on listing it, which is a
// cluster where the volume behind the workspace claim is gone.
func lose(d *fakeDriver, id string) {
	endWorkload(d, id, driver.Lost, "ClaimLost", nil)
}

// TestASandboxReportedLostIsReapedAfterTheGrace: a sandbox its driver lists
// and reports Lost is Lost on the tick that finds it, with one record however
// many ticks follow, and is deleted with what the driver holds of it once the
// grace has passed and not one second before.
func TestASandboxReportedLostIsReapedAfterTheGrace(t *testing.T) {
	const grace = 10 * time.Minute
	c, d, clock, st := recovering(t, false, Options{LostGrace: grace})
	id := created(t, c, "work").Status.ID
	lose(d, id)

	reap(t, c, 1)
	if got := read(t, c, id).Status; got.Phase != PhaseLost || got.Reason != ReasonLost {
		t.Fatalf("a sandbox its driver reports Lost is recorded %s/%s, want Lost/Lost", got.Phase, got.Reason)
	}
	clock.Advance(grace / 2)
	reap(t, c, 1)
	clock.Advance(grace/2 - time.Second)
	reap(t, c, 1)
	if got := read(t, c, id).Status.Phase; got != PhaseLost || st.count(id, MutationLost) != 1 {
		t.Fatalf("one second before the grace the record says %s; journal %v", got, st.mutations(id))
	}
	clock.Advance(time.Second)
	reap(t, c, 1)
	if _, err := c.Get(t.Context(), id, "alice"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the lost record outlived its grace: %v", err)
	}
	if _, err := d.Inspect(t.Context(), id); !errors.Is(err, driver.ErrNotFound) {
		t.Fatalf("what the driver held of the lost sandbox outlived its record: %v", err)
	}
	want := []string{MutationCreated, MutationStatus, MutationStarted, MutationLost, MutationDeleting, MutationDeleted}
	if got := st.mutations(id); !slices.Equal(got, want) {
		t.Fatalf("the journal reads %v, want %v", got, want)
	}
}

// TestASandboxReportedLostIsRecovered: with a durable store, what the driver
// still holds of a sandbox it reports Lost is removed and the sandbox is made
// again under its id. The record names the identity the new workload was
// given, and the lost one's is revoked.
func TestASandboxReportedLostIsRecovered(t *testing.T) {
	clock := newClock()
	st, tokens, fake := newDurable(true), newTokens(clock, time.Hour), newDriver(clock)
	c := withDriver(t, st, existing{fake}, clock, Options{Tokens: tokens})
	id := created(t, c, "work").Status.ID
	before := *st.objects[id].Status.TokenState
	lose(fake, id)

	reap(t, c, 3)
	after := read(t, c, id).Status
	if after.Phase != driver.Running || fake.state(id).Phase != driver.Running {
		t.Fatalf("the record says %s and the driver %s, want both Running; journal %v", after.Phase, fake.state(id).Phase, st.mutations(id))
	}
	want := []string{MutationCreated, MutationStatus, MutationStarted, MutationLost, MutationRecovering, MutationRecovered}
	if got := st.mutations(id); !slices.Equal(got, want) {
		t.Fatalf("the journal reads %v, want %v", got, want)
	}
	stored := st.objects[id].Status.TokenState
	if stored.JTI == before.JTI || fake.tokenOf(id) != "token-"+stored.JTI {
		t.Fatalf("the record names %s and the workload holds %q", stored.JTI, fake.tokenOf(id))
	}
	if _, revoked, _ := tokens.read(); !slices.Equal(revoked, []string{before.JTI}) {
		t.Fatalf("revoked %v, want the lost sandbox's %s", revoked, before.JTI)
	}
}

// TestALostSandboxTheDriverKeepsBacksOff: a driver that does not let go of
// what it reports Lost has failed the attempt. The next one waits out the
// backoff, one that finds the driver answering again recovers the sandbox,
// and a driver that never lets go ends it Failed with RecoveryExhausted.
func TestALostSandboxTheDriverKeepsBacksOff(t *testing.T) {
	for _, tc := range []struct {
		name    string
		answers bool
		phase   v1.SandboxPhase
		reason  string
	}{{"lets go at last", true, driver.Running, ""}, {"never lets go", false, PhaseFailed, ReasonRecoveryExhausted}} {
		t.Run(tc.name, func(t *testing.T) {
			clock := newClock()
			st, fake := newDurable(true), newDriver(clock)
			c := withDriver(t, st, existing{fake}, clock, Options{RecoveryAttempts: 2})
			id := created(t, c, "work").Status.ID
			lose(fake, id)
			stuck := errors.New("the claim is still attached")
			fake.set(func(d *fakeDriver) { d.deleteErr = stuck })

			if _, err := c.Reap(t.Context()); !errors.Is(err, stuck) {
				t.Fatalf("the tick returned %v, want the driver's failure", err)
			}
			clock.Advance(recoveryFloor - time.Second)
			reap(t, c, 1)
			if tc.answers {
				fake.set(func(d *fakeDriver) { d.deleteErr = nil })
			}
			clock.Advance(recoveryCeiling)
			if _, err := c.Reap(t.Context()); (err == nil) != tc.answers {
				t.Fatalf("the second attempt returned %v", err)
			}
			clock.Advance(recoveryCeiling)
			reap(t, c, 1)
			if got := read(t, c, id).Status; got.Phase != tc.phase || got.Reason != tc.reason || st.count(id, MutationLost) != 1 {
				t.Fatalf("the record says %s %q, want %s %q; journal %v", got.Phase, got.Reason, tc.phase, tc.reason, st.mutations(id))
			}
		})
	}
}

// TestASandboxBrieflyReportedLostIsLeftAlone: Lost ends a sandbox's usage, so
// one the driver lists Lost is written Lost only where the read under the
// controller's lock says so too. A driver that has it running again, or that
// does not answer, moves no record and removes nothing.
func TestASandboxBrieflyReportedLostIsLeftAlone(t *testing.T) {
	silent := errors.New("the driver is unreachable")
	for _, tc := range []struct {
		name string
		then func(d *fakeDriver, id string)
		want error
	}{
		{"it runs again", func(d *fakeDriver, id string) { endWorkload(d, id, driver.Running, "", nil) }, nil},
		{"the read fails", func(d *fakeDriver, _ string) { d.set(func(d *fakeDriver) { d.inspectErr = silent }) }, silent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, d, _, st := recovering(t, true, Options{})
			id := created(t, c, "work").Status.ID
			lose(d, id)
			before := st.mutations(id)
			d.set(func(f *fakeDriver) { f.onList = func() { tc.then(d, id) } })
			if _, err := c.Reap(t.Context()); !errors.Is(err, tc.want) {
				t.Fatalf("the tick returned %v, want %v", err, tc.want)
			}
			if got := read(t, c, id).Status.Phase; got != driver.Running || !slices.Equal(st.mutations(id), before) {
				t.Fatalf("the record says %s; journal %v, want nothing after %v", got, st.mutations(id), before)
			}
			if _, deletes, _ := d.acted(); len(deletes) != 0 {
				t.Fatalf("the driver was asked to delete %v", deletes)
			}
		})
	}
}

// TestAMainProcessLostWithItsServerKeepsItsFiles drives the pass over the
// native driver: a second driver opened on the files of one that ended without
// stopping its main process reports the sandbox Failed with reason Lost, with
// a database and without one. The end is recorded once, which ends the
// sandbox's usage, and no grace that passes deletes it or makes it again. Its
// files stay, and a start runs the command again on them.
func TestAMainProcessLostWithItsServerKeepsItsFiles(t *testing.T) {
	for _, durable := range []bool{true, false} {
		t.Run(fmt.Sprintf("durable=%t", durable), func(t *testing.T) {
			root, left := t.TempDir(), t.TempDir()
			first, err := native.New(root)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = first.Close() })
			clock, st := newClock(), newDurable(durable)
			c := withDriver(t, st, first, clock, Options{LostGrace: time.Minute})
			job := workspace()
			job.Spec.Command = []string{"sleep", "60"}
			obj, err := realized(t.Context(), c, job, "alice", 0)
			if err != nil {
				t.Fatal(err)
			}
			id := obj.Status.ID
			if err := os.WriteFile(filepath.Join(root, id, "workspace", "kept"), []byte("mine"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.CopyFS(left, os.DirFS(root)); err != nil {
				t.Fatal(err)
			}
			second, err := native.New(left)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = second.Close() })
			c.setDriver("default", second)

			for range 3 {
				reap(t, c, 1)
				clock.Advance(time.Hour)
			}
			if got := read(t, c, id).Status; got.Phase != PhaseFailed || got.Reason != ReasonLost || got.ExitCode != nil {
				t.Fatalf("the record says %s %q with exit code %v, want Failed Lost and none", got.Phase, got.Reason, got.ExitCode)
			}
			want := []string{MutationCreated, MutationStatus, MutationStarted, MutationFailed}
			if got := st.mutations(id); !slices.Equal(got, want) {
				t.Fatalf("the journal reads %v, want %v", got, want)
			}
			started, err := c.Start(t.Context(), id, 0)
			if err != nil || started.Status.Phase != driver.Running {
				t.Fatalf("the start answered %s: %v, want Running", started.Status.Phase, err)
			}
			if state, err := second.Inspect(t.Context(), id); err != nil || state.Phase != driver.Running {
				t.Fatalf("the driver reports %s after the start: %v", state.Phase, err)
			}
			if kept, err := os.ReadFile(filepath.Join(left, id, "workspace", "kept")); err != nil || string(kept) != "mine" {
				t.Fatalf("the workspace holds %q: %v, want the file written before the crash", kept, err)
			}
		})
	}
}

// TestTheLostRuleOverASnapshotStore: a store that is only a Store is no less
// a store for the lost rule, which reads the driver's list alone.
func TestTheLostRuleOverASnapshotStore(t *testing.T) {
	c, d, _ := newFake(t, Options{LostGrace: time.Minute})
	obj := created(t, c, "work")
	vanish(d, obj.Status.ID)
	if _, err := c.Reap(t.Context()); err != nil {
		t.Fatal(err)
	}
	got, err := c.Get(t.Context(), obj.Status.ID, "alice")
	if err != nil || got.Status.Phase != PhaseLost {
		t.Fatalf("the vanished sandbox is %+v: %v", got.Status, err)
	}
}

// TestRecoveryEndToEndOverNative drives the whole rule over the native driver
// with no fake in the way: a sandbox's workspace is deleted behind the
// controller's back, and the next tick has it running again under the same id.
func TestRecoveryEndToEndOverNative(t *testing.T) {
	d, err := native.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	st := newDurable(true)
	c, err := Open(t.Context(), Options{
		Store: st, Driver: d, Environment: "default",
		ReapInterval: 5 * time.Millisecond, Log: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	obj, err := realized(t.Context(), c, workspace(), "alice", 0)
	if err != nil {
		t.Fatal(err)
	}
	id := obj.Status.ID
	if err := d.Delete(t.Context(), id); err != nil {
		t.Fatalf("deleting the driver's object: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); c.RunReaper(ctx) }()
	defer func() { cancel(); <-done }()

	waitFor(t, "the lost sandbox to be recreated on the driver", func() bool {
		return slices.Contains(st.mutations(id), MutationRecovered)
	})
	state, err := d.Inspect(t.Context(), id)
	if err != nil {
		t.Fatalf("the driver does not have the recovered sandbox: %v", err)
	}
	got, err := c.Get(t.Context(), id, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != state.Phase {
		t.Fatalf("the record says %s and the driver says %s", got.Status.Phase, state.Phase)
	}
	if state.ID != id || state.Name != obj.Metadata.Name || !maps.Equal(state.Labels, obj.Metadata.Labels) {
		t.Fatalf("the recovered object is %+v, want the id, name and labels of %+v", state, obj)
	}
	want := []string{MutationLost, MutationRecovering, MutationRecovered}
	if got := st.mutations(id); len(got) < 3 || !slices.Equal(got[len(got)-3:], want) {
		t.Fatalf("the journal reads %v, want it to end %v", got, want)
	}
}

// hangUp is a driver whose create is where the loop stops: it ends the
// loop's context and answers what the Kubernetes driver answers then.
type hangUp struct {
	*fakeDriver
	cancel context.CancelFunc
}

func (d hangUp) Create(ctx context.Context, _ driver.CreateSpec) (driver.Ref, error) {
	d.cancel()
	return driver.Ref{}, ctx.Err()
}

// TestAStoppedLoopLeavesTheCreateToTheNext: a loop that stops while the
// driver creates writes nothing after the call. The row stays as the status
// write left it, placed with its boundary record and its identity, rather
// than Failed, and the next pass creates the sandbox from there and ends the
// identity the stopped pass minted.
func TestAStoppedLoopLeavesTheCreateToTheNext(t *testing.T) {
	clock := newClock()
	st := newDurable(true)
	st.live = true
	tokens := newTokens(clock, time.Hour)
	ctx, cancel := context.WithCancel(t.Context())
	fake := newDriver(clock)
	c := withDriver(t, st, hangUp{fakeDriver: fake, cancel: cancel}, clock, Options{Tokens: tokens})
	answered, err := c.Create(t.Context(), workspace(), "alice", 0)
	if err != nil {
		t.Fatal(err)
	}
	id := answered.Status.ID
	if _, err := finished(ctx, c, answered, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("a pass the loop stopped answered %v", err)
	}
	st.mu.Lock()
	stored, ok := st.objects[id]
	st.mu.Unlock()
	if !ok || !placed(stored) || stored.Status.EgressState == nil || stored.Status.TokenState == nil {
		t.Fatalf("the store holds %+v (present %v), want the sandbox placed with its boundary and identity", stored.Status, ok)
	}
	if got := st.mutations(id); slices.Contains(got, MutationFailed) {
		t.Fatalf("the journal holds %v, a failure for a create nobody refused", got)
	}
	first := stored.Status.TokenState.JTI

	// The next pass runs over a driver that creates.
	c.setDriver("default", fake)
	if err := c.Schedule(t.Context()); err != nil {
		t.Fatal(err)
	}
	got, err := c.Get(t.Context(), id, "alice")
	if err != nil || got.Status.Phase != driver.Running {
		t.Fatalf("the next pass left %s: %v", got.Status.Phase, err)
	}
	if _, revoked, _ := tokens.read(); !slices.Contains(revoked, first) {
		t.Fatalf("the identity the stopped pass minted, %s, is still live: revoked %v", first, revoked)
	}
}

// TestARecoveredJobThatEndsAtOnceIsStopped: a sandbox made again whose
// workload ends before it is read is recorded Stopped, with the token the
// workload was given.
func TestARecoveredJobThatEndsAtOnceIsStopped(t *testing.T) {
	clock := newClock()
	st, tokens := newDurable(true), &fakeTokens{clock: clock}
	d := &oneShot{fakeDriver: newDriver(clock)}
	c := withDriver(t, st, d, clock, Options{Tokens: tokens})
	id := created(t, c, "job").Status.ID
	before := *st.objects[id].Status.TokenState
	vanish(d.fakeDriver, id)
	d.recreated = true
	if _, err := c.Reap(t.Context()); err != nil {
		t.Error(err)
	}
	after := st.objects[id].Status
	if after.Phase != driver.Stopped {
		t.Errorf("the record says %s, want Stopped", after.Phase)
	}
	if *after.TokenState == before {
		t.Error("the record still names the token of the sandbox that was lost")
	}
}
