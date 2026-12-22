// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	v1 "latere.ai/x/cella/manifest/v1"
	driver "latere.ai/x/cella/runtime"
)

// endWorkload ends a sandbox's main process on its runtime, with no act of
// the control plane: the phase, the reason and the exit code are what the
// runtime reports from then on.
func endWorkload(d *fakeDriver, id string, phase v1.SandboxPhase, reason string, code *int) {
	d.set(func(d *fakeDriver) {
		state := d.states[id]
		state.Phase, state.Reason, state.ExitCode, state.StoppedAt = phase, reason, code, d.clock.Now()
		d.states[id] = state
	})
}

// reap runs passes of the reaper and fails the test on an error.
func reap(t *testing.T, c *Controller, passes int) {
	t.Helper()
	for range passes {
		if _, err := c.Reap(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}

// count is how many of one object's journal rows a mutation wrote.
func (s *durableStore) count(id, mutation string) int {
	n := 0
	for _, written := range s.mutations(id) {
		if written == mutation {
			n++
		}
	}
	return n
}

// TestAWorkloadThatEndedIsRecorded: a main process that ends by itself is
// written by the next pass as its runtime reports it, with one record however
// many passes follow. The runtime's own reason stands, and one it does not
// name is Exited. The sandbox gives back its owner's slot, a start runs it
// again, and the next end is an end of its own.
func TestAWorkloadThatEndedIsRecorded(t *testing.T) {
	zero, three, killed := 0, 3, 137
	for _, tc := range []struct {
		name     string
		phase    v1.SandboxPhase
		reason   string
		code     *int
		want     string
		mutation string
	}{
		{"exited 0", driver.Stopped, "", &zero, ReasonExited, MutationStopped},
		{"exited 0 with a reason", driver.Stopped, "Exited", &zero, ReasonExited, MutationStopped},
		{"its workload removed under it", driver.Stopped, "", nil, ReasonExited, MutationStopped},
		{"exited 3", PhaseFailed, "", &three, ReasonExited, MutationFailed},
		{"exited 3 with a reason", PhaseFailed, "Error", &three, "Error", MutationFailed},
		{"killed for memory", PhaseFailed, reasonOOMKilled, &killed, reasonOOMKilled, MutationFailed},
		{"evicted", PhaseFailed, "Evicted", nil, "Evicted", MutationFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, d, _, st := recovering(t, true, Options{})
			id := created(t, c, "job").Status.ID
			for ends := 1; ends <= 2; ends++ {
				endWorkload(d, id, tc.phase, tc.reason, tc.code)
				reap(t, c, 3)
				got := read(t, c, id).Status
				if got.Phase != tc.phase || got.Reason != tc.want {
					t.Fatalf("the record says %s %q, want %s %q; journal %v", got.Phase, got.Reason, tc.phase, tc.want, st.mutations(id))
				}
				if (got.ExitCode == nil) != (tc.code == nil) || got.ExitCode != nil && *got.ExitCode != *tc.code {
					t.Errorf("the record's exit code is %v, want %v", got.ExitCode, tc.code)
				}
				if n := st.count(id, MutationStopped) + st.count(id, MutationFailed); st.count(id, tc.mutation) != ends || n != ends {
					t.Fatalf("after end %d the journal is %v, want %d %s and no other end", ends, st.mutations(id), ends, tc.mutation)
				}
				other := workspace()
				other.Metadata.Name = "other"
				second, err := realized(t.Context(), c, other, "alice", 1)
				if err != nil {
					t.Fatalf("a sandbox beside one that ended, under a ceiling of one: %v", err)
				}
				deleteSandbox(t, c, second.Status.ID)
				if started, err := c.Start(t.Context(), id, 1); err != nil || started.Status.Phase != driver.Running {
					t.Fatalf("a start of the sandbox that ended: %s, %v", started.Status.Phase, err)
				}
			}
		})
	}
}

// TestAWorkloadThatEndedBeforeItsFirstReadIsRecorded: a sandbox whose first
// read after the create found nothing is Pending and handed on. When its
// runtime then reports that the workload ended, the next pass writes that end
// with one record, and the owner's slot is given back.
func TestAWorkloadThatEndedBeforeItsFirstReadIsRecorded(t *testing.T) {
	zero, three := 0, 3
	for _, tc := range []struct {
		name     string
		phase    v1.SandboxPhase
		reason   string
		code     *int
		want     string
		mutation string
	}{
		{"exited 0", driver.Stopped, "", &zero, ReasonExited, MutationStopped},
		{"exited 3", PhaseFailed, "Error", &three, "Error", MutationFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, d, _, st := recovering(t, true, Options{})
			d.set(func(d *fakeDriver) { d.inspectErr = driver.ErrNotFound })
			id := created(t, c, "job").Status.ID
			d.set(func(d *fakeDriver) { d.inspectErr = nil })
			if got := read(t, c, id); got.Status.Phase != driver.Pending || placed(got) {
				t.Fatalf("the sandbox is %s with %+v, want Pending and handed on", got.Status.Phase, got.Status.Conditions)
			}
			endWorkload(d, id, tc.phase, tc.reason, tc.code)
			reap(t, c, 3)
			got := read(t, c, id).Status
			if got.Phase != tc.phase || got.Reason != tc.want || got.ExitCode == nil || *got.ExitCode != *tc.code {
				t.Fatalf("the record says %s %q with exit code %v, want %s %q with %d; journal %v",
					got.Phase, got.Reason, got.ExitCode, tc.phase, tc.want, *tc.code, st.mutations(id))
			}
			if n := st.count(id, MutationStopped) + st.count(id, MutationFailed); st.count(id, tc.mutation) != 1 || n != 1 {
				t.Fatalf("the journal is %v, want one %s and no other end", st.mutations(id), tc.mutation)
			}
			other := workspace()
			other.Metadata.Name = "other"
			if _, err := realized(t.Context(), c, other, "alice", 1); err != nil {
				t.Fatalf("a sandbox beside one that ended, under a ceiling of one: %v", err)
			}
		})
	}
}

