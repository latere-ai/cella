// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

// Package memory is the in-process adapter of design 010: maps under one
// mutex, which is the transaction. It is the default store, and the one a
// laptop runs on with nothing beside it.
//
// Nothing it holds outlives the process, so Durable is false: a sandbox the
// data plane loses is reported and reaped after the grace of design 005
// rather than recreated. Secret values are held under the same envelope the
// Postgres adapter uses, so no store keeps a plaintext at rest.
package memory

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"latere.ai/x/cella/internal/store"
	driver "latere.ai/x/cella/runtime"
)

// ErrClosed is every call after Close.
var ErrClosed = errors.New("store: the memory store is closed")

// Options opens the memory store. Key is the 32 byte key secret values are
// sealed under; without one the store serves everything but Values.
type Options struct {
	Key []byte
	// JournalCap is how many records the journal keeps per object: an
	// append past it drops that object's oldest record, delivered or not,
	// which is the loss design 009 names for a store that does not outlive
	// the process. Zero keeps every record.
	JournalCap int
}

// Store is one control plane's state in memory.
type Store struct {
	mu         sync.Mutex
	env        store.Envelope
	data       *data
	journalCap int
	closed     bool
	// broadcast carries the journal rows each transaction appended to the
	// subscriptions Watch opened.
	broadcast store.Broadcast
}

// Open takes the options and returns a store with nothing in it.
func Open(o Options) (*Store, error) {
	env, err := store.NewEnvelope(o.Key)
	if err != nil {
		return nil, err
	}
	return &Store{env: env, data: newData(), journalCap: o.JournalCap}, nil
}

// Tx runs fn under the one mutex. A failed fn restores the snapshot taken
// before it ran, so every write inside commits together or not at all.
//
// The journal rows a transaction appended are published before the mutex is
// released, so subscribers receive them in the order the transactions
// committed. Publishing never blocks, so no reader can hold the store.
func (s *Store) Tx(ctx context.Context, fn func(store.Tx) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	before := s.data.clone()
	t := &txn{d: s.data, env: s.env, journalCap: s.journalCap}
	if err := fn(t); err != nil {
		s.data = before
		return err
	}
	s.broadcast.Publish(t.appended)
	return nil
}

// Watch subscribes to the journal rows this store commits from now on.
func (s *Store) Watch(objectID string) *store.Subscription {
	return s.broadcast.Subscribe(objectID)
}

// Durable is false: desired state lives with the process.
func (s *Store) Durable() bool { return false }

// Ready is nil while the store is open.
func (s *Store) Ready(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	return nil
}

// Close drops everything the store holds and ends every subscription.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.data = newData()
	s.broadcast.Close(ErrClosed)
	return nil
}

// data is every map of one store, replaced wholesale when a transaction
// fails.
type data struct {
	objects  map[string]store.Object
	observed map[string]observedRow
	events   map[string][]store.Event
	seq      map[string]int64
	values   map[string]valueRow
	leases   map[string]leaseRow
	// revoked is the jti of every token revoked before it expired, against
	// the instant after which the row is no longer worth keeping.
	revoked map[string]time.Time
	// keys is the registry of environment keys, by jti.
	keys map[string]store.Key
	// used is the spawn ledger of design 022: how many children each sandbox
	// has created in total.
	used map[string]int
	// operations is the worker queue of design 021 and workers the
	// registrations its phase is computed from, keyed environment/worker.
	operations map[string]store.Operation
	workers    map[string]store.Worker
}

type observedRow struct {
	environment string
	state       driver.State
}

type valueRow struct {
	version int
	wrapped []byte
	sealed  []byte
}

type leaseRow struct {
	holder  string
	address string
	expires time.Time
}

func newData() *data {
	return &data{
		objects:  map[string]store.Object{},
		observed: map[string]observedRow{},
		events:   map[string][]store.Event{},
		seq:      map[string]int64{},
		values:   map[string]valueRow{},
		leases:   map[string]leaseRow{},
		revoked:  map[string]time.Time{},
		keys:     map[string]store.Key{},
		used:     map[string]int{},

		operations: map[string]store.Operation{},
		workers:    map[string]store.Worker{},
	}
}

