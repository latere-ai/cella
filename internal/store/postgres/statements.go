// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	v1 "latere.ai/x/cella/manifest/v1"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"latere.ai/x/cella/internal/store"
	driver "latere.ai/x/cella/runtime"
)

// querier is what a statement runs on: the pool outside a transaction and the
// transaction inside one.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// txn is the method sets of design 010 over one transaction.
type txn struct {
	q     querier
	env   store.Envelope
	store *Store
	// appended is every journal row this transaction wrote, which Tx
	// publishes once the commit succeeded.
	appended []store.Event
}

func (t *txn) Desired() store.Desired   { return desired{t.q, t.env} }
func (t *txn) Observed() store.Observed { return observed{t.q} }
func (t *txn) Journal() store.Journal   { return journal{t.q, &t.appended} }
func (t *txn) Values() store.Values     { return values{t.q, t.env} }
func (t *txn) Leases() store.Leases     { return leases{t.q, t.store} }

func (t *txn) Revocations() store.Revocations { return revocations{t.q} }
func (t *txn) Keys() store.Keys               { return keys{t.q} }
func (t *txn) Ledger() store.Ledger           { return ledger{t.q} }
func (t *txn) Operations() store.Operations   { return operations{t.q} }

// The constraints a write can violate, and what each one means to a caller.
const (
	uniqueViolation  = "23505"
	objectPrimaryKey = "objects_pkey"
	objectLiveName   = "objects_live_name"
)

const objectColumns = `id, kind, owner, name, environment, phase, labels, data, status, last_applied, version, created_at, updated_at, sealed_key, sealed`

// desired is the objects table. A sandbox row's environment values and gateway
// credential are sealed under env on the way in and opened on the way out
// (credentials.go), so what a caller reads is the object it wrote.
type desired struct {
	q   querier
	env store.Envelope
}

func (x desired) Put(ctx context.Context, obj store.Object, ifVersion int64) (int64, error) {
	labels, err := labelsText(obj.Labels)
	if err != nil {
		return 0, err
	}
	rawData, rawStatus, wrapped, sealed, err := seal(x.env, obj)
	if err != nil {
		return 0, err
	}
	data, status := jsonText(rawData), jsonText(rawStatus)
	if ifVersion == 0 {
		var version int64
		err := x.q.QueryRow(ctx, `insert into objects (id, kind, owner, name, environment, phase, labels, data, status, sealed_key, sealed)
			values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`+insteadOfDeleted+` returning version`,
			obj.ID, obj.Kind, obj.Owner, obj.Name, obj.Environment, obj.Phase, labels, data, status, wrapped, sealed).Scan(&version)
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, store.ErrVersionConflict
		}
		if err != nil {
			return 0, writeError(err, "creating the object")
		}
		return version, nil
	}
	var version int64
	err = x.q.QueryRow(ctx, `update objects set owner = $3, name = $4, environment = $5, phase = $6,
			labels = $7, data = $8, status = $9, sealed_key = $11, sealed = $12,
			version = version + 1, updated_at = now()
		where id = $1 and kind = $2 and version = $10 and `+liveRow+`
			and ($13::text[] is null or `+heldPhase+` = any($13::text[])) returning version`,
		obj.ID, obj.Kind, obj.Owner, obj.Name, obj.Environment, obj.Phase, labels, data, status, ifVersion, wrapped, sealed,
		obj.Sources).Scan(&version)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, x.whyNoRow(ctx, obj.Kind, obj.ID, ifVersion)
	}
	if err != nil {
		return 0, writeError(err, "writing the object")
	}
	return version, nil
}

// insteadOfDeleted lets a create of an environment take the row a deleted one
// of its name left. An environment's id is its name, so without it a name
// could be used once. The version goes on from the deleted row's, and a
// condition on the deleted environment never holds of the new one. Every
// other kind has an id of its own that no create names twice.
const insteadOfDeleted = `
			on conflict (id) do update set owner = excluded.owner, name = excluded.name, environment = excluded.environment,
				phase = excluded.phase, labels = excluded.labels, data = excluded.data, status = excluded.status,
				sealed_key = excluded.sealed_key, sealed = excluded.sealed, last_applied = null,
				version = objects.version + 1, created_at = now(), updated_at = now(), deleted_at = null
			where objects.kind = '` + store.KindEnvironment + `' and excluded.kind = objects.kind and objects.deleted_at is not null`

// heldPhase is the phase a row holds, read from the status the controller
// writes and not from the denormalized column: the status is what a sandbox, a
// volume and an environment carry in common and what a reader is served, so it
// is what a write is checked against.
const heldPhase = `coalesce(status->>'phase', phase)`

// liveRow is the condition of a write of a row that has not been deleted. It
// is RowLive spelled as the column that derives it.
const liveRow = `deleted_at is null`

// whyNoRow tells a conditional write that matched nothing from a row that is
// not there at all, and from one whose phase the write may not leave, which are
// different answers to the caller. A row another writer deleted is not there.
func (x desired) whyNoRow(ctx context.Context, kind, id string, ifVersion int64) error {
	var (
		version int64
		phase   string
		live    bool
	)
	err := x.q.QueryRow(ctx, `select version, `+heldPhase+`, `+liveRow+` from objects where id = $1 and kind = $2`, id, kind).
		Scan(&version, &phase, &live)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !live) {
		return store.ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("store: reading the object's version: %w", err)
	}
	if version != ifVersion {
		return store.ErrVersionConflict
	}
	return fmt.Errorf("%w: the %s %s is %s", store.ErrIllegalTransition, strings.ToLower(kind), id, phase)
}

func (x desired) Get(ctx context.Context, kind, id string) (store.Object, error) {
	row := x.q.QueryRow(ctx, `select `+objectColumns+` from objects where id = $1 and kind = $2 and deleted_at is null`, id, kind)
	return x.scan(row)
}

func (x desired) ByName(ctx context.Context, kind, owner, name string) (store.Object, error) {
	row := x.q.QueryRow(ctx, `select `+objectColumns+` from objects
		where kind = $1 and owner = $2 and name = $3 and deleted_at is null`, kind, owner, name)
	return x.scan(row)
}