// TestAnEndDuringACreateIsTheCreatesToRecord: a workload that ends while the
// driver's create of it has not returned is still Pending to every pass, and
// the create's own first read writes the end once.
func TestAnEndDuringACreateIsTheCreatesToRecord(t *testing.T) {
	clock, st := newClock(), newDurable(true)
	d := madeThenHeld{newGated(clock)}
	c := withDriver(t, st, d, clock, Options{})
	answered, err := c.Create(t.Context(), workspace(), "alice", 0)
	if err != nil {
		t.Fatal(err)
	}
	id := answered.Status.ID
	done := pass(t, c)
	<-d.entered
	code := 3
	endWorkload(d.fakeDriver, id, PhaseFailed, "Error", &code)
	within(t, "the reaper", func() { reap(t, c, 2) })
	if got := read(t, c, id).Status.Phase; got != driver.Pending || st.count(id, MutationFailed) != 0 {
		t.Errorf("a pass during the create left the record %s; journal %v", got, st.mutations(id))
	}
	close(d.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	reap(t, c, 1)
	if got := read(t, c, id).Status.Phase; got != PhaseFailed || st.count(id, MutationFailed) != 1 {
		t.Fatalf("after the create the record says %s; journal %v, want Failed and one record", got, st.mutations(id))
	}
}

// afterStart is a runtime a start of which leaves the sandbox as a case says.
type afterStart struct {
	*fakeDriver
	leave func(id string)
}

func (d afterStart) Start(_ context.Context, id string) error {
	d.leave(id)
	return nil
}

// TestAStartIsNotEndedByTheEndItBeganFrom: a start whose read does not show
// it running is written Starting, which holds the slot. Where the runtime
// still reports the end the start began from, no pass writes that end again;
// where the workload ended anew, the next pass writes that one.
func TestAStartIsNotEndedByTheEndItBeganFrom(t *testing.T) {
	clock, st := newClock(), newDurable(true)
	fake := newDriver(clock)
	d := afterStart{fakeDriver: fake, leave: func(string) {}}
	c := withDriver(t, st, &d, clock, Options{})
	id := created(t, c, "job").Status.ID
	code := 1
	endWorkload(fake, id, PhaseFailed, "Error", &code)
	reap(t, c, 1)

	clock.Advance(time.Minute)
	if got, err := c.Start(t.Context(), id, 0); err != nil || got.Status.Phase != PhaseStarting {
		t.Fatalf("a start the runtime does not show yet: %s, %v, want Starting", got.Status.Phase, err)
	}
	reap(t, c, 2)
	if got := read(t, c, id).Status.Phase; got != PhaseStarting || st.count(id, MutationFailed) != 1 {
		t.Fatalf("a pass before the runtime shows the start left the record %s; journal %v", got, st.mutations(id))
	}
	clock.Advance(time.Minute)
	endWorkload(fake, id, PhaseFailed, "Error", &code)
	reap(t, c, 2)
	if got := read(t, c, id).Status.Phase; got != PhaseFailed || st.count(id, MutationFailed) != 2 {
		t.Fatalf("the end of the started workload left the record %s; journal %v", got, st.mutations(id))
	}

	clock.Advance(time.Minute)
	d.leave = func(id string) { endWorkload(fake, id, PhaseFailed, "Error", &code) }
	if got, err := c.Start(t.Context(), id, 0); err != nil || got.Status.Phase != PhaseStarting {
		t.Fatalf("a start whose workload ended at once: %s, %v, want Starting", got.Status.Phase, err)
	}
	reap(t, c, 2)
	if got := read(t, c, id).Status.Phase; got != PhaseFailed || st.count(id, MutationFailed) != 3 {
		t.Fatalf("a workload that ended as it was started left the record %s; journal %v", got, st.mutations(id))
	}
}

// TestTheQueueBehindAWorkloadThatEndedMoves: a sandbox whose main process
// ended holds none of its environment's capacity, so the one that waits
// behind it is placed.
func TestTheQueueBehindAWorkloadThatEndedMoves(t *testing.T) {
	c, d, _ := scheduled(t, v1.SchedulingQueued, v1.Capacity{CPU: "2"}, Options{})
	obj, owner := asking("first", "alice", "2", 1)
	first := mustCreate(t, c, obj, owner)
	obj, owner = asking("next", "bob", "2", 1)
	next := mustCreate(t, c, obj, owner)
	schedule(t, c)
	if got := read(t, c, next.Status.ID).Status.Phase; got != PhaseQueued {
		t.Fatalf("the second sandbox is %s beside one that fills the environment, want it queued", got)
	}
	for len(c.wake) > 0 {
		<-c.wake
	}
	zero := 0
	endWorkload(d, first.Status.ID, driver.Stopped, "", &zero)
	reap(t, c, 1)
	if len(c.wake) != 1 {
		t.Error("the end did not wake the scheduler")
	}
	schedule(t, c)
	if got := read(t, c, next.Status.ID).Status.Phase; got != driver.Running {
		t.Fatalf("the sandbox behind one that ended is %s, want it running", got)
	}
}

// TestAnEndIsReadAgainBeforeItIsWritten: the runtime's list is read without
// the controller's lock, so a sandbox that runs again, or that a request
// stopped, between the list and the write is not written ended by the list.
func TestAnEndIsReadAgainBeforeItIsWritten(t *testing.T) {
	c, d, _, st := recovering(t, true, Options{})
	id := created(t, c, "work").Status.ID
	code := 1
	endWorkload(d, id, PhaseFailed, "Error", &code)
	d.set(func(f *fakeDriver) {
		f.onList = func() { endWorkload(d, id, driver.Running, "", nil) }
	})
	reap(t, c, 1)
	if got := read(t, c, id).Status.Phase; got != driver.Running || st.count(id, MutationFailed) != 0 {
		t.Fatalf("a sandbox that runs again is recorded %s; journal %v", got, st.mutations(id))
	}

	stopped := false
	d.set(func(f *fakeDriver) {
		f.onList = func() {
			if stopped {
				return
			}
			stopped = true
			endWorkload(d, id, driver.Running, "", nil)
			if _, err := c.Act(t.Context(), id, "stop"); err != nil {
				t.Errorf("the stop between the list and the write: %v", err)
			}
		}
	})
	endWorkload(d, id, PhaseFailed, "Error", &code)
	reap(t, c, 2)
	if got := read(t, c, id).Status; got.Phase != driver.Stopped || got.Reason == "Error" ||
		st.count(id, MutationStopped) != 1 || st.count(id, MutationFailed) != 0 {
		t.Fatalf("a sandbox a request stopped is recorded %s %q; journal %v", got.Phase, got.Reason, st.mutations(id))
	}
}

// TestAnEndTheControlPlaneUndoesIsNotRecorded: a sandbox killed for memory
// with room under its ceiling is started again at a larger size, and no pass
// writes it ended: not before the loop has read the kill, and not while the
// start is in flight and the runtime holds no workload. Killed at its
// ceiling, nothing starts it again, and that end is written once.
func TestAnEndTheControlPlaneUndoesIsNotRecorded(t *testing.T) {
	c, d, events, id := sizedController(t, v1.ResourceMax{Memory: "768Mi"})
	started := len(events.of(MutationStarted))
	inFlight := 0
	d.set2(func(d *sizeDriver) {
		d.onStart = func(id string) {
			endWorkload(d.fakeDriver, id, driver.Stopped, "", nil)
			reap(t, c, 1)
			inFlight++
			if got := stored(t, c, id).Status; got.Phase != PhaseStarting || got.Reason != v1.ReasonMemoryRaised {
				t.Errorf("a pass during the start left the record %s %q, want Starting MemoryRaised", got.Phase, got.Reason)
			}
		}
	})
	d.kill(id)
	reap(t, c, 1)
	if got := stored(t, c, id).Status.Phase; got != driver.Running {
		t.Errorf("a pass that met the kill first wrote %s, want the record as it was", got)
	}
	readSizes(t, c)
	reap(t, c, 1)
	if got := stored(t, c, id).Status; inFlight != 1 || got.Phase != driver.Running || got.Resources.Memory != "768Mi" {
		t.Fatalf("after %d starts the sandbox is %s at %s", inFlight, got.Phase, got.Resources.Memory)
	}
	noLifecycleRecord(t, events, started)

	d.kill(id)
	reap(t, c, 3)
	if got := stored(t, c, id).Status; got.Phase != PhaseFailed || got.Reason != reasonOOMKilled || len(events.of(MutationFailed)) != 1 {
		t.Fatalf("a sandbox killed at its ceiling is recorded %s %q with %d sandbox.failed, want Failed OOMKilled and one",
			got.Phase, got.Reason, len(events.of(MutationFailed)))
	}
}

// TestAPreemptionWhoseWriteWasLostIsFinished: a sandbox the scheduler stopped
// and could not write back into its queue is not recorded ended while what it
// was stopped for still waits. The scheduler's next pass requeues it, and it
// runs again when there is room.
func TestAPreemptionWhoseWriteWasLostIsFinished(t *testing.T) {
	st := newDurable(true)
	c, d, _ := scheduled(t, v1.SchedulingQueued, v1.Capacity{Sandboxes: 1}, Options{Store: st})
	victim := mustCreate(t, c, preemptible("victim", "1", 0), "alice").Status.ID
	obj, owner := asking("head", "bob", "1", 5)
	head := mustCreate(t, c, obj, owner).Status.ID
	down := errors.New("the store does not answer")
	st.mu.Lock()
	st.writeErr = down
	st.mu.Unlock()
	if err := c.Schedule(t.Context()); !errors.Is(err, down) {
		t.Fatalf("a pass over a store that does not answer: %v", err)
	}
	if got := d.state(victim).Phase; got != driver.Stopped {
		t.Fatalf("the runtime reports the victim %s, want it stopped", got)
	}
	st.mu.Lock()
	st.writeErr = nil
	st.mu.Unlock()
	reap(t, c, 1)
	schedule(t, c)
	if got := read(t, c, victim); !requeued(got) || st.count(victim, MutationStopped) != 1 {
		t.Fatalf("the victim is %s %q; journal %v", got.Status.Phase, got.Status.Reason, st.mutations(victim))
	}
	deleteSandbox(t, c, head)
	schedule(t, c)
	if got := read(t, c, victim).Status.Phase; got != driver.Running {
		t.Fatalf("the victim is %s with room free, want it running", got)
	}

	// The same stop with nothing waiting is an end like any other.
	endWorkload(d, victim, driver.Stopped, "", nil)
	reap(t, c, 1)
	if got := read(t, c, victim).Status.Phase; got != driver.Stopped {
		t.Fatalf("a preemptible sandbox that ended with nothing waiting is %s, want it stopped", got)
	}
}

// TestAFailedSandboxKeepsAnIdentityItCanStartWith: a sandbox whose main
// process failed is started again on its workspace, so its token is renewed
// while its runtime holds it, as a stopped one's is. One recovery gave up on
// takes no start, and its token is left to expire.
func TestAFailedSandboxKeepsAnIdentityItCanStartWith(t *testing.T) {
	c, d, clock, _ := withTokens(t, 3*time.Hour, Options{})
	id := created(t, c, "work").Status.ID
	code := 1
	endWorkload(d, id, PhaseFailed, "Error", &code)
	reap(t, c, 1)
	if got := read(t, c, id).Status.Phase; got != PhaseFailed {
		t.Fatalf("the record says %s, want Failed", got)
	}
	clock.Advance(2 * time.Hour)
	reap(t, c, 1)
	if got := d.tokenOf(id); got != "token-jti-2" {
		t.Fatalf("a failed sandbox holds %q past two thirds of its lifetime, want the renewed token", got)
	}
	c.mu.Lock()
	given := c.objects[id]
	given.Status.Reason = ReasonRecoveryExhausted
	c.objects[id] = given
	c.mu.Unlock()
	clock.Advance(2 * time.Hour)
	reap(t, c, 1)
	if got := d.tokenOf(id); got != "token-jti-2" {
		t.Fatalf("a sandbox no start takes was given %q", got)
	}
}

// TestRaisingTheCeilingOfAnEndedSandboxIsItsStart: a sandbox killed at its
// memory ceiling gives back its owner's slot, so an update that gives it room
// to run again is refused where the owner has none left, with nothing
// changed. One that is taken holds the slot from then on and leaves the
// started record a start leaves. An update that starts nothing is not held to
// the count.
func TestRaisingTheCeilingOfAnEndedSandboxIsItsStart(t *testing.T) {
	c, d, events, id := sizedController(t, v1.ResourceMax{Memory: "256Mi"})
	d.kill(id)
	reap(t, c, 1)
	started := len(events.of(MutationStarted))
	other := workspace()
	other.Metadata.Name = "other"
	second, err := realized(t.Context(), c, other, "alice", 1)
	if err != nil {
		t.Fatalf("a sandbox beside one killed at its ceiling, under a count of one: %v", err)
	}
	started++

	labelled := stored(t, c, id)
	labelled.Metadata.Labels = map[string]string{"kept": "yes"}
	if _, err := c.Update(t.Context(), labelled, 1); err != nil {
		t.Fatalf("an update that starts nothing: %v", err)
	}
	next := stored(t, c, id)
	next.Spec.Resources.Max.Memory = "2Gi"
	if _, err := c.Update(t.Context(), next, 1); !errors.Is(err, ErrQuota) {
		t.Fatalf("an update that would start a second sandbox under a count of one: %v, want ErrQuota", err)
	}
	readSizes(t, c)
	if got := stored(t, c, id); got.Spec.Resources.Max.Memory != "256Mi" || got.Status.Phase != PhaseFailed || len(d.started()) != 0 {
		t.Fatalf("after the refusal the sandbox is %s under %s with %d starts", got.Status.Phase, got.Spec.Resources.Max.Memory, len(d.started()))
	}

	// An amount named beside the ceiling starts it as well: the runtime
	// reports the size the workload was killed at until it runs again.
	both := next
	both.Spec.Resources.Memory, both.Spec.Resources.Max.Memory = "512Mi", "512Mi"
	if _, err := c.Update(t.Context(), both, 1); !errors.Is(err, ErrQuota) {
		t.Fatalf("an update that names the amount and the ceiling: %v, want ErrQuota", err)
	}

	deleteSandbox(t, c, second.Status.ID)
	if _, err := c.Update(t.Context(), next, 1); err != nil {
		t.Fatal(err)
	}
	other.Metadata.Name = "third"
	if _, err := realized(t.Context(), c, other, "alice", 1); !errors.Is(err, ErrQuota) {
		t.Fatalf("a sandbox beside one being started again, under a count of one: %v, want ErrQuota", err)
	}
	reap(t, c, 1)
	readSizes(t, c)
	reap(t, c, 1)
	if got := stored(t, c, id).Status; got.Phase != driver.Running || got.Resources.Memory != "768Mi" {
		t.Fatalf("after the update the sandbox is %s at %s, want Running at 768Mi", got.Phase, got.Resources.Memory)
	}
	if n, f := len(events.of(MutationStarted))-started, len(events.of(MutationFailed)); n != 1 || f != 1 {
		t.Fatalf("the update recorded %d sandbox.started and the kill %d sandbox.failed, want one of each", n, f)
	}
}