// clone is the transaction's undo: a copy deep enough that a write inside the
// transaction cannot reach the snapshot.
func (d *data) clone() *data {
	n := newData()
	for k, v := range d.objects {
		n.objects[k] = cloneObject(v)
	}
	for k, v := range d.observed {
		n.observed[k] = observedRow{environment: v.environment, state: cloneState(v.state)}
	}
	for k, v := range d.events {
		events := make([]store.Event, len(v))
		for i, e := range v {
			e.Payload = slices.Clone(e.Payload)
			events[i] = e
		}
		n.events[k] = events
	}
	maps.Copy(n.seq, d.seq)
	for k, v := range d.values {
		v.wrapped, v.sealed = slices.Clone(v.wrapped), slices.Clone(v.sealed)
		n.values[k] = v
	}
	maps.Copy(n.leases, d.leases)
	maps.Copy(n.revoked, d.revoked)
	maps.Copy(n.keys, d.keys)
	maps.Copy(n.used, d.used)
	for k, v := range d.operations {
		n.operations[k] = cloneOperation(v)
	}
	maps.Copy(n.workers, d.workers)
	return n
}

func cloneObject(o store.Object) store.Object {
	o.Labels = maps.Clone(o.Labels)
	o.Data = slices.Clone(o.Data)
	o.Status = slices.Clone(o.Status)
	o.LastApplied = slices.Clone(o.LastApplied)
	return o
}

func cloneState(s driver.State) driver.State {
	s.Labels = maps.Clone(s.Labels)
	if s.ExitCode != nil {
		code := *s.ExitCode
		s.ExitCode = &code
	}
	return s
}

// txn is the transaction handed to fn. It assumes the store's mutex is held
// for its whole life, which is why the store has no accessor outside Tx: a
// second lock from inside fn would deadlock.
type txn struct {
	d          *data
	env        store.Envelope
	journalCap int
	// appended is every journal row this transaction wrote, as it was
	// stored, which Tx publishes once the transaction succeeds.
	appended []store.Event
}

func (t *txn) Desired() store.Desired   { return desired{t.d} }
func (t *txn) Observed() store.Observed { return observed{t.d} }
func (t *txn) Journal() store.Journal   { return journal{t.d, t.journalCap, &t.appended} }
func (t *txn) Values() store.Values     { return values{t.d, t.env} }
func (t *txn) Leases() store.Leases     { return leases{t.d} }

func (t *txn) Revocations() store.Revocations { return revocations{t.d} }
func (t *txn) Keys() store.Keys               { return keys{t.d} }
func (t *txn) Ledger() store.Ledger           { return ledger{t.d} }
func (t *txn) Operations() store.Operations   { return operations{t.d} }

type desired struct{ d *data }

func (x desired) Put(ctx context.Context, obj store.Object, ifVersion int64) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	current, held := x.d.objects[obj.ID]
	version := ifVersion + 1
	if ifVersion == 0 && held && obj.Kind == store.KindEnvironment && current.Kind == obj.Kind && !current.DeletedAt.IsZero() {
		// An environment's id is its name, so a create takes the row a
		// deleted one of its name left, at the version after it.
		version, held = current.Version+1, false
	}
	switch {
	case ifVersion == 0 && held:
		return 0, store.ErrVersionConflict
	case ifVersion != 0 && !held:
		return 0, store.ErrNotFound
	case ifVersion != 0 && !current.DeletedAt.IsZero():
		return 0, store.ErrNotFound
	case ifVersion != 0 && current.Version != ifVersion:
		return 0, store.ErrVersionConflict
	case ifVersion != 0 && obj.Sources != nil && !slices.Contains(obj.Sources, current.Phase):
		return 0, fmt.Errorf("%w: the %s %s is %s", store.ErrIllegalTransition, strings.ToLower(obj.Kind), obj.ID, current.Phase)
	}
	for id, other := range x.d.objects {
		if id != obj.ID && other.DeletedAt.IsZero() &&
			other.Kind == obj.Kind && other.Owner == obj.Owner && other.Name == obj.Name {
			return 0, store.ErrNameTaken
		}
	}
	now := time.Now().UTC()
	row := cloneObject(obj)
	row.Version = version
	row.UpdatedAt = now
	row.Sources = nil
	if held {
		row.CreatedAt = current.CreatedAt
		row.LastApplied = slices.Clone(current.LastApplied)
	} else {
		row.CreatedAt = now
	}
	x.d.objects[obj.ID] = row
	return row.Version, nil
}

