// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json/v2"
	"io"
	"log/slog"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"latere.ai/x/pkg/authkit/issuertest"

	"latere.ai/x/cella/controller"
	"latere.ai/x/cella/internal/auth"
	"latere.ai/x/cella/internal/events"
	"latere.ai/x/cella/internal/store"
	"latere.ai/x/cella/internal/store/memory"
	v1 "latere.ai/x/cella/manifest/v1"
	"latere.ai/x/cella/runtime"
	"latere.ai/x/cella/runtime/native"
)

// recorded is a fixture whose API journals records, with the journal the test
// reads them back from and the issuer that minted its tokens.
type recorded struct {
	*fixture
	store  store.Store
	issuer *issuertest.Server
}

// setupRecorded is setup with design 009's emitter wired in. It repeats the
// fixture rather than changing it, so a test about records is not also a
// change to every other test's wiring.
func setupRecorded(t *testing.T) *recorded { return setupRecordedDriver(t, nil) }

// setupRecordedDriver is setupRecorded over a driver a case wraps, for a route
// whose records depend on a capability the native driver does not have.
func setupRecordedDriver(t *testing.T, wrap func(runtime.Driver) runtime.Driver) *recorded {
	t.Helper()
	return setupRecordedWith(t, recordedOptions{wrap: wrap})
}

// recordedOptions are what a case changes about the recorded fixture: the
// driver, the memory journal's ring per object, and the API's own options.
type recordedOptions struct {
	wrap       func(runtime.Driver) runtime.Driver
	journalCap int
	configure  func(*Options)
}

