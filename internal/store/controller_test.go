// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"bytes"
	"errors"
	"fmt"
	"testing"
	"time"

	"latere.ai/x/cella/controller"
	"latere.ai/x/cella/internal/store"
	"latere.ai/x/cella/internal/store/memory"
	v1 "latere.ai/x/cella/manifest/v1"
	driver "latere.ai/x/cella/runtime"
)

// bound opens a memory store and the controller's view of it.
func bound(t *testing.T) (*store.Controlled, store.Store) {
	t.Helper()
	s, err := memory.Open(memory.Options{Key: []byte("0123456789abcdef0123456789abcdef")})
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("closing the store: %v", err)
		}
	})
	return store.ForController(s, "default", store.Delivered), s
}

// sandbox is one desired sandbox as the controller holds it.
func sandbox(id, name string, phase v1.SandboxPhase) v1.Sandbox {
	return v1.Sandbox{
		APIVersion: v1.APIVersion, Kind: "Sandbox",
		Metadata: v1.Metadata{Name: name, Labels: map[string]string{"team": "a"}, Annotations: map[string]string{"note": "kept"}},
		Spec:     v1.SandboxSpec{Environment: "default", Workdir: "/workspace"},
		Status: v1.SandboxStatus{
			ID: id, Owner: "alice", Environment: "default", Phase: phase,
			CreatedAt: time.Now().UTC().Truncate(time.Second),
		},
	}
}

// TestBridgeRoundTrip: what the controller writes is what it reads back, with
// the labels and annotations a recovery recreates the sandbox from.
func TestBridgeRoundTrip(t *testing.T) {
	c, _ := bound(t)
	obj := sandbox("sbx_a", "work", driver.Pending)
	if err := c.Write(t.Context(), obj, controller.MutationCreated); err != nil {
		t.Fatalf("writing the object: %v", err)
	}
	objects, err := c.Load()
	if err != nil {
		t.Fatalf("loading: %v", err)
	}
	got, held := objects["sbx_a"]
	if !held {
		t.Fatalf("the object did not come back: %v", objects)
	}
	if got.Metadata.Name != "work" || got.Metadata.Labels["team"] != "a" ||
		got.Metadata.Annotations["note"] != "kept" || got.Spec.Workdir != "/workspace" {
		t.Errorf("the manifest reads back %+v", got)
	}
	if got.Status.ID != "sbx_a" || got.Status.Owner != "alice" || got.Status.Phase != driver.Pending ||
		!got.Status.CreatedAt.Equal(obj.Status.CreatedAt) {
		t.Errorf("the status reads back %+v", got.Status)
	}
	events, err := c.Events(t.Context(), "sbx_a", 10)
	if err != nil {
		t.Fatalf("reading the journal: %v", err)
	}
	if len(events) != 1 || events[0].Type != controller.MutationCreated {
		t.Errorf("the journal reads %+v", events)
	}
}

// TestBridgeWritesAreConditional: the second replica of a control plane cannot
// overwrite a row it never read, which is the version of design 010 doing its
// work through the seam the controller sees.
func TestBridgeWritesAreConditional(t *testing.T) {
	first, s := bound(t)
	second := store.ForController(s, "default", store.Delivered)
	obj := sandbox("sbx_a", "work", driver.Pending)
	if err := first.Write(t.Context(), obj, controller.MutationCreated); err != nil {
		t.Fatalf("the first write: %v", err)
	}
	obj.Status.Phase = driver.Pending
	if err := first.Write(t.Context(), obj, controller.MutationUpdated); err != nil {
		t.Fatalf("the second write of the same holder: %v", err)
	}
	if err := second.Write(t.Context(), obj, controller.MutationUpdated); !errors.Is(err, store.ErrVersionConflict) {
		t.Fatalf("a replica that never read the row wrote it: %v", err)
	}
	// Reading is what gives the second replica the version, and then it
	// writes like any other holder.
	if _, err := second.Load(); err != nil {
		t.Fatalf("loading: %v", err)
	}
	if err := second.Write(t.Context(), obj, controller.MutationUpdated); err != nil {
		t.Fatalf("a replica that read the row could not write it: %v", err)
	}
}