func (x desired) Get(ctx context.Context, kind, id string) (store.Object, error) {
	if err := ctx.Err(); err != nil {
		return store.Object{}, err
	}
	row, held := x.d.objects[id]
	if !held || row.Kind != kind || !row.DeletedAt.IsZero() {
		return store.Object{}, store.ErrNotFound
	}
	return cloneObject(row), nil
}

func (x desired) ByName(ctx context.Context, kind, owner, name string) (store.Object, error) {
	if err := ctx.Err(); err != nil {
		return store.Object{}, err
	}
	for _, row := range x.d.objects {
		if row.Kind == kind && row.Owner == owner && row.Name == name && row.DeletedAt.IsZero() {
			return cloneObject(row), nil
		}
	}
	return store.Object{}, store.ErrNotFound
}

func (x desired) List(ctx context.Context, kind string, f store.Filter, p store.Page) ([]store.Object, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	var rows []store.Object
	for _, row := range x.d.objects {
		if row.Kind != kind || !row.DeletedAt.IsZero() || row.ID <= p.Cursor {
			continue
		}
		if !matches(f, row.Owner, row.Phase, row.Environment, row.ID, row.Labels) {
			continue
		}
		rows = append(rows, cloneObject(row))
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	rows, next := store.PageOf(rows, p, func(o store.Object) string { return o.ID })
	return rows, next, nil
}

func (x desired) Delete(ctx context.Context, kind, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	row, held := x.d.objects[id]
	if !held || row.Kind != kind || !slices.Contains(store.RowSources(store.RowDeleted), string(rowState(row))) {
		return fmt.Errorf("%w: %w", store.ErrNotFound, store.ErrIllegalTransition)
	}
	row.DeletedAt = time.Now().UTC()
	row.UpdatedAt = row.DeletedAt
	row.Version++
	x.d.objects[id] = row
	return nil
}

// rowState is the state of an object's row as RowTable names it.
func rowState(row store.Object) store.RowState {
	if row.DeletedAt.IsZero() {
		return store.RowLive
	}
	return store.RowDeleted
}

func (x desired) Count(ctx context.Context, kind, owner string) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, row := range x.d.objects {
		if row.Kind == kind && row.Owner == owner && row.DeletedAt.IsZero() && row.Phase != store.PhaseDeleting {
			n++
		}
	}
	return n, nil
}

func (x desired) PutStatus(ctx context.Context, kind, id, phase string, sources []string, status []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	row, held := x.d.objects[id]
	if !held || row.Kind != kind || !row.DeletedAt.IsZero() {
		return store.ErrNotFound
	}
	if sources != nil && !slices.Contains(sources, row.Phase) {
		return fmt.Errorf("%w: the %s %s is %s", store.ErrIllegalTransition, strings.ToLower(kind), id, row.Phase)
	}
	if phase != "" {
		row.Phase = phase
	}
	row.Status = slices.Clone(status)
	row.UpdatedAt = time.Now().UTC()
	x.d.objects[id] = row
	return nil
}

func (x desired) LastApplied(ctx context.Context, id string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	row, held := x.d.objects[id]
	if !held {
		return nil, store.ErrNotFound
	}
	return slices.Clone(row.LastApplied), nil
}

func (x desired) SetLastApplied(ctx context.Context, id string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	row, held := x.d.objects[id]
	if !held {
		return store.ErrNotFound
	}
	row.LastApplied = slices.Clone(data)
	row.UpdatedAt = time.Now().UTC()
	x.d.objects[id] = row
	return nil
}

type observed struct{ d *data }

func (x observed) Put(ctx context.Context, environment string, s driver.State) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	x.d.observed[s.ID] = observedRow{environment: environment, state: cloneState(s)}
	return nil
}