// setupRecordedWith is setupRecorded with the changes a case names.
func setupRecordedWith(t *testing.T, o recordedOptions) *recorded {
	t.Helper()
	wrap := o.wrap
	issuer := issuertest.New(t, issuertest.WithDefaultAudience("cella"))
	verifier, err := auth.NewVerifier(t.Context(), auth.VerifierOptions{
		Issuers: []string{issuer.URL()}, Audience: "cella",
	})
	if err != nil {
		t.Fatal(err)
	}
	d, err := native.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	var runtimeDriver runtime.Driver = d
	if wrap != nil {
		runtimeDriver = wrap(d)
	}
	s, err := memory.Open(memory.Options{JournalCap: o.journalCap})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	emitter := events.NewEmitter(store.EventJournal(s, store.Delivered), slog.New(slog.DiscardHandler))
	// The desired store is the sealed one, so a record about a Secret can be
	// made here and the canary that no record carries a value is asserted
	// against a value that was really stored.
	envelope, err := store.NewEnvelope(sealedKey)
	if err != nil {
		t.Fatal(err)
	}
	desired, err := controller.OpenSealedFileStore(t.TempDir(), envelope)
	if err != nil {
		t.Fatal(err)
	}
	c, err := controller.Open(t.Context(), controller.Options{
		Store: desired, Driver: runtimeDriver, Environment: "default", Events: emitter,
		TouchInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	runScheduler(t, c)
	options := Options{
		Controller: c, Verifier: verifier,
		Authorizer: auth.NewAuthorizer(&auth.OwnerPolicy{DefaultEnvironment: "default"}),
		Events:     emitter, Log: slog.New(slog.DiscardHandler),
	}
	if o.configure != nil {
		o.configure(&options)
	}
	h, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	return &recorded{fixture: &fixture{
		t: t, url: server.URL, issuerURL: issuer.URL(),
		alice: issuer.Mint(issuertest.Claims{Sub: "alice"}),
		bob:   issuer.Mint(issuertest.Claims{Sub: "bob"}), h: h, c: c,
	}, store: s, issuer: issuer}
}

// records reads one sandbox's journal, oldest first.
func (r *recorded) records(id string) []events.Record {
	r.t.Helper()
	var out []events.Record
	if err := r.store.Tx(r.t.Context(), func(tx store.Tx) error {
		rows, _, err := tx.Journal().ByObject(r.t.Context(), id, store.Page{})
		if err != nil {
			return err
		}
		for _, row := range slices.Backward(rows) {
			record, err := events.Rebuild(row.Payload, row.ID, row.Seq, row.Type, row.At)
			if err != nil {
				return err
			}
			out = append(out, record)
		}
		return nil
	}); err != nil {
		r.t.Fatal(err)
	}
	return out
}

// TestOperationsAreRecorded: an exec and both directions of a transfer each
// produce one record that names the operation, the request that asked for it,
// and nothing it carried.
func TestOperationsAreRecorded(t *testing.T) {
	f := setupRecorded(t)
	var obj struct {
		Status struct {
			ID string `json:"id"`
		} `json:"status"`
	}
	if err := json.Unmarshal(f.request("POST", "/v1/sandboxes?wait=1", f.alice, createBody, 201), &obj); err != nil {
		t.Fatal(err)
	}
	base := "/v1/sandboxes/" + obj.Status.ID
	f.upload(base+"/files?dest=/workspace", f.alice, "application/x-tar",
		archive(t, "canary.txt", "a-file-body-nobody-should-see"), 204)
	f.request("POST", base+"/exec?wait=1", f.alice,
		`{"command":["sh","-c","printf a-command-nobody-should-see; exit 3"]}`, 200)
	f.request("GET", base+"/files?path=/workspace/canary.txt", f.alice, "", 200)
	// A log read is a read, and design 009 names no type for one.
	f.request("GET", base+"/logs", f.alice, "", 200)

	var seen []events.Record
	for _, r := range f.records(obj.Status.ID) {
		if r.Type == events.TypeExec || r.Type == events.TypeFiles {
			seen = append(seen, r)
		}
	}
	if len(seen) != 3 {
		t.Fatalf("the journal holds %d operation record(s): %+v", len(seen), seen)
	}
	want := []struct {
		kind events.Type
		data string
	}{
		{events.TypeFiles, `"direction":"import"`},
		{events.TypeExec, `"exitCode":3`},
		{events.TypeFiles, `"direction":"export"`},
	}
	for i, r := range seen {
		if r.Type != want[i].kind || !strings.Contains(string(r.Data), want[i].data) {
			t.Errorf("record %d is %s %s, want %s carrying %s", i, r.Type, r.Data, want[i].kind, want[i].data)
		}
		if r.Sandbox == nil || r.Sandbox.ID != obj.Status.ID {
			t.Errorf("record %d names no sandbox in context: %+v", i, r)
		}
		if r.Subject != f.issuerURL+"|alice" {
			t.Errorf("record %d names the subject %q", i, r.Subject)
		}
		if r.RequestID == "" {
			t.Errorf("record %d carries no request id", i)
		}
		if r.Seq == 0 {
			t.Errorf("record %d took no sequence", i)
		}
	}
	// The paths a transfer names are workspace paths and not content.
	var files events.Files
	if err := json.Unmarshal(seen[2].Data, &files); err != nil {
		t.Fatal(err)
	}
	if len(files.Paths) != 1 || files.Paths[0] != "/workspace/canary.txt" || files.Bytes == 0 {
		t.Errorf("the export record is %+v", files)
	}
}

// TestEveryCommandThatEndedIsRecorded: each form of an exec leaves one record,
// with the exit code, or -1 for a command that ended with the caller who left.
// An attached terminal is a session and not a command, and leaves none.
func TestEveryCommandThatEndedIsRecorded(t *testing.T) {
	const run, hold = `{"command":["sh","-c","exit 3"]}`, `{"command":["sh","-c","echo up; exec sleep 60"]}`
	for _, tc := range []struct {
		name string
		exec func(f *recorded, base string)
		want []int
	}{
		{"waited for", func(f *recorded, base string) {
			f.request("POST", base+"/exec?wait=1", f.alice, run, 200)
		}, []int{3}},
		{"streamed", func(f *recorded, base string) {
			readFrames(f.t, f.openStream("POST", base+"/exec", f.alice, run).Body)
		}, []int{3}},
		{"streamed to a caller who left", func(f *recorded, base string) {
			res := f.openStream("POST", base+"/exec", f.alice, hold)
			if _, err := io.ReadFull(res.Body, make([]byte, 5+len("up\n"))); err != nil {
				f.t.Fatal(err)
			}
			_ = res.Body.Close()
		}, []int{-1}},
		{"over the socket", func(f *recorded, base string) {
			_, reader := f.attachTo(base+"/exec", f.alice, run)
			reader.ended(f.t)
		}, []int{3}},
		{"over the socket with a window", func(f *recorded, base string) {
			_, reader := f.attachTo(base+"/exec", f.alice, `{"command":["sh","-c","exit 3"],"cols":80,"rows":24}`)
			reader.ended(f.t)
		}, []int{3}},
		{"over the socket of a caller who left", func(f *recorded, base string) {
			conn, reader := f.attachTo(base+"/exec", f.alice, hold)
			reader.await(f.t, "up")
			_ = conn.Close()
		}, []int{-1}},
		{"an attached terminal", func(f *recorded, base string) {
			_, reader := f.attachTo(base+"/attach", f.alice, run)
			reader.ended(f.t)
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupRecorded(t)
			obj := f.sandbox("work")
			tc.exec(f, "/v1/sandboxes/"+obj.Status.ID)
			var got []int
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				got = nil
				for _, r := range f.records(obj.Status.ID) {
					if r.Type != events.TypeExec {
						continue
					}
					var data events.Exec
					if err := json.Unmarshal(r.Data, &data); err != nil {
						t.Fatal(err)
					}
					got = append(got, data.ExitCode)
				}
				if len(got) >= len(tc.want) || time.Now().After(deadline) {
					break
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("the records of commands that ended carry the exit codes %v, want %v", got, tc.want)
			}
		})
	}
}

// TestARecordOutlivesItsRequest: an operation's record is journaled when the
// request that asked for it was canceled first, as a caller that hangs up
// once it has its answer cancels it, and it keeps the actor the request
// carried.
func TestARecordOutlivesItsRequest(t *testing.T) {
	s, err := memory.Open(memory.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	h := &handler{Events: events.NewEmitter(store.EventJournal(s, store.Delivered), slog.New(slog.DiscardHandler))}
	ctx, cancel := context.WithCancel(events.WithActor(t.Context(),
		events.Actor{Subject: "alice", RequestID: "req-1"}))
	cancel()
	r := httptest.NewRequest("GET", "/v1/sandboxes/sbx_1/files?path=/workspace/a.txt", nil).WithContext(ctx)
	var obj v1.Sandbox
	obj.Status.ID = "sbx_1"
	h.emit(r, obj, events.TypeFiles, events.Files{
		Operation: events.OperationRead, Direction: events.DirectionExport,
		Paths: []string{"/workspace/a.txt"}, Bytes: 1,
	})

	got := (&recorded{fixture: &fixture{t: t}, store: s}).records("sbx_1")
	if len(got) != 1 || got[0].Type != events.TypeFiles {
		t.Fatalf("the journal holds %+v, want the one read record", got)
	}
	if got[0].Subject != "alice" || got[0].RequestID != "req-1" {
		t.Errorf("the record names subject %q and request %q, want the request's", got[0].Subject, got[0].RequestID)
	}
}

// TestAnEnvironmentsRecordOutlivesItsRequest: a key minted or revoked is
// journaled whether or not the caller waited for the answer.
func TestAnEnvironmentsRecordOutlivesItsRequest(t *testing.T) {
	s, err := memory.Open(memory.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	h := &handler{Events: events.NewEmitter(store.EventJournal(s, store.Delivered), slog.New(slog.DiscardHandler))}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r := httptest.NewRequest("POST", "/v1/environments/laptop/keys", nil).WithContext(ctx)
	h.journal(r, v1.Environment{Metadata: v1.Metadata{Name: "laptop"}}, events.TypeEnvironmentKeyed, events.Environment{JTI: "key-1"})

	got := (&recorded{fixture: &fixture{t: t}, store: s}).records("laptop")
	if len(got) != 1 || got[0].Type != events.TypeEnvironmentKeyed {
		t.Fatalf("the journal holds %+v, want the one record of the key", got)
	}
}

// TestNoContentInOperationRecords: the three canaries of design 009 reach no
// record of a whole session, whichever route carried them.
func TestNoContentInOperationRecords(t *testing.T) {
	const (
		command = "a-command-nobody-should-see"
		body    = "a-file-body-nobody-should-see"
		secret  = "sk-ant-avaluenobodyshouldsee0000"
	)
	f := setupRecorded(t)
	created := strings.Replace(createBody, `"spec":{}`,
		`"spec":{"env":{"API_TOKEN":"`+secret+`"}}`, 1)
	var obj struct {
		Status struct {
			ID string `json:"id"`
		} `json:"status"`
	}
	if err := json.Unmarshal(f.request("POST", "/v1/sandboxes?wait=1", f.alice, created, 201), &obj); err != nil {
		t.Fatalf("%v; body was %s", err, created)
	}
	base := "/v1/sandboxes/" + obj.Status.ID
	f.upload(base+"/files?dest=/workspace", f.alice, "application/x-tar", archive(t, "canary.txt", body), 204)
	f.request("POST", base+"/exec?wait=1", f.alice, `{"command":["sh","-c","printf `+command+`"]}`, 200)
	f.request("GET", base+"/files?path=/workspace/canary.txt", f.alice, "", 200)
	f.request("POST", base+"/stop", f.alice, "", 200)
	f.request("DELETE", base, f.alice, "", 202)

	records := f.records(obj.Status.ID)
	if len(records) == 0 {
		t.Fatal("the session produced no record at all")
	}
	for _, r := range records {
		encoded, err := events.Body(r)
		if err != nil {
			t.Fatal(err)
		}
		for _, canary := range []string{command, body, secret} {
			if strings.Contains(string(encoded), canary) {
				t.Errorf("%s carries a canary: %s", r.Type, encoded)
			}
		}
	}
}

// TestRecordsAreOffWithoutAnEmitter: the routes work with no journal wired,
// which is what a process with no sink and no store runs as.
func TestRecordsAreOffWithoutAnEmitter(t *testing.T) {
	f := setup(t, nil)
	var obj struct {
		Status struct {
			ID string `json:"id"`
		} `json:"status"`
	}
	if err := json.Unmarshal(f.request("POST", "/v1/sandboxes?wait=1", f.alice, createBody, 201), &obj); err != nil {
		t.Fatal(err)
	}
	f.request("POST", "/v1/sandboxes/"+obj.Status.ID+"/exec?wait=1", f.alice, `{"command":["true"]}`, 200)
}

// TestActorOfReadsTheBearerAndTheRequest: a workload token names its sandbox
// and a person names none.
func TestActorOfReadsTheBearerAndTheRequest(t *testing.T) {
	w := httptest.NewRecorder()
	w.Header().Set("X-Request-ID", "req_9")
	person := actorOf(w, auth.Caller{Subject: "alice"})
	if person.Subject != "alice" || person.Workload != "" || person.RequestID != "req_9" {
		t.Errorf("a person's actor is %+v", person)
	}
	load := actorOf(w, auth.Caller{Subject: "sandbox:sbx_a", Sub: auth.SandboxPrefix + "sbx_a", Minted: true})
	if load.Workload != "sbx_a" {
		t.Errorf("a workload's actor is %+v", load)
	}
}