// TestBridgeForgetsWhatItRemoved: the bridge remembers a row for as long as
// the row is there, so a process that makes and deletes objects for months
// holds no more than the ones that live.
func TestBridgeForgetsWhatItRemoved(t *testing.T) {
	c, _ := bound(t)
	ctx := t.Context()
	vol := volume("vol_a", "grader")
	_, err := c.WriteEnvironment(ctx, environment("eu-gpu"), 0, controller.MutationEnvironmentCreated)
	if err = errors.Join(err,
		c.Write(ctx, sandbox("sbx_a", "work", driver.Pending), controller.MutationCreated),
		c.WriteVolume(ctx, controller.VolumeAct{Type: controller.MutationVolumeCreated, Object: vol}),
	); err != nil {
		t.Fatal(err)
	}
	if err = errors.Join(
		c.Remove(ctx, "sbx_a", controller.MutationDeleted),
		c.RemoveVolume(ctx, controller.VolumeAct{Type: controller.MutationVolumeDeleted, Object: vol}),
		c.RemoveEnvironment(ctx, "eu-gpu", controller.MutationEnvironmentDeleted),
	); err != nil {
		t.Fatal(err)
	}
	if versions, phases := c.Remembered(); versions != 0 || phases != 0 {
		t.Errorf("the bridge holds %d versions and %d phases of rows that are gone", versions, phases)
	}
}

// TestBridgeRemoves: a deleted object leaves the map and its removal is in the
// journal; removing it twice is not an error, because another replica may have
// ended it first.
func TestBridgeRemoves(t *testing.T) {
	c, _ := bound(t)
	if err := c.Write(t.Context(), sandbox("sbx_a", "work", driver.Pending), controller.MutationCreated); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := c.Remove(t.Context(), "sbx_a", controller.MutationDeleted); err != nil {
			t.Fatalf("removing the object: %v", err)
		}
	}
	objects, err := c.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 0 {
		t.Errorf("the removed object is still there: %v", objects)
	}
	events, err := c.Events(t.Context(), "sbx_a", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 3 || events[0].Type != controller.MutationDeleted {
		t.Errorf("the journal reads %+v", events)
	}
}

// TestBridgeLoadsEveryPage: desired state is read a page at a time, so an
// environment with more sandboxes than one page comes back whole.
func TestBridgeLoadsEveryPage(t *testing.T) {
	c, _ := bound(t)
	const many = store.DefaultPageLimit + 5
	for i := range many {
		obj := sandbox(fmt.Sprintf("sbx_%04d", i), fmt.Sprintf("work-%04d", i), driver.Pending)
		if err := c.Write(t.Context(), obj, controller.MutationCreated); err != nil {
			t.Fatalf("writing %d: %v", i, err)
		}
	}
	objects, err := c.Load()
	if err != nil {
		t.Fatalf("loading: %v", err)
	}
	if len(objects) != many {
		t.Fatalf("loaded %d of %d objects", len(objects), many)
	}
}

// TestBridgeLoadsEveryEnvironment: one control plane holds every environment
// it serves, so the bridge hands the controller the sandboxes of all of them
// and each is routed to the driver of its own (spec 021).
func TestBridgeLoadsEveryEnvironment(t *testing.T) {
	c, s := bound(t)
	if err := c.Write(t.Context(), sandbox("sbx_a", "work", driver.Pending), controller.MutationCreated); err != nil {
		t.Fatal(err)
	}
	elsewhere := store.ForController(s, "other", store.Delivered)
	// A name is unique per owner and kind across every environment, which is
	// design 010's index and not a per environment one.
	obj := sandbox("sbx_b", "work-elsewhere", driver.Pending)
	obj.Status.Environment = "other"
	if err := elsewhere.Write(t.Context(), obj, controller.MutationCreated); err != nil {
		t.Fatal(err)
	}
	objects, err := c.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 2 || objects["sbx_a"].Status.ID != "sbx_a" || objects["sbx_b"].Status.Environment != "other" {
		t.Fatalf("the bridge loaded %v", objects)
	}
}