func (x observed) Get(ctx context.Context, id string) (driver.State, string, error) {
	if err := ctx.Err(); err != nil {
		return driver.State{}, "", err
	}
	row, held := x.d.observed[id]
	if !held {
		return driver.State{}, "", store.ErrNotFound
	}
	return cloneState(row.state), row.environment, nil
}

func (x observed) List(ctx context.Context, f store.Filter, p store.Page) ([]driver.State, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	var rows []driver.State
	for id, row := range x.d.observed {
		if id <= p.Cursor {
			continue
		}
		if !matches(f, row.state.Owner, string(row.state.Phase), row.environment, id, row.state.Labels) {
			continue
		}
		rows = append(rows, cloneState(row.state))
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	rows, next := store.PageOf(rows, p, func(s driver.State) string { return s.ID })
	return rows, next, nil
}

func (x observed) Rebuild(ctx context.Context, environment string, states []driver.State) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for id, row := range x.d.observed {
		if row.environment == environment {
			delete(x.d.observed, id)
		}
	}
	for _, s := range states {
		x.d.observed[s.ID] = observedRow{environment: environment, state: cloneState(s)}
	}
	return nil
}

type journal struct {
	d        *data
	cap      int
	appended *[]store.Event
}

func (x journal) Append(ctx context.Context, e store.Event) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if e.ObjectID == "" || e.Type == "" {
		return 0, errors.New("store: an event carries an object and a type")
	}
	x.d.seq[e.ObjectID]++
	e.Seq = x.d.seq[e.ObjectID]
	if e.ID == "" {
		e.ID = store.EventID()
	}
	if e.At.IsZero() {
		e.At = time.Now().UTC()
	}
	e.Payload = slices.Clone(e.Payload)
	held := append(x.d.events[e.ObjectID], e)
	// The sequence keeps counting past a dropped record, so the feed pages
	// by the same numbers and a reader never sees one reused.
	if x.cap > 0 && len(held) > x.cap {
		held = slices.Delete(held, 0, len(held)-x.cap)
	}
	x.d.events[e.ObjectID] = held
	*x.appended = append(*x.appended, e)
	return e.Seq, nil
}

// Pending reads each object's lowest unfinished sequence first and holds it
// to the due time after, so a deferred event blocks its own object's later
// events and no other object's.
func (x journal) Pending(ctx context.Context, limit int, now time.Time) ([]store.Event, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = store.DefaultPageLimit
	}
	var heads []store.Event
	for _, events := range x.d.events {
		head, found := store.Event{}, false
		for _, e := range events {
			if !e.AckedAt.IsZero() || !e.DroppedAt.IsZero() {
				continue
			}
			if !found || e.Seq < head.Seq {
				head, found = e, true
			}
		}
		if !found || head.NextAttemptAt.After(now) {
			continue
		}
		head.Payload = slices.Clone(head.Payload)
		heads = append(heads, head)
	}
	sort.Slice(heads, func(i, j int) bool { return heads[i].ID < heads[j].ID })
	if len(heads) > limit {
		heads = heads[:limit]
	}
	return heads, nil
}

func (x journal) Undelivered(ctx context.Context) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, events := range x.d.events {
		for _, e := range events {
			if e.AckedAt.IsZero() && e.DroppedAt.IsZero() {
				n++
			}
		}
	}
	return n, nil
}

func (x journal) Delivery(ctx context.Context, id string) (store.DeliveryState, error) {
	if err := ctx.Err(); err != nil {
		return store.ParseDeliveryState(""), err
	}
	for _, events := range x.d.events {
		for _, e := range events {
			if e.ID == id {
				return store.DeliveryOf(e), nil
			}
		}
	}
	return store.ParseDeliveryState(""), store.ErrNotFound
}

// Acknowledge, Drop and Defer are the writers of an event's delivery. The
// first two end a pending event; Defer records one failed attempt of a
// pending event and is no step.
func (x journal) Acknowledge(ctx context.Context, id string, at time.Time) error {
	return x.finish(ctx, id, store.DeliveryDelivered, func(e *store.Event) { e.AckedAt = at.UTC() })
}