func (x desired) List(ctx context.Context, kind string, f store.Filter, p store.Page) ([]store.Object, string, error) {
	where := []string{`kind = $1`, `deleted_at is null`}
	args := []any{kind}
	where, args, err := narrow(where, args, f, p.Cursor)
	if err != nil {
		return nil, "", err
	}
	args = append(args, p.Size()+1)
	query := `select ` + objectColumns + ` from objects where ` + strings.Join(where, " and ") +
		` order by id limit $` + strconv.Itoa(len(args))
	rows, err := x.q.Query(ctx, query, args...)
	if err != nil {
		return nil, "", fmt.Errorf("store: listing objects: %w", err)
	}
	defer rows.Close()
	var out []store.Object
	for rows.Next() {
		obj, err := x.scan(rows)
		if err != nil {
			return nil, "", err
		}
		out = append(out, obj)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("store: reading the objects: %w", err)
	}
	out, next := store.PageOf(out, p, func(o store.Object) string { return o.ID })
	return out, next, nil
}

// Delete marks the row deleted. A sandbox's row also drops its environment
// values and its gateway credential, sealed or not: nothing reads a deleted
// row's object again.
func (x desired) Delete(ctx context.Context, kind, id string) error {
	strip := ""
	if kind == store.KindSandbox {
		strip = ", " + stripCredentials
	}
	tag, err := x.q.Exec(ctx, `update objects set deleted_at = now(), updated_at = now(), version = version + 1`+strip+`
		where id = $1 and kind = $2 and `+rowState+` = any($3)`, id, kind, store.RowSources(store.RowDeleted))
	if err != nil {
		return fmt.Errorf("store: deleting the object: %w", err)
	}
	if tag.RowsAffected() == 0 {
		// The row is gone or already deleted: either way nothing is left to
		// end, and a second delete is a step the lifecycle does not have.
		return fmt.Errorf("%w: %w", store.ErrNotFound, store.ErrIllegalTransition)
	}
	return nil
}

// rowState is the state of an object's row as RowTable names it, derived from
// the column the delete sets.
const rowState = `(case when deleted_at is null then 'live' else 'deleted' end)`

func (x desired) Count(ctx context.Context, kind, owner string) (int, error) {
	var n int
	err := x.q.QueryRow(ctx, `select count(*) from objects
		where kind = $1 and owner = $2 and deleted_at is null and phase <> $3`, kind, owner, store.PhaseDeleting).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("store: counting the owner's objects: %w", err)
	}
	return n, nil
}

func (x desired) PutStatus(ctx context.Context, kind, id, phase string, sources []string, status []byte) error {
	if kind == store.KindSandbox && x.env.Ready() {
		return x.putSandboxStatus(ctx, id, phase, sources, status)
	}
	tag, err := x.q.Exec(ctx, `update objects set status = $3, phase = coalesce(nullif($4, ''), phase), updated_at = now()
		where id = $1 and kind = $2 and `+liveRow+` and ($5::text[] is null or `+heldPhase+` = any($5::text[]))`,
		id, kind, jsonText(status), phase, sources)
	if err != nil {
		return fmt.Errorf("store: writing the status: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return x.whyNoStatus(ctx, kind, id)
	}
	return nil
}

// whyNoStatus tells a status write that matched nothing: no live row has the
// id, or the row's phase is not one the write may leave.
func (x desired) whyNoStatus(ctx context.Context, kind, id string) error {
	var phase string
	err := x.q.QueryRow(ctx, `select `+heldPhase+` from objects where id = $1 and kind = $2 and `+liveRow, id, kind).Scan(&phase)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("store: reading the object's phase: %w", err)
	}
	return fmt.Errorf("%w: the %s %s is %s", store.ErrIllegalTransition, strings.ToLower(kind), id, phase)
}

// putSandboxStatus is PutStatus for a sandbox on a store that seals: the
// credential a status carries is sealed with the environment the row already
// holds, so the row is read, opened, and written back whole.
func (x desired) putSandboxStatus(ctx context.Context, id, phase string, sources []string, status []byte) error {
	obj := store.Object{Kind: store.KindSandbox, ID: id}
	var wrapped, sealed []byte
	err := x.q.QueryRow(ctx, `select data, status, sealed_key, sealed from objects
		where id = $1 and kind = $2 and deleted_at is null for update`, id, store.KindSandbox).
		Scan(&obj.Data, &obj.Status, &wrapped, &sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("store: reading the object for its status: %w", err)
	}
	if err = unseal(x.env, &obj, wrapped, sealed); err != nil {
		return err
	}
	obj.Status = status
	data, encoded, wrapped, sealed, err := seal(x.env, obj)
	if err != nil {
		return err
	}
	tag, err := x.q.Exec(ctx, `update objects set data = $3, status = $4, sealed_key = $5, sealed = $6,
			phase = coalesce(nullif($7, ''), phase), updated_at = now()
		where id = $1 and kind = $2 and `+liveRow+` and ($8::text[] is null or `+heldPhase+` = any($8::text[]))`,
		id, store.KindSandbox, jsonText(data), jsonText(encoded), wrapped, sealed, phase, sources)
	if err != nil {
		return fmt.Errorf("store: writing the status: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return x.whyNoStatus(ctx, store.KindSandbox, id)
	}
	return nil
}

func (x desired) LastApplied(ctx context.Context, id string) ([]byte, error) {
	var applied []byte
	err := x.q.QueryRow(ctx, `select last_applied from objects where id = $1`, id).Scan(&applied)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: reading the last applied state: %w", err)
	}
	return applied, nil
}