// TestBridgeSavesTheWholeMap: a caller that holds the store as a plain Store
// still gets the snapshot contract, so the durable store is a drop-in for the
// file store rather than a second kind of thing.
func TestBridgeSavesTheWholeMap(t *testing.T) {
	c, _ := bound(t)
	objects := map[string]v1.Sandbox{
		"sbx_a": sandbox("sbx_a", "one", driver.Pending),
		"sbx_b": sandbox("sbx_b", "two", driver.Pending),
	}
	if err := c.Save(objects); err != nil {
		t.Fatalf("saving: %v", err)
	}
	delete(objects, "sbx_b")
	if err := c.Save(objects); err != nil {
		t.Fatalf("saving the smaller map: %v", err)
	}
	held, err := c.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(held) != 1 || held["sbx_a"].Metadata.Name != "one" {
		t.Fatalf("the store holds %v", held)
	}
}

// TestBridgeRebuilds: the observed index the reaper writes reaches the store's
// own contract, where the lost rule of design 005 reads it.
func TestBridgeRebuilds(t *testing.T) {
	c, s := bound(t)
	states := []driver.State{{ID: "sbx_a", Owner: "alice", Phase: driver.Pending}}
	if err := c.Rebuild(t.Context(), "default", states); err != nil {
		t.Fatalf("rebuilding: %v", err)
	}
	if err := s.Tx(t.Context(), func(tx store.Tx) error {
		got, environment, err := tx.Observed().Get(t.Context(), "sbx_a")
		if err != nil {
			return err
		}
		if environment != "default" || got.Phase != driver.Pending {
			t.Errorf("the index holds %+v on %q", got, environment)
		}
		return nil
	}); err != nil {
		t.Fatalf("reading the index: %v", err)
	}
}

// TestBridgeIsTheLeaseSeam: the controller's lease is the store's, held by one
// identity per process.
func TestBridgeIsTheLeaseSeam(t *testing.T) {
	c, s := bound(t)
	other := store.ForController(s, "default", store.Delivered)
	if c.Holder() == "" || c.Holder() == other.Holder() {
		t.Fatalf("two processes share the holder %q", c.Holder())
	}
	held, err := c.Acquire(t.Context(), controller.ReaperLease, controller.LeaseTTL)
	if err != nil || !held {
		t.Fatalf("the first holder took %v: %v", held, err)
	}
	held, err = other.Acquire(t.Context(), controller.ReaperLease, controller.LeaseTTL)
	if err != nil || held {
		t.Fatalf("a second holder took the lease: %v %v", held, err)
	}
}