func (x journal) Drop(ctx context.Context, id string, at time.Time) error {
	return x.finish(ctx, id, store.DeliveryDropped, func(e *store.Event) { e.DroppedAt = at.UTC() })
}

func (x journal) Defer(ctx context.Context, id string, next time.Time) error {
	return x.finish(ctx, id, store.DeliveryPending, func(e *store.Event) {
		e.Attempts++
		e.NextAttemptAt = next.UTC()
	})
}

// finish applies one delivery outcome to one row. An id no row holds is
// ErrNotFound: the caller read it from Pending, so its absence is a fact
// worth reporting rather than a write that quietly did nothing. An event that
// is not pending is left as it is and the write is ErrIllegalTransition.
func (x journal) finish(ctx context.Context, id string, to store.DeliveryState, apply func(*store.Event)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for object, events := range x.d.events {
		for i := range events {
			if events[i].ID != id {
				continue
			}
			// A write to pending is the record of an attempt, which only a
			// pending event takes; any other write is a step of the table.
			from := store.DeliveryOf(events[i])
			if from != store.DeliveryPending || (to != store.DeliveryPending && !store.DeliveryTable.Can(from, to)) {
				return fmt.Errorf("%w: the event %s is %s", store.ErrIllegalTransition, id, from)
			}
			apply(&events[i])
			x.d.events[object] = events
			return nil
		}
	}
	return store.ErrNotFound
}

func (x journal) ByObject(ctx context.Context, objectID string, p store.Page) ([]store.Event, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	cursor := int64(0)
	if p.Cursor != "" {
		parsed, err := strconv.ParseInt(p.Cursor, 10, 64)
		if err != nil {
			return nil, "", errors.New("store: the page cursor is not a sequence")
		}
		cursor = parsed
	}
	var rows []store.Event
	for _, e := range x.d.events[objectID] {
		if cursor > 0 && e.Seq >= cursor {
			continue
		}
		e.Payload = slices.Clone(e.Payload)
		rows = append(rows, e)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Seq > rows[j].Seq })
	rows, next := store.PageOf(rows, p, func(e store.Event) string { return strconv.FormatInt(e.Seq, 10) })
	return rows, next, nil
}

// After reads one object's rows above seq, oldest first.
func (x journal) After(ctx context.Context, objectID string, seq int64, limit int) ([]store.Event, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var rows []store.Event
	for _, e := range x.d.events[objectID] {
		if e.Seq <= seq {
			continue
		}
		e.Payload = slices.Clone(e.Payload)
		rows = append(rows, e)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Seq < rows[j].Seq })
	if size := (store.Page{Limit: limit}).Size(); len(rows) > size {
		rows = rows[:size]
	}
	return rows, nil
}

// Prune forgets finished rows only. An event still waiting for the sink is
// older than the retention long before it is undeliverable, and design 009
// decides when it is given up, not the retention. Each object's newest row
// stays, which is the contract both adapters share: Postgres counts an
// object's next sequence from the rows it holds.
func (x journal) Prune(ctx context.Context, before time.Time) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	n := 0
	for id, events := range x.d.events {
		newest := int64(0)
		for _, e := range events {
			newest = max(newest, e.Seq)
		}
		kept := events[:0]
		for _, e := range events {
			finished := !e.AckedAt.IsZero() || !e.DroppedAt.IsZero()
			if e.At.Before(before) && finished && e.Seq != newest {
				n++
				continue
			}
			kept = append(kept, e)
		}
		x.d.events[id] = kept
	}
	return n, nil
}

type values struct {
	d   *data
	env store.Envelope
}

func (x values) Put(ctx context.Context, secretID string, plaintext []byte) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	wrapped, sealed, err := x.env.Seal(plaintext)
	if err != nil {
		return 0, err
	}
	row := x.d.values[secretID]
	row.version++
	row.wrapped, row.sealed = wrapped, sealed
	x.d.values[secretID] = row
	return row.version, nil
}