func (x desired) SetLastApplied(ctx context.Context, id string, data []byte) error {
	tag, err := x.q.Exec(ctx, `update objects set last_applied = $2, updated_at = now() where id = $1`, id, jsonText(data))
	if err != nil {
		return fmt.Errorf("store: writing the last applied state: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return store.ErrNotFound
	}
	return nil
}

type observed struct{ q querier }

const upsertObserved = `insert into observed (id, environment, owner, phase, labels, state, updated_at)
	values ($1, $2, $3, $4, $5, $6, now())
	on conflict (id) do update set environment = excluded.environment, owner = excluded.owner,
		phase = excluded.phase, labels = excluded.labels, state = excluded.state, updated_at = now()`

func (x observed) Put(ctx context.Context, environment string, s driver.State) error {
	s = validUTF8State(s)
	body, err := json.Marshal(s, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("store: encoding the observed state: %w", err)
	}
	labels, err := labelsText(s.Labels)
	if err != nil {
		return err
	}
	if _, err := x.q.Exec(ctx, upsertObserved, s.ID, environment, s.Owner, s.Phase, labels, string(body)); err != nil {
		return fmt.Errorf("store: writing the observed state: %w", err)
	}
	return nil
}

// validUTF8State replaces bytes that are not valid UTF-8 in the text a driver
// reports from its substrate. driver.State encodes through its own
// MarshalJSON, which no call-site option reaches, so the text is cleaned
// before the encoder sees it.
func validUTF8State(s driver.State) driver.State {
	clean := func(v string) string { return strings.ToValidUTF8(v, "\uFFFD") }
	s.ID, s.Name, s.Owner, s.Phase = clean(s.ID), clean(s.Name), clean(s.Owner), v1.ParseSandboxPhase(clean(string(s.Phase)))
	s.Reason, s.Isolation, s.MeshID, s.Parent = clean(s.Reason), clean(s.Isolation), clean(s.MeshID), clean(s.Parent)
	if s.Labels != nil {
		labels := make(map[string]string, len(s.Labels))
		for k, v := range s.Labels {
			labels[clean(k)] = clean(v)
		}
		s.Labels = labels
	}
	s.Ports = slices.Clone(s.Ports)
	for i := range s.Ports {
		s.Ports[i].Name, s.Ports[i].State, s.Ports[i].URL = clean(s.Ports[i].Name), clean(s.Ports[i].State), clean(s.Ports[i].URL)
	}
	s.Conditions = slices.Clone(s.Conditions)
	for i := range s.Conditions {
		c := &s.Conditions[i]
		c.Type, c.Status, c.Reason, c.Message = clean(c.Type), clean(c.Status), clean(c.Reason), clean(c.Message)
	}
	if s.Resize != nil {
		r := *s.Resize
		r.Reason, r.Message = clean(r.Reason), clean(r.Message)
		s.Resize = &r
	}
	if s.Paths != nil {
		p := *s.Paths
		p.Home, p.Tmp = clean(p.Home), clean(p.Tmp)
		s.Paths = &p
	}
	return s
}

func (x observed) Get(ctx context.Context, id string) (driver.State, string, error) {
	var (
		environment string
		body        []byte
	)
	err := x.q.QueryRow(ctx, `select environment, state from observed where id = $1`, id).Scan(&environment, &body)
	if errors.Is(err, pgx.ErrNoRows) {
		return driver.State{}, "", store.ErrNotFound
	}
	if err != nil {
		return driver.State{}, "", fmt.Errorf("store: reading the observed state: %w", err)
	}
	var state driver.State
	if err := json.Unmarshal(body, &state); err != nil {
		return driver.State{}, "", fmt.Errorf("store: decoding the observed state: %w", err)
	}
	return state, environment, nil
}

func (x observed) List(ctx context.Context, f store.Filter, p store.Page) ([]driver.State, string, error) {
	where := []string{`true`}
	where, args, err := narrow(where, nil, f, p.Cursor)
	if err != nil {
		return nil, "", err
	}
	args = append(args, p.Size()+1)
	query := `select state from observed where ` + strings.Join(where, " and ") +
		` order by id limit $` + strconv.Itoa(len(args))
	rows, err := x.q.Query(ctx, query, args...)
	if err != nil {
		return nil, "", fmt.Errorf("store: listing the observed states: %w", err)
	}
	defer rows.Close()
	var out []driver.State
	for rows.Next() {
		var body []byte
		if err := rows.Scan(&body); err != nil {
			return nil, "", fmt.Errorf("store: reading an observed state: %w", err)
		}
		var state driver.State
		if err := json.Unmarshal(body, &state); err != nil {
			return nil, "", fmt.Errorf("store: decoding an observed state: %w", err)
		}
		out = append(out, state)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("store: reading the observed states: %w", err)
	}
	out, next := store.PageOf(out, p, func(s driver.State) string { return s.ID })
	return out, next, nil
}

func (x observed) Rebuild(ctx context.Context, environment string, states []driver.State) error {
	if _, err := x.q.Exec(ctx, `delete from observed where environment = $1`, environment); err != nil {
		return fmt.Errorf("store: clearing the environment's observed rows: %w", err)
	}
	for _, s := range states {
		if err := x.Put(ctx, environment, s); err != nil {
			return err
		}
	}
	return nil
}

type journal struct {
	q        querier
	appended *[]store.Event
}

func (x journal) Append(ctx context.Context, e store.Event) (int64, error) {
	if e.ObjectID == "" || e.Type == "" {
		return 0, errors.New("store: an event carries an object and a type")
	}
	if e.ID == "" {
		e.ID = store.EventID()
	}
	if e.At.IsZero() {
		e.At = time.Now().UTC()
	}
	if err := store.DeliveryTable.CheckStart(store.DeliveryOf(e)); err != nil {
		return 0, fmt.Errorf("store: appending to the journal: %w", err)
	}
	// The next sequence is read from the rows the object has, so two appends
	// of one object take turns: each holds the object's lock until its
	// transaction ends, and the statement after it sees what the other wrote.
	if _, err := x.q.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended($1::text, 0))`, e.ObjectID); err != nil {
		return 0, fmt.Errorf("store: waiting to append to the journal: %w", err)
	}
	var seq int64
	err := x.q.QueryRow(ctx, `insert into events (id, object_id, seq, type, at, payload, acked_at)
		select $1, $2, coalesce(max(seq), 0) + 1, $3, $4, $5, $6 from events where object_id = $2
		returning seq`, e.ID, e.ObjectID, e.Type, e.At, jsonText(e.Payload), nullTime(e.AckedAt)).Scan(&seq)
	if err != nil {
		return 0, fmt.Errorf("store: appending to the journal: %w", err)
	}
	e.Seq = seq
	*x.appended = append(*x.appended, e)
	return seq, nil
}

// Pending takes each object's lowest unfinished sequence in a subquery and
// filters by the due time outside it. Filtering first would let sequence two
// overtake a deferred sequence one, which is the one ordering the contract
// promises.
func (x journal) Pending(ctx context.Context, limit int, now time.Time) ([]store.Event, error) {
	if limit <= 0 {
		limit = store.DefaultPageLimit
	}
	rows, err := x.q.Query(ctx, `select id, object_id, seq, type, at, payload, attempts,
			coalesce(next_attempt_at, to_timestamp(0))
		from (
			select distinct on (object_id) id, object_id, seq, type, at, payload, attempts, next_attempt_at
			from events where acked_at is null and dropped_at is null
			order by object_id, seq
		) head
		where next_attempt_at is null or next_attempt_at <= $1
		order by id limit $2`, now, limit)
	if err != nil {
		return nil, fmt.Errorf("store: reading what the journal has pending: %w", err)
	}
	defer rows.Close()
	var out []store.Event
	for rows.Next() {
		var e store.Event
		if err := rows.Scan(&e.ID, &e.ObjectID, &e.Seq, &e.Type, &e.At, &e.Payload,
			&e.Attempts, &e.NextAttemptAt); err != nil {
			return nil, fmt.Errorf("store: reading a pending journal row: %w", err)
		}
		if e.NextAttemptAt.Unix() == 0 {
			e.NextAttemptAt = time.Time{}
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: reading what the journal has pending: %w", err)
	}
	return out, nil
}

func (x journal) Undelivered(ctx context.Context) (int, error) {
	var n int
	err := x.q.QueryRow(ctx,
		`select count(*) from events where acked_at is null and dropped_at is null`).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("store: counting what the journal has undelivered: %w", err)
	}
	return n, nil
}

// deliveryState is the delivery state of an event as DeliveryTable names it,
// derived from the two columns the outcomes set.
const deliveryState = `(case when acked_at is not null then 'delivered'
	when dropped_at is not null then 'dropped' else 'pending' end)`

func (x journal) Delivery(ctx context.Context, id string) (store.DeliveryState, error) {
	var state string
	err := x.q.QueryRow(ctx, `select `+deliveryState+` from events where id = $1`, id).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.ParseDeliveryState(""), store.ErrNotFound
	}
	if err != nil {
		return store.ParseDeliveryState(""), fmt.Errorf("store: reading the delivery of an event: %w", err)
	}
	return store.ParseDeliveryState(state), nil
}

// Acknowledge, Drop and Defer are the writers of an event's delivery. The
// first two end a pending event, the states with a step to delivered and to
// dropped; Defer records one failed attempt of a pending event and is no step.
func (x journal) Acknowledge(ctx context.Context, id string, at time.Time) error {
	return x.finish(ctx, `update events set acked_at = $2 where id = $1 and `+deliveryState+` = any($3::text[])`,
		id, at, store.DeliverySources(store.DeliveryDelivered))
}

func (x journal) Drop(ctx context.Context, id string, at time.Time) error {
	return x.finish(ctx, `update events set dropped_at = $2 where id = $1 and `+deliveryState+` = any($3::text[])`,
		id, at, store.DeliverySources(store.DeliveryDropped))
}

func (x journal) Defer(ctx context.Context, id string, next time.Time) error {
	return x.finish(ctx, `update events set attempts = attempts + 1, next_attempt_at = $2
		where id = $1 and `+deliveryState+` = any($3::text[])`,
		id, next, []string{string(store.DeliveryPending)})
}

// finish applies one delivery outcome. An id no row holds is ErrNotFound: the
// caller read it from Pending, so its absence is a fact worth reporting
// rather than a write that quietly did nothing. An event that is not pending
// is left as it is and the write is ErrIllegalTransition.
func (x journal) finish(ctx context.Context, statement, id string, at time.Time, from []string) error {
	tag, err := x.q.Exec(ctx, statement, id, at.UTC(), from)
	if err != nil {
		return fmt.Errorf("store: recording a delivery outcome: %w", err)
	}
	if tag.RowsAffected() > 0 {
		return nil
	}
	var state string
	err = x.q.QueryRow(ctx, `select `+deliveryState+` from events where id = $1`, id).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("store: recording a delivery outcome: %w", err)
	}
	return fmt.Errorf("%w: the event %s is %s", store.ErrIllegalTransition, id, state)
}

// nullTime is a zero time as SQL null, so an unset column stays unset.
func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC()
}

func (x journal) ByObject(ctx context.Context, objectID string, p store.Page) ([]store.Event, string, error) {
	cursor := int64(0)
	if p.Cursor != "" {
		parsed, err := strconv.ParseInt(p.Cursor, 10, 64)
		if err != nil {
			return nil, "", errors.New("store: the page cursor is not a sequence")
		}
		cursor = parsed
	}
	rows, err := x.q.Query(ctx, `select id, object_id, seq, type, at, payload from events
		where object_id = $1 and ($2 = 0 or seq < $2) order by seq desc limit $3`,
		objectID, cursor, p.Size()+1)
	if err != nil {
		return nil, "", fmt.Errorf("store: reading the journal: %w", err)
	}
	defer rows.Close()
	var out []store.Event
	for rows.Next() {
		var e store.Event
		if err := rows.Scan(&e.ID, &e.ObjectID, &e.Seq, &e.Type, &e.At, &e.Payload); err != nil {
			return nil, "", fmt.Errorf("store: reading a journal row: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("store: reading the journal: %w", err)
	}
	out, next := store.PageOf(out, p, func(e store.Event) string {
		return strconv.FormatInt(e.Seq, 10)
	})
	return out, next, nil
}

// After reads one object's rows above seq, oldest first, over the unique
// index on (object_id, seq).
func (x journal) After(ctx context.Context, objectID string, seq int64, limit int) ([]store.Event, error) {
	rows, err := x.q.Query(ctx, `select id, object_id, seq, type, at, payload from events
		where object_id = $1 and seq > $2 order by seq limit $3`,
		objectID, seq, (store.Page{Limit: limit}).Size())
	if err != nil {
		return nil, fmt.Errorf("store: reading the journal: %w", err)
	}
	defer rows.Close()
	var out []store.Event
	for rows.Next() {
		var e store.Event
		if err := rows.Scan(&e.ID, &e.ObjectID, &e.Seq, &e.Type, &e.At, &e.Payload); err != nil {
			return nil, fmt.Errorf("store: reading a journal row: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: reading the journal: %w", err)
	}
	return out, nil
}

// Prune forgets finished rows only. An event still waiting for the sink is
// older than the retention long before it is undeliverable, and design 009
// decides when it is given up, not the retention.
//
// Each object's newest row stays whatever its age. Append takes an object's
// next sequence from the rows this table holds, so a prune that took every
// row of an object would start it again at one and hand a reader a number it
// has already seen.
func (x journal) Prune(ctx context.Context, before time.Time) (int, error) {
	tag, err := x.q.Exec(ctx, `delete from events e
		where e.at < $1 and (e.acked_at is not null or e.dropped_at is not null)
			and e.seq < (select max(m.seq) from events m where m.object_id = e.object_id)`, before)
	if err != nil {
		return 0, fmt.Errorf("store: pruning the journal: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

type values struct {
	q   querier
	env store.Envelope
}

func (x values) Put(ctx context.Context, secretID string, plaintext []byte) (int, error) {
	wrapped, sealed, err := x.env.Seal(plaintext)
	if err != nil {
		return 0, err
	}
	var version int
	err = x.q.QueryRow(ctx, `insert into secret_values (secret_id, version, wrapped_key, ciphertext)
		values ($1, 1, $2, $3)
		on conflict (secret_id) do update set version = secret_values.version + 1,
			wrapped_key = excluded.wrapped_key, ciphertext = excluded.ciphertext, updated_at = now()
		returning version`, secretID, wrapped, sealed).Scan(&version)
	if err != nil {
		return 0, fmt.Errorf("store: writing the secret value: %w", err)
	}
	return version, nil
}

func (x values) Open(ctx context.Context, secretID string) ([]byte, int, error) {
	var (
		version         int
		wrapped, sealed []byte
	)
	err := x.q.QueryRow(ctx, `select version, wrapped_key, ciphertext from secret_values where secret_id = $1`,
		secretID).Scan(&version, &wrapped, &sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, 0, store.ErrNotFound
	}
	if err != nil {
		return nil, 0, fmt.Errorf("store: reading the secret value: %w", err)
	}
	plaintext, err := x.env.Open(wrapped, sealed)
	if err != nil {
		return nil, 0, err
	}
	return plaintext, version, nil
}

func (x values) Delete(ctx context.Context, secretID string) error {
	tag, err := x.q.Exec(ctx, `delete from secret_values where secret_id = $1`, secretID)
	if err != nil {
		return fmt.Errorf("store: deleting the secret value: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return store.ErrNotFound
	}
	return nil
}

// Rewrap reads every row's wrapped data key, moves it to the new key, and
// writes the one column back: each secret value's, and each sandbox row's
// whose credentials are sealed. The ciphertext columns are neither read nor
// written, so a rotation moves no value and produces no plaintext beyond the
// data key it is rewrapping. Each write is conditional on the wrapped key it
// read: a row a writer sealed again in between holds a key under the old key
// and a value the rotation never read, so the rotation fails whole, inside
// its transaction, rather than leave that row to the old key.
func (x values) Rewrap(ctx context.Context, oldKEK, newKEK []byte) (int, error) {
	old, next, err := store.RewrapKeys(oldKEK, newKEK)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, table := range []struct {
		read, write, what string
	}{
		{`select secret_id, wrapped_key from secret_values order by secret_id`,
			`update secret_values set wrapped_key = $2 where secret_id = $1 and wrapped_key = $3`, "the secret value"},
		{`select id, sealed_key from objects where sealed_key is not null order by id`,
			`update objects set sealed_key = $2 where id = $1 and sealed_key = $3`, "the sealed sandbox credentials"},
	} {
		moved, err := x.rewrap(ctx, old, next, table.read, table.write, table.what)
		if err != nil {
			return 0, err
		}
		n += moved
	}
	x.env.Adopt(next)
	return n, nil
}

// rewrap moves the wrapped data key of every row read selects, an id and a
// key, and writes each back with write, which is conditional on the key read.
func (x values) rewrap(ctx context.Context, old, next store.Envelope, read, write, what string) (int, error) {
	rows, err := x.q.Query(ctx, read)
	if err != nil {
		return 0, fmt.Errorf("store: reading %s to rewrap: %w", what, err)
	}
	type rewrapped struct {
		id                string
		previous, wrapped []byte
	}
	var out []rewrapped
	for rows.Next() {
		var row rewrapped
		if err = rows.Scan(&row.id, &row.previous); err != nil {
			rows.Close()
			return 0, err
		}
		if row.wrapped, err = store.RewrapKey(old, next, row.previous); err != nil {
			rows.Close()
			return 0, err
		}
		out = append(out, row)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return 0, err
	}
	for _, row := range out {
		tag, err := x.q.Exec(ctx, write, row.id, row.wrapped, row.previous)
		if err != nil {
			return 0, fmt.Errorf("store: rewrapping %s: %w", what, err)
		}
		if tag.RowsAffected() != 1 {
			return 0, fmt.Errorf("store: %s of %s changed during the rotation, so nothing was rotated: run it again with no replica writing: %w",
				what, row.id, store.ErrVersionConflict)
		}
	}
	return len(out), nil
}

// The lease statements, which the renewal loop runs as well as this method
// set, so the conditional upsert has one statement in one place.
const (
	acquireLease = `insert into leases (name, holder, expires_at, address)
		values ($1, $2, now() + make_interval(secs => $3), nullif($4, ''))
		on conflict (name) do update set holder = excluded.holder, expires_at = excluded.expires_at, address = excluded.address
		where leases.holder = excluded.holder or leases.expires_at < now()`
	releaseLease = `delete from leases where name = $1 and holder = $2`
	getLease     = `select holder, coalesce(address, ''), expires_at > now() from leases where name = $1`
	holdsLease   = `select 1 from leases where name = $1 and holder = $2 and expires_at > now() for share`
)

type leases struct {
	q     querier
	store *Store
}

func (x leases) Acquire(ctx context.Context, name, holder, address string, ttl time.Duration) (bool, error) {
	tag, err := x.q.Exec(ctx, acquireLease, name, holder, ttl.Seconds(), address)
	if err != nil {
		return false, fmt.Errorf("store: acquiring the lease %s: %w", name, err)
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	x.store.remember(name, holder, address, ttl)
	return true, nil
}

func (x leases) Get(ctx context.Context, name string) (store.Lease, error) {
	out := store.Lease{Name: name}
	err := x.q.QueryRow(ctx, getLease, name).Scan(&out.Holder, &out.Address, &out.Live)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.Lease{}, nil
	}
	if err != nil {
		return store.Lease{}, fmt.Errorf("store: reading the lease %s: %w", name, err)
	}
	return out, nil
}

func (x leases) Holds(ctx context.Context, name, holder string) (bool, error) {
	var one int
	err := x.q.QueryRow(ctx, holdsLease, name, holder).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: reading the lease %s: %w", name, err)
	}
	return true, nil
}

func (x leases) Release(ctx context.Context, name, holder string) error {
	x.store.forget(name)
	if _, err := x.q.Exec(ctx, releaseLease, name, holder); err != nil {
		return fmt.Errorf("store: releasing the lease %s: %w", name, err)
	}
	return nil
}

// narrow turns a filter and a page cursor into conditions over the columns
// both objects and observed carry under the same names.
func narrow(where []string, args []any, f store.Filter, cursor string) ([]string, []any, error) {
	add := func(condition string, value any) {
		args = append(args, value)
		where = append(where, fmt.Sprintf(condition, len(args)))
	}
	if f.Owner != "" {
		add("owner = $%d", f.Owner)
	}
	if f.Phase != "" {
		add("phase = $%d", f.Phase)
	}
	if f.Environment != "" {
		add("environment = $%d", f.Environment)
	}
	if len(f.Labels) > 0 {
		labels, err := labelsText(f.Labels)
		if err != nil {
			return nil, nil, err
		}
		add("labels @> $%d", labels)
	}
	if len(f.IDs) > 0 {
		add("id = any($%d)", f.IDs)
	}
	if cursor != "" {
		add("id > $%d", cursor)
	}
	return where, args, nil
}

// scan reads one objects row, with a sandbox's sealed values put back.
func (x desired) scan(row pgx.Row) (store.Object, error) {
	var (
		obj             store.Object
		wrapped, sealed []byte
	)
	err := row.Scan(&obj.ID, &obj.Kind, &obj.Owner, &obj.Name, &obj.Environment, &obj.Phase,
		&obj.Labels, &obj.Data, &obj.Status, &obj.LastApplied, &obj.Version, &obj.CreatedAt, &obj.UpdatedAt,
		&wrapped, &sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.Object{}, store.ErrNotFound
	}
	if err != nil {
		return store.Object{}, fmt.Errorf("store: reading the object: %w", err)
	}
	if err := unseal(x.env, &obj, wrapped, sealed); err != nil {
		return store.Object{}, err
	}
	return obj, nil
}

// writeError turns the constraints of the objects table into the answers
// design 008 gives a caller: a name another live row holds, and a row that
// moved since it was read.
func writeError(err error, what string) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == uniqueViolation {
		switch pgErr.ConstraintName {
		case objectLiveName:
			return store.ErrNameTaken
		case objectPrimaryKey:
			return store.ErrVersionConflict
		}
	}
	return fmt.Errorf("store: %s: %w", what, err)
}

// revocations is the list a verifier asks before it trusts a token cellad
// minted: one row per jti, against the exp the token carried.
type revocations struct{ q querier }

func (x revocations) Revoke(ctx context.Context, jti string, exp time.Time) error {
	if jti == "" {
		return errors.New("store: a revocation names a jti")
	}
	// A revocation is idempotent, because a rotation or a recovery that
	// retried revokes a jti it already revoked. The later exp wins, so the
	// row outlives every token that could present it.
	_, err := x.q.Exec(ctx, `insert into revocations (jti, exp) values ($1, $2)
		on conflict (jti) do update set exp = greatest(revocations.exp, excluded.exp)`, jti, exp.UTC())
	if err != nil {
		return fmt.Errorf("store: revoking %s: %w", jti, err)
	}
	return nil
}

func (x revocations) Revoked(ctx context.Context, jti string) (bool, error) {
	var found bool
	err := x.q.QueryRow(ctx, `select exists (select 1 from revocations where jti = $1)`, jti).Scan(&found)
	if err != nil {
		return false, fmt.Errorf("store: reading the revocation of %s: %w", jti, err)
	}
	return found, nil
}

func (x revocations) Forget(ctx context.Context, before time.Time) (int, error) {
	tag, err := x.q.Exec(ctx, `delete from revocations where exp < $1`, before)
	if err != nil {
		return 0, fmt.Errorf("store: forgetting expired revocations: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// keys is the registry of environment keys: one row per minted key, by jti,
// in the table environment_keys.
type keys struct{ q querier }

func (x keys) Record(ctx context.Context, k store.Key) error {
	if k.JTI == "" || k.Environment == "" {
		return errors.New("store: a key record names its jti and its environment")
	}
	var revoked *time.Time
	if !k.RevokedAt.IsZero() {
		at := k.RevokedAt.UTC()
		revoked = &at
	}
	_, err := x.q.Exec(ctx, `insert into environment_keys (jti, environment, subject, minted_at, expires_at, revoked_at)
		values ($1, $2, $3, $4, $5, $6)`,
		k.JTI, k.Environment, k.Subject, k.MintedAt.UTC(), k.ExpiresAt.UTC(), revoked)
	if err != nil {
		return fmt.Errorf("store: recording the key %s: %w", k.JTI, err)
	}
	return nil
}

// Revoke ends an active key: the states with a step to revoked, derived from
// revoked_at. A key that is not active, or has no record, is left as it is and
// the write is ErrIllegalTransition; a revocation stamped earlier than the
// recorded one still replaces its instant, which moves the mark and not the
// state, so the earliest mark is kept whichever revocation came first.
func (x keys) Revoke(ctx context.Context, jti string, at time.Time) error {
	tag, err := x.q.Exec(ctx, `update environment_keys set revoked_at = $2
		where jti = $1 and `+keyState+` = any($3::text[])`, jti, at.UTC(), store.KeySources(store.KeyRevoked))
	if err != nil {
		return fmt.Errorf("store: marking the key %s revoked: %w", jti, err)
	}
	if tag.RowsAffected() > 0 {
		return nil
	}
	// The key is revoked already, or has no record. A revocation stamped
	// earlier than the recorded one replaces it: the instant moves, the
	// state does not.
	if _, err = x.q.Exec(ctx, `update environment_keys set revoked_at = $2
		where jti = $1 and revoked_at > $2`, jti, at.UTC()); err != nil {
		return fmt.Errorf("store: marking the key %s revoked: %w", jti, err)
	}
	return fmt.Errorf("%w: the key %s is not active", store.ErrIllegalTransition, jti)
}

// keyState is the state of an environment key as KeyTable names it, derived
// from the column the revocation sets.
const keyState = `(case when revoked_at is null then 'active' else 'revoked' end)`

func (x keys) List(ctx context.Context, environment string, p store.Page) ([]store.Key, string, error) {
	rows, err := x.q.Query(ctx, `select jti, environment, subject, minted_at, expires_at, revoked_at
		from environment_keys where environment = $1 and jti > $2 order by jti limit $3`,
		environment, p.Cursor, p.Size()+1)
	if err != nil {
		return nil, "", fmt.Errorf("store: listing the keys of %s: %w", environment, err)
	}
	defer rows.Close()
	var out []store.Key
	for rows.Next() {
		var (
			k       store.Key
			revoked *time.Time
		)
		if err := rows.Scan(&k.JTI, &k.Environment, &k.Subject, &k.MintedAt, &k.ExpiresAt, &revoked); err != nil {
			return nil, "", fmt.Errorf("store: reading a key of %s: %w", environment, err)
		}
		if revoked != nil {
			k.RevokedAt = revoked.UTC()
		}
		k.MintedAt, k.ExpiresAt = k.MintedAt.UTC(), k.ExpiresAt.UTC()
		out = append(out, k)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("store: listing the keys of %s: %w", environment, err)
	}
	page, next := store.PageOf(out, p, func(k store.Key) string { return k.JTI })
	return page, next, nil
}

func (x keys) Get(ctx context.Context, jti string) (store.Key, bool, error) {
	var (
		k       store.Key
		revoked *time.Time
	)
	err := x.q.QueryRow(ctx, `select jti, environment, subject, minted_at, expires_at, revoked_at
		from environment_keys where jti = $1`, jti).
		Scan(&k.JTI, &k.Environment, &k.Subject, &k.MintedAt, &k.ExpiresAt, &revoked)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.Key{}, false, nil
	}
	if err != nil {
		return store.Key{}, false, fmt.Errorf("store: reading the key %s: %w", jti, err)
	}
	if revoked != nil {
		k.RevokedAt = revoked.UTC()
	}
	k.MintedAt, k.ExpiresAt = k.MintedAt.UTC(), k.ExpiresAt.UTC()
	return k, true, nil
}

func (x keys) Forget(ctx context.Context, before time.Time) (int, error) {
	tag, err := x.q.Exec(ctx, `delete from environment_keys where expires_at < $1`, before)
	if err != nil {
		return 0, fmt.Errorf("store: forgetting expired keys: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// ledger is the spawn budget of design 022: one row per sandbox holding how
// many children it has created in total. The budget is not a column, so the
// debit carries the number it is conditional on.
type ledger struct{ q querier }

// Debit inserts the first child's row and raises every later one, both under
// the same condition, so two concurrent debits at one remaining unit yield
// one success. The insert conflicts on the primary key and the update's where
// clause decides; a statement that changed no row found the budget spent.
func (x ledger) Debit(ctx context.Context, parentID string, budget int) error {
	if parentID == "" {
		return errors.New("store: a debit names a sandbox")
	}
	if budget <= 0 {
		return store.ErrBudgetExhausted
	}
	tag, err := x.q.Exec(ctx, `insert into ledger (sandbox_id, used) values ($1, 1)
		on conflict (sandbox_id) do update set used = ledger.used + 1, updated_at = now()
		where ledger.used < $2`, parentID, budget)
	if err != nil {
		return fmt.Errorf("store: debiting the spawn budget of %s: %w", parentID, err)
	}
	if tag.RowsAffected() == 0 {
		return store.ErrBudgetExhausted
	}
	return nil
}

func (x ledger) Credit(ctx context.Context, parentID string) error {
	_, err := x.q.Exec(ctx, `update ledger set used = used - 1, updated_at = now()
		where sandbox_id = $1 and used > 0`, parentID)
	if err != nil {
		return fmt.Errorf("store: crediting the spawn budget of %s: %w", parentID, err)
	}
	return nil
}

func (x ledger) Used(ctx context.Context, parentID string) (int, error) {
	var used int
	err := x.q.QueryRow(ctx, `select coalesce(max(used), 0) from ledger where sandbox_id = $1`, parentID).Scan(&used)
	if err != nil {
		return 0, fmt.Errorf("store: reading the spawn budget of %s: %w", parentID, err)
	}
	return used, nil
}

func (x ledger) Forget(ctx context.Context, parentID string) error {
	if _, err := x.q.Exec(ctx, `delete from ledger where sandbox_id = $1`, parentID); err != nil {
		return fmt.Errorf("store: forgetting the spawn ledger of %s: %w", parentID, err)
	}
	return nil
}

const operationColumns = `id, environment, sandbox_id, type, payload, state, claimed_by, claimed_at, attempts, result, created_at`

// operations is the worker queue of design 021: the rows a worker claims
// from, and the registrations an environment's phase is computed from. The
// claim is one statement, so two replicas handing work to two workers cannot
// hand the same row to both.
type operations struct{ q querier }

func (x operations) Enqueue(ctx context.Context, op store.Operation) error {
	if op.ID == "" || op.Environment == "" || op.Type == "" {
		return errors.New("store: an operation names an id, an environment and a type")
	}
	if len(op.State) == 0 {
		op.State = store.OperationQueued
	}
	if err := store.OperationTable.CheckStart(op.State); err != nil {
		return fmt.Errorf("store: enqueueing operation %s: %w", op.ID, err)
	}
	if op.CreatedAt.IsZero() {
		op.CreatedAt = time.Now().UTC()
	}
	_, err := x.q.Exec(ctx, `insert into operations
		(id, environment, sandbox_id, type, payload, state, attempts, created_at)
		values ($1, $2, $3, $4, $5, $6, $7, $8)`,
		op.ID, op.Environment, op.SandboxID, op.Type, jsonText(op.Payload), op.State, op.Attempts, op.CreatedAt.UTC())
	if err != nil {
		var pg *pgconn.PgError
		if errors.As(err, &pg) && pg.Code == uniqueViolation {
			return store.ErrVersionConflict
		}
		return fmt.Errorf("store: enqueueing operation %s: %w", op.ID, err)
	}
	return nil
}

// Claim takes rows nobody holds and rows whose holder stopped heartbeating,
// so a row is claimed once however many replicas claim at the same instant. A
// row nobody holds is queued, the states with a step to claimed; a row whose
// holder lapsed is claimed already and stays so under its new holder, which
// is the protocol of the claim and no step of the lifecycle.
//
// It runs in two statements of the caller's transaction. The first locks the
// candidates. The second takes, from the locked rows, those that are still
// claimable when read again. One statement is not enough: when another claim
// commits a row between this statement's snapshot and its lock, Postgres
// rechecks the row it locked but keeps the worker row it joined before, which
// for a row nobody held is no worker at all, so the new holder would read as
// lapsed and the row would be claimed twice. The second statement reads a
// snapshot taken after the lock was granted, which holds the other claim and
// its worker.
func (x operations) Claim(ctx context.Context, environment, worker string, n int, lapsed time.Time) ([]store.Operation, error) {
	if environment == "" || worker == "" {
		return nil, errors.New("store: a claim names an environment and a worker")
	}
	if n <= 0 {
		return nil, nil
	}
	// claimable is the claim's condition on a row o, read against the
	// workers table: queued, or claimed by another worker that is gone or
	// stopped heartbeating.
	const claimable = `(o.state = any($4::text[])
		or (o.state = $3 and o.claimed_by <> $2
			and not exists (select 1 from workers w
				where w.environment = o.environment and w.worker = o.claimed_by
					and w.last_heartbeat >= $5)))`
	locked, err := x.q.Query(ctx, `select o.id from operations o
		where o.environment = $1 and `+claimable+`
		order by o.created_at, o.id
		limit $6
		for update of o skip locked`,
		environment, worker, store.OperationClaimed, store.OperationSources(store.OperationClaimed), lapsed.UTC(), n)
	if err != nil {
		return nil, fmt.Errorf("store: locking operations of %s to claim: %w", environment, err)
	}
	ids, err := pgx.CollectRows(locked, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("store: locking operations of %s to claim: %w", environment, err)
	}
	if len(ids) == 0 {
		return []store.Operation{}, nil
	}
	rows, err := x.q.Query(ctx, `update operations o set
			state = $3, claimed_by = $2, claimed_at = now(), attempts = attempts + 1
		where o.environment = $1 and o.id = any($6::text[]) and `+claimable+`
		returning `+operationColumns, environment, worker, store.OperationClaimed,
		store.OperationSources(store.OperationClaimed), lapsed.UTC(), ids)
	if err != nil {
		return nil, fmt.Errorf("store: claiming operations of %s: %w", environment, err)
	}
	defer rows.Close()
	out := []store.Operation{}
	for rows.Next() {
		op, scanErr := scanOperation(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, op)
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("store: claiming operations of %s: %w", environment, err)
	}
	// returning has no order of its own, and a worker executes what it
	// claimed in the order the queue holds it.
	slices.SortFunc(out, func(a, b store.Operation) int {
		if a.CreatedAt.Equal(b.CreatedAt) {
			return strings.Compare(a.ID, b.ID)
		}
		return a.CreatedAt.Compare(b.CreatedAt)
	})
	return out, nil
}

func (x operations) Acknowledge(ctx context.Context, opID string, result []byte) error {
	tag, err := x.q.Exec(ctx, `update operations set state = $3, result = $2
		where id = $1 and state = any($4::text[])`, opID, jsonText(result),
		store.OperationDone, store.OperationSources(store.OperationDone))
	if err != nil {
		return fmt.Errorf("store: acknowledging operation %s: %w", opID, err)
	}
	if tag.RowsAffected() == 0 {
		// Either the row is gone, or it is already done and the answer the
		// caller was given stands.
		var found bool
		if err = x.q.QueryRow(ctx, `select exists (select 1 from operations where id = $1)`, opID).Scan(&found); err != nil {
			return fmt.Errorf("store: acknowledging operation %s: %w", opID, err)
		}
		if !found {
			return store.ErrNotFound
		}
	}
	return nil
}

func (x operations) Get(ctx context.Context, opID string) (store.Operation, error) {
	op, err := scanOperation(x.q.QueryRow(ctx, `select `+operationColumns+` from operations where id = $1`, opID))
	if err != nil {
		return store.Operation{}, err
	}
	return op, nil
}

func (x operations) Register(ctx context.Context, w store.Worker) error {
	if w.Environment == "" || w.Worker == "" {
		return errors.New("store: a registration names an environment and a worker")
	}
	if w.LastHeartbeat.IsZero() {
		w.LastHeartbeat = time.Now()
	}
	_, err := x.q.Exec(ctx, `insert into workers (environment, worker, replica, last_heartbeat)
		values ($1, $2, $3, $4)
		on conflict (environment, worker) do update
		set replica = excluded.replica, last_heartbeat = excluded.last_heartbeat`,
		w.Environment, w.Worker, w.Replica, w.LastHeartbeat.UTC())
	if err != nil {
		return fmt.Errorf("store: registering worker %s: %w", w.Worker, err)
	}
	return nil
}

func (x operations) Heartbeat(ctx context.Context, environment, worker string, at time.Time) error {
	tag, err := x.q.Exec(ctx, `update workers set last_heartbeat = $3
		where environment = $1 and worker = $2`, environment, worker, at.UTC())
	if err != nil {
		return fmt.Errorf("store: stamping worker %s: %w", worker, err)
	}
	if tag.RowsAffected() == 0 {
		return store.ErrNotFound
	}
	return nil
}

func (x operations) Workers(ctx context.Context, environment string) ([]store.Worker, error) {
	rows, err := x.q.Query(ctx, `select environment, worker, replica, last_heartbeat
		from workers where environment = $1 order by worker`, environment)
	if err != nil {
		return nil, fmt.Errorf("store: reading the workers of %s: %w", environment, err)
	}
	defer rows.Close()
	out := []store.Worker{}
	for rows.Next() {
		var w store.Worker
		if err = rows.Scan(&w.Environment, &w.Worker, &w.Replica, &w.LastHeartbeat); err != nil {
			return nil, fmt.Errorf("store: reading the workers of %s: %w", environment, err)
		}
		w.LastHeartbeat = w.LastHeartbeat.UTC()
		out = append(out, w)
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("store: reading the workers of %s: %w", environment, err)
	}
	return out, nil
}

func (x operations) Forget(ctx context.Context, environment, worker string) error {
	_, err := x.q.Exec(ctx, `delete from workers where environment = $1 and worker = $2`, environment, worker)
	if err != nil {
		return fmt.Errorf("store: forgetting worker %s: %w", worker, err)
	}
	return nil
}

func (x operations) Prune(ctx context.Context, before time.Time) (int, error) {
	tag, err := x.q.Exec(ctx, `delete from operations where state = $2 and created_at < $1`, before.UTC(), store.OperationDone)
	if err != nil {
		return 0, fmt.Errorf("store: forgetting finished operations: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

func scanOperation(row pgx.Row) (store.Operation, error) {
	var (
		op        store.Operation
		claimedBy *string
		claimedAt *time.Time
	)
	err := row.Scan(&op.ID, &op.Environment, &op.SandboxID, &op.Type, &op.Payload,
		&op.State, &claimedBy, &claimedAt, &op.Attempts, &op.Result, &op.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.Operation{}, store.ErrNotFound
	}
	if err != nil {
		return store.Operation{}, fmt.Errorf("store: reading an operation: %w", err)
	}
	if claimedBy != nil {
		op.ClaimedBy = *claimedBy
	}
	if claimedAt != nil {
		op.ClaimedAt = claimedAt.UTC()
	}
	op.CreatedAt = op.CreatedAt.UTC()
	return op, nil
}

// The json and jsonb columns take their values as text. A pooled endpoint
// runs in exec mode, where the server describes no parameter and the driver
// encodes each value from its Go type alone and sends it as text: a byte slice
// goes as bytea and reaches the column as a hex literal it refuses, and a Go
// map has no encoding at all. A string is sent as it is in every mode, and the
// server reads it as the column's type.

// jsonText is a JSON document as the text a jsonb parameter takes, and nil,
// SQL null, for an empty one, so a row with no document reads back as none
// rather than as the JSON literal null.
func jsonText(raw []byte) *string {
	if len(raw) == 0 {
		return nil
	}
	text := string(raw)
	return &text
}

// labelsText is a label set as the text of a jsonb object: the empty object
// for none, which is what a labels column holds for a row without labels.
func labelsText(labels map[string]string) (string, error) {
	if labels == nil {
		return "{}", nil
	}
	b, err := json.Marshal(labels, json.Deterministic(true), jsontext.AllowInvalidUTF8(true))
	if err != nil {
		return "", fmt.Errorf("store: encoding the labels: %w", err)
	}
	return string(b), nil
}
