// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"testing"

	v1 "latere.ai/x/cella/manifest/v1"
	driver "latere.ai/x/cella/runtime"
)

// leaving is a driver over a network: a call on an ended context fails, and
// the request's caller hangs up while the driver starts or stops the sandbox.
type leaving struct {
	*fakeDriver
	hangUp context.CancelFunc
}

func (d *leaving) left(ctx context.Context) error {
	if d.hangUp != nil {
		d.hangUp()
	}
	return ctx.Err()
}

func (d *leaving) Start(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.Join(d.fakeDriver.Start(ctx, id), d.left(ctx))
}

func (d *leaving) Stop(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.Join(d.fakeDriver.Stop(ctx, id), d.left(ctx))
}

func (d *leaving) Inspect(ctx context.Context, id string) (driver.State, error) {
	if err := ctx.Err(); err != nil {
		return driver.State{}, err
	}
	return d.fakeDriver.Inspect(ctx, id)
}

// TestAnActOutlivesItsCaller: a caller that hangs up while the driver stops or
// starts its sandbox leaves the record saying what the driver did, so the
// owner's count and the journal hold what runs.
func TestAnActOutlivesItsCaller(t *testing.T) {
	st := newDurable(true)
	st.live = true
	clock := newClock()
	d := &leaving{fakeDriver: newDriver(clock)}
	c := withDriver(t, st, d, clock, Options{})
	id := created(t, c, "work").Status.ID

	for _, act := range []struct {
		name, mutation string
		do             func(context.Context) (v1.Sandbox, error)
		want           v1.SandboxPhase
	}{
		{"stop", MutationStopped, func(ctx context.Context) (v1.Sandbox, error) { return c.Act(ctx, id, "stop") }, driver.Stopped},
		{"start", MutationStarted, func(ctx context.Context) (v1.Sandbox, error) { return c.Start(ctx, id, 1) }, driver.Running},
	} {
		ctx, cancel := context.WithCancel(t.Context())
		d.hangUp = cancel
		_, err := act.do(ctx)
		d.hangUp = nil
		cancel()
		if err != nil {
			t.Errorf("a %s whose caller left ended with %v", act.name, err)
		}
		journal := st.mutations(id)
		if ran := d.state(id).Phase; ran != act.want || st.objects[id].Status.Phase != act.want {
			t.Errorf("after the %s the driver has the sandbox %s and the record says %s, want both %s", act.name, ran, st.objects[id].Status.Phase, act.want)
		}
		if last := journal[len(journal)-1]; last != act.mutation {
			t.Errorf("the last record of the %s is %s, want %s", act.name, last, act.mutation)
		}
	}
	other := workspace()
	other.Metadata.Name = "second"
	if _, err := c.Create(t.Context(), other, "alice", 1); !errors.Is(err, ErrQuota) {
		t.Errorf("a second sandbox under a ceiling of one: %v, want the ceiling", err)
	}
}

// TestAnActNobodyWaitsForIsNotBegun: a caller that left before its act reached
// the sandbox starts and stops nothing.
func TestAnActNobodyWaitsForIsNotBegun(t *testing.T) {
	clock := newClock()
	d := newDriver(clock)
	c := withDriver(t, newDurable(true), d, clock, Options{})
	id := created(t, c, "work").Status.ID
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	for _, verb := range []string{"stop", "delete"} {
		if _, err := c.Act(gone, id, verb); !errors.Is(err, context.Canceled) {
			t.Errorf("a %s nobody waits for answered %v", verb, err)
		}
	}
	if got := d.state(id).Phase; got != driver.Running {
		t.Fatalf("the sandbox is %s, want it running", got)
	}
	if _, err := c.Act(t.Context(), id, "stop"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Start(gone, id, 0); !errors.Is(err, context.Canceled) {
		t.Errorf("a start nobody waits for answered %v", err)
	}
	if got := d.state(id).Phase; got != driver.Stopped {
		t.Errorf("the sandbox is %s, want it stopped", got)
	}
}