func (x values) Open(ctx context.Context, secretID string) ([]byte, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	row, held := x.d.values[secretID]
	if !held {
		return nil, 0, store.ErrNotFound
	}
	plaintext, err := x.env.Open(row.wrapped, row.sealed)
	if err != nil {
		return nil, 0, err
	}
	return plaintext, row.version, nil
}

func (x values) Delete(ctx context.Context, secretID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, held := x.d.values[secretID]; !held {
		return store.ErrNotFound
	}
	delete(x.d.values, secretID)
	return nil
}

func (x values) Rewrap(ctx context.Context, oldKEK, newKEK []byte) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	old, next, err := store.RewrapKeys(oldKEK, newKEK)
	if err != nil {
		return 0, err
	}
	rewrapped := make(map[string][]byte, len(x.d.values))
	for id, row := range x.d.values {
		wrapped, err := store.RewrapKey(old, next, row.wrapped)
		if err != nil {
			return 0, err
		}
		rewrapped[id] = wrapped
	}
	for id, wrapped := range rewrapped {
		row := x.d.values[id]
		row.wrapped = wrapped
		x.d.values[id] = row
	}
	x.env.Adopt(next)
	return len(rewrapped), nil
}

type leases struct{ d *data }

func (x leases) Acquire(ctx context.Context, name, holder, address string, ttl time.Duration) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	now := time.Now().UTC()
	current, held := x.d.leases[name]
	if held && current.holder != holder && current.expires.After(now) {
		return false, nil
	}
	x.d.leases[name] = leaseRow{holder: holder, address: address, expires: now.Add(ttl)}
	return true, nil
}

func (x leases) Get(ctx context.Context, name string) (store.Lease, error) {
	if err := ctx.Err(); err != nil {
		return store.Lease{}, err
	}
	current, held := x.d.leases[name]
	if !held {
		return store.Lease{}, nil
	}
	return store.Lease{Name: name, Holder: current.holder, Address: current.address,
		Live: current.expires.After(time.Now().UTC())}, nil
}

// Holds needs no lock of its own: a transaction of this store holds the one
// mutex every other transaction waits on.
func (x leases) Holds(ctx context.Context, name, holder string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	current, held := x.d.leases[name]
	return held && current.holder == holder && current.expires.After(time.Now().UTC()), nil
}

func (x leases) Release(ctx context.Context, name, holder string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if current, held := x.d.leases[name]; held && current.holder == holder {
		delete(x.d.leases, name)
	}
	return nil
}

// matches is the store filter over one row's indexed columns.
func matches(f store.Filter, owner, phase, environment, id string, labels map[string]string) bool {
	switch {
	case f.Owner != "" && f.Owner != owner:
		return false
	case f.Phase != "" && f.Phase != phase:
		return false
	case f.Environment != "" && f.Environment != environment:
		return false
	case len(f.IDs) > 0 && !slices.Contains(f.IDs, id):
		return false
	}
	for k, v := range f.Labels {
		if labels[k] != v {
			return false
		}
	}
	return true
}

// revocations is the list a verifier asks before it trusts a token cellad
// minted. It holds one instant per jti, the exp the token carried, so the
// sweep drops a row once no token could still present it.
type revocations struct{ d *data }

func (x revocations) Revoke(ctx context.Context, jti string, exp time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if jti == "" {
		return errors.New("store: a revocation names a jti")
	}
	// A revocation is idempotent: a rotation or a recovery that retried
	// revokes a jti it already revoked, and the later exp is the one that
	// keeps the row alive long enough.
	if current, held := x.d.revoked[jti]; held && current.After(exp) {
		return nil
	}
	x.d.revoked[jti] = exp.UTC()
	return nil
}

func (x revocations) Revoked(ctx context.Context, jti string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	_, held := x.d.revoked[jti]
	return held, nil
}

func (x revocations) Forget(ctx context.Context, before time.Time) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	n := 0
	for jti, exp := range x.d.revoked {
		if exp.Before(before) {
			delete(x.d.revoked, jti)
			n++
		}
	}
	return n, nil
}

// keys is the registry of environment keys: one row per minted key, by jti.
type keys struct{ d *data }