// TestBridgeReportsTheStore: what the store answers about durability and
// readiness is what the controller and the probe read.
func TestBridgeReportsTheStore(t *testing.T) {
	c, s := bound(t)
	if c.Durable() {
		t.Error("the memory store is reported durable")
	}
	if c.Store() != s {
		t.Error("the bridge reports another store")
	}
	if err := c.Ready(t.Context()); err != nil {
		t.Errorf("an open store is not ready: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Errorf("closing: %v", err)
	}
	if err := c.Ready(t.Context()); err == nil {
		t.Error("a closed store reports itself ready")
	}
}

// TestBridgeReportsARowItCannotRead: a row this binary did not write is a
// read failure and not an empty sandbox, because an empty sandbox is desired
// state the controller would act on.
func TestBridgeReportsARowItCannotRead(t *testing.T) {
	for _, tc := range []struct {
		name string
		row  store.Object
	}{
		{"an object that is not a sandbox", store.Object{
			Kind: store.KindSandbox, ID: "sbx_a", Owner: "alice", Name: "one",
			Environment: "default", Data: []byte(`"not a sandbox"`),
		}},
		{"a status that is not a status", store.Object{
			Kind: store.KindSandbox, ID: "sbx_b", Owner: "alice", Name: "two",
			Environment: "default", Data: []byte(`{}`), Status: []byte(`"not a status"`),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, s := bound(t)
			if err := s.Tx(t.Context(), func(tx store.Tx) error {
				_, err := tx.Desired().Put(t.Context(), tc.row, 0)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Load(); err == nil {
				t.Fatal("the row was read as a sandbox")
			}
		})
	}
}

// TestBridgeReportsAStoreFailure: a store that does not answer fails the
// controller's call rather than losing the write quietly.
func TestBridgeReportsAStoreFailure(t *testing.T) {
	c, s := bound(t)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	obj := sandbox("sbx_a", "work", driver.Pending)
	if err := c.Write(t.Context(), obj, controller.MutationCreated); err == nil {
		t.Error("a write to a closed store was reported as done")
	}
	if err := c.Remove(t.Context(), "sbx_a", controller.MutationDeleted); err == nil {
		t.Error("a remove on a closed store was reported as done")
	}
	if err := c.Rebuild(t.Context(), "default", nil); err == nil {
		t.Error("a rebuild on a closed store was reported as done")
	}
	if _, err := c.Load(); err == nil {
		t.Error("a load from a closed store was reported as done")
	}
	if err := c.Save(map[string]v1.Sandbox{"sbx_a": obj}); err == nil {
		t.Error("a save to a closed store was reported as done")
	}
	if _, err := c.Events(t.Context(), "sbx_a", 10); err == nil {
		t.Error("a journal read from a closed store was reported as done")
	}
	if _, err := c.Acquire(t.Context(), controller.ReaperLease, controller.LeaseTTL); err == nil {
		t.Error("a lease on a closed store was reported as taken")
	}
}

// TestBridgeSpawnDebitsWithTheChild: the child's row, its journal record and
// the parent's decrement are one transaction, and exhaustion writes none of
// the three.
func TestBridgeSpawnDebitsWithTheChild(t *testing.T) {
	c, _ := bound(t)
	ctx := t.Context()
	const parent = "sbx_parent"

	first := sandbox("sbx_one", "one", driver.Pending)
	if err := c.WriteSpawn(ctx, first, controller.MutationCreated, parent, 1); err != nil {
		t.Fatalf("the first spawn: %v", err)
	}
	if used, err := c.SpawnsUsed(ctx, parent); err != nil || used != 1 {
		t.Fatalf("used = %d (%v), want 1", used, err)
	}
	events, err := c.Events(ctx, "sbx_one", 10)
	if err != nil || len(events) != 1 {
		t.Fatalf("the spawn journaled %d records (%v), want one", len(events), err)
	}

	second := sandbox("sbx_two", "two", driver.Pending)
	err = c.WriteSpawn(ctx, second, controller.MutationCreated, parent, 1)
	if !errors.Is(err, controller.ErrBudgetExhausted) {
		t.Fatalf("the second spawn answered %v, want the controller's sentinel", err)
	}
	objects, err := c.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, held := objects["sbx_two"]; held {
		t.Fatal("the refused spawn wrote the child's row")
	}
	if events, err = c.Events(ctx, "sbx_two", 10); err != nil || len(events) != 0 {
		t.Fatalf("the refused spawn journaled %d records (%v)", len(events), err)
	}

	// The credit returns the unit and the next spawn takes it.
	if err = c.CreditSpawn(ctx, parent); err != nil {
		t.Fatal(err)
	}
	if err = c.WriteSpawn(ctx, second, controller.MutationCreated, parent, 1); err != nil {
		t.Fatalf("the spawn after the credit: %v", err)
	}
	if err = c.ForgetSpawns(ctx, parent); err != nil {
		t.Fatal(err)
	}
	if used, err := c.SpawnsUsed(ctx, parent); err != nil || used != 0 {
		t.Fatalf("used = %d (%v) after the row was forgotten", used, err)
	}
}

// TestBridgeWritesARecordWithItsOwnData: the spawn record is about the parent
// and names the child, which no field of the parent carries, so it is
// journaled without a desired write.
func TestBridgeWritesARecordWithItsOwnData(t *testing.T) {
	c, _ := bound(t)
	ctx := t.Context()
	parent := sandbox("sbx_parent", "planner", driver.Pending)
	if err := c.Write(ctx, parent, controller.MutationCreated); err != nil {
		t.Fatal(err)
	}
	data := controller.SpawnedData{Child: "sbx_one", Root: "sbx_parent", BudgetLeft: 3}
	if err := c.WriteRecord(ctx, parent, controller.MutationSpawned, data); err != nil {
		t.Fatalf("journaling the spawn: %v", err)
	}
	events, err := c.Events(ctx, "sbx_parent", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 {
		t.Fatalf("the parent has %d records, want the create and the spawn", len(events))
	}
	var found bool
	for _, e := range events {
		if e.Type != controller.MutationSpawned {
			continue
		}
		found = true
		if !bytes.Contains(e.Payload, []byte("sbx_one")) || !bytes.Contains(e.Payload, []byte("budgetLeft")) {
			t.Fatalf("the spawn record carries %s", e.Payload)
		}
	}
	if !found {
		t.Fatal("the journal holds no spawn record")
	}
	// A record whose type the vocabulary does not know is refused rather
	// than journaled under a type no sink reads.
	if err = c.WriteRecord(ctx, v1.Sandbox{}, controller.MutationSpawned, data); err == nil {
		t.Fatal("a record about no object was journaled")
	}
}

// TestBridgeWritesASizeWithItsRecord: a change of a sandbox's size is one
// write: the status with the new size and the record that says what changed,
// with the payload the controller gave it, and a write that loses the row
// writes neither. What the controller reads back is the size, the reading
// and the moves it wrote.
func TestBridgeWritesASizeWithItsRecord(t *testing.T) {
	c, s := bound(t)
	ctx := t.Context()
	obj := sandbox("sbx_sized", "work", driver.Pending)
	obj.Spec.Resources = v1.Resources{CPU: "500m", Memory: "256Mi", Disk: "5Gi", Max: v1.ResourceMax{CPU: "2", Memory: "4Gi"}}
	obj.Status.Resources = v1.Size{CPU: "2", Memory: "256Mi", Disk: "5Gi"}
	if err := c.Write(ctx, obj, controller.MutationCreated); err != nil {
		t.Fatal(err)
	}
	read := time.Date(2026, 10, 11, 9, 30, 0, 0, time.UTC)
	obj.Status.Resources.Memory = "768Mi"
	obj.Status.Usage = &v1.Usage{Memory: 240 << 20, ReadAt: read}
	obj.Status.Moves = 1
	data := controller.ResizedData{Resource: "memory", From: "256Mi", To: "768Mi", Reason: "oom", Moved: true}
	if err := c.WriteData(ctx, obj, controller.MutationResized, data); err != nil {
		t.Fatalf("writing the size with its record: %v", err)
	}
	objects, err := c.Load()
	if err != nil {
		t.Fatal(err)
	}
	got := objects["sbx_sized"]
	if got.Spec.Resources != obj.Spec.Resources || got.Status.Resources != obj.Status.Resources || got.Status.Moves != 1 {
		t.Fatalf("read back %+v with status %+v and %d moves", got.Spec.Resources, got.Status.Resources, got.Status.Moves)
	}
	if got.Status.Usage == nil || got.Status.Usage.Memory != 240<<20 || !got.Status.Usage.ReadAt.Equal(read) {
		t.Fatalf("read back the usage %+v", got.Status.Usage)
	}
	events, err := c.Events(ctx, "sbx_sized", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0].Type != controller.MutationResized {
		t.Fatalf("the journal holds %d records, newest %q, want the create and then the resize", len(events), events[0].Type)
	}
	for _, member := range []string{`"resource":"memory"`, `"from":"256Mi"`, `"to":"768Mi"`, `"reason":"oom"`, `"moved":true`} {
		if !bytes.Contains(events[0].Payload, []byte(member)) {
			t.Errorf("the resize record carries %s, without %s", events[0].Payload, member)
		}
	}
	// A replica that never read the row writes neither the size nor a
	// record of it.
	stale := store.ForController(s, "default", store.Delivered)
	obj.Status.Resources.Memory = "1280Mi"
	if err := stale.WriteData(ctx, obj, controller.MutationResized, data); !errors.Is(err, store.ErrVersionConflict) {
		t.Fatalf("a write of a row the replica never read: %v", err)
	}
	if after, _ := c.Events(ctx, "sbx_sized", 10); len(after) != 2 {
		t.Fatalf("a refused write left %d records, want the 2 there were", len(after))
	}
	// The at-ceiling record carries its own payload the same way.
	ceiling := controller.AtCeilingData{Resource: "memory", Used: 4000 << 20, Max: "4Gi"}
	obj.Status.Resources.Memory = "4Gi"
	if err := c.WriteData(ctx, obj, controller.MutationAtCeiling, ceiling); err != nil {
		t.Fatal(err)
	}
	events, err = c.Events(ctx, "sbx_sized", 10)
	if err != nil {
		t.Fatal(err)
	}
	if events[0].Type != controller.MutationAtCeiling || !bytes.Contains(events[0].Payload, []byte(`"used":4194304000`)) || !bytes.Contains(events[0].Payload, []byte(`"max":"4Gi"`)) {
		t.Fatalf("the at-ceiling record is %q carrying %s", events[0].Type, events[0].Payload)
	}
}