func (x keys) Record(ctx context.Context, k store.Key) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if k.JTI == "" || k.Environment == "" {
		return errors.New("store: a key record names its jti and its environment")
	}
	if _, held := x.d.keys[k.JTI]; held {
		return fmt.Errorf("store: the key %s is already recorded", k.JTI)
	}
	k.MintedAt, k.ExpiresAt, k.RevokedAt = k.MintedAt.UTC(), k.ExpiresAt.UTC(), k.RevokedAt.UTC()
	x.d.keys[k.JTI] = k
	return nil
}

// keyState is the state of an environment key as KeyTable names it.
func keyState(k store.Key) store.KeyState {
	if k.RevokedAt.IsZero() {
		return store.KeyActive
	}
	return store.KeyRevoked
}

func (x keys) Revoke(ctx context.Context, jti string, at time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	k, held := x.d.keys[jti]
	if !held {
		return fmt.Errorf("%w: the key %s is not active", store.ErrIllegalTransition, jti)
	}
	if keyState(k) == store.KeyActive {
		k.RevokedAt = at.UTC()
		x.d.keys[jti] = k
		return nil
	}
	// A key revoked already keeps the earlier of the two instants.
	if k.RevokedAt.After(at) {
		k.RevokedAt = at.UTC()
		x.d.keys[jti] = k
	}
	return fmt.Errorf("%w: the key %s is not active", store.ErrIllegalTransition, jti)
}

func (x keys) List(ctx context.Context, environment string, p store.Page) ([]store.Key, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	var rows []store.Key
	for _, k := range x.d.keys {
		if k.Environment == environment && k.JTI > p.Cursor {
			rows = append(rows, k)
		}
	}
	slices.SortFunc(rows, func(a, b store.Key) int { return strings.Compare(a.JTI, b.JTI) })
	page, next := store.PageOf(rows, p, func(k store.Key) string { return k.JTI })
	return page, next, nil
}

func (x keys) Get(ctx context.Context, jti string) (store.Key, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.Key{}, false, err
	}
	k, held := x.d.keys[jti]
	return k, held, nil
}

func (x keys) Forget(ctx context.Context, before time.Time) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	n := 0
	for jti, k := range x.d.keys {
		if k.ExpiresAt.Before(before) {
			delete(x.d.keys, jti)
			n++
		}
	}
	return n, nil
}

// ledger is the spawn budget of design 022. The count is the whole row: the
// budget it is judged against travels with the debit, because the manifest
// already holds it and one number has one source of truth.
type ledger struct{ d *data }

func (x ledger) Debit(ctx context.Context, parentID string, budget int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if parentID == "" {
		return errors.New("store: a debit names a sandbox")
	}
	if x.d.used[parentID] >= budget {
		return store.ErrBudgetExhausted
	}
	x.d.used[parentID]++
	return nil
}

func (x ledger) Credit(ctx context.Context, parentID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if n := x.d.used[parentID]; n > 0 {
		x.d.used[parentID] = n - 1
	}
	return nil
}

func (x ledger) Used(ctx context.Context, parentID string) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return x.d.used[parentID], nil
}

func (x ledger) Forget(ctx context.Context, parentID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	delete(x.d.used, parentID)
	return nil
}

// operations is the worker queue of design 021 in memory: the rows a worker
// claims from, and the registrations an environment's phase is computed from.
type operations struct{ d *data }

func (x operations) Enqueue(ctx context.Context, op store.Operation) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if op.ID == "" || op.Environment == "" || op.Type == "" {
		return errors.New("store: an operation names an id, an environment and a type")
	}
	if _, held := x.d.operations[op.ID]; held {
		return store.ErrVersionConflict
	}
	row := cloneOperation(op)
	if len(row.State) == 0 {
		row.State = store.OperationQueued
	}
	if err := store.OperationTable.CheckStart(row.State); err != nil {
		return fmt.Errorf("store: enqueueing operation %s: %w", op.ID, err)
	}
	if row.CreatedAt.IsZero() {
		row.CreatedAt = time.Now().UTC()
	}
	x.d.operations[op.ID] = row
	return nil
}

func (x operations) Claim(ctx context.Context, environment, worker string, n int, lapsed time.Time) ([]store.Operation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if environment == "" || worker == "" {
		return nil, errors.New("store: a claim names an environment and a worker")
	}
	if n <= 0 {
		return nil, nil
	}
	// The lease is read from the workers table, not from the row: a claim
	// held by a worker still heartbeating is that worker's however old it
	// is, and one held by a worker that went away is anybody's.
	live := map[string]bool{}
	for _, w := range x.d.workers {
		if w.Environment == environment {
			live[w.Worker] = !w.LastHeartbeat.Before(lapsed)
		}
	}
	claimable := make([]store.Operation, 0, n)
	for _, op := range x.d.operations {
		switch {
		case op.Environment != environment:
		case store.OperationTable.Can(op.State, store.OperationClaimed):
			claimable = append(claimable, op)
		case op.State == store.OperationClaimed && op.ClaimedBy != worker && !live[op.ClaimedBy]:
			claimable = append(claimable, op)
		}
	}
	slices.SortFunc(claimable, func(a, b store.Operation) int {
		if a.CreatedAt.Equal(b.CreatedAt) {
			return strings.Compare(a.ID, b.ID)
		}
		return a.CreatedAt.Compare(b.CreatedAt)
	})
	if len(claimable) > n {
		claimable = claimable[:n]
	}
	now := time.Now().UTC()
	out := make([]store.Operation, 0, len(claimable))
	for _, op := range claimable {
		op.State, op.ClaimedBy, op.ClaimedAt = store.OperationClaimed, worker, now
		op.Attempts++
		x.d.operations[op.ID] = op
		out = append(out, cloneOperation(op))
	}
	return out, nil
}

func (x operations) Acknowledge(ctx context.Context, opID string, result []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	op, held := x.d.operations[opID]
	if !held {
		return store.ErrNotFound
	}
	if !store.OperationTable.Can(op.State, store.OperationDone) {
		return nil // the answer the caller was given stands
	}
	op.State, op.Result = store.OperationDone, slices.Clone(result)
	x.d.operations[opID] = op
	return nil
}

func (x operations) Get(ctx context.Context, opID string) (store.Operation, error) {
	if err := ctx.Err(); err != nil {
		return store.Operation{}, err
	}
	op, held := x.d.operations[opID]
	if !held {
		return store.Operation{}, store.ErrNotFound
	}
	return cloneOperation(op), nil
}

func (x operations) Register(ctx context.Context, w store.Worker) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if w.Environment == "" || w.Worker == "" {
		return errors.New("store: a registration names an environment and a worker")
	}
	if w.LastHeartbeat.IsZero() {
		w.LastHeartbeat = time.Now()
	}
	w.LastHeartbeat = w.LastHeartbeat.UTC()
	x.d.workers[w.Environment+"/"+w.Worker] = w
	return nil
}

func (x operations) Heartbeat(ctx context.Context, environment, worker string, at time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	key := environment + "/" + worker
	w, held := x.d.workers[key]
	if !held {
		return store.ErrNotFound
	}
	w.LastHeartbeat = at.UTC()
	x.d.workers[key] = w
	return nil
}

func (x operations) Workers(ctx context.Context, environment string) ([]store.Worker, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := make([]store.Worker, 0, len(x.d.workers))
	for _, w := range x.d.workers {
		if w.Environment == environment {
			out = append(out, w)
		}
	}
	slices.SortFunc(out, func(a, b store.Worker) int { return strings.Compare(a.Worker, b.Worker) })
	return out, nil
}

func (x operations) Forget(ctx context.Context, environment, worker string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	delete(x.d.workers, environment+"/"+worker)
	return nil
}

func (x operations) Prune(ctx context.Context, before time.Time) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	n := 0
	for id, op := range x.d.operations {
		if op.State == store.OperationDone && op.CreatedAt.Before(before) {
			delete(x.d.operations, id)
			n++
		}
	}
	return n, nil
}

func cloneOperation(op store.Operation) store.Operation {
	op.Payload = slices.Clone(op.Payload)
	op.Result = slices.Clone(op.Result)
	return op
}
