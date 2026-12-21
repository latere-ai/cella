// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package egressd

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"testing"

	pkgegress "latere.ai/x/pkg/egress"

	"latere.ai/x/cella/egress"
	v1 "latere.ai/x/cella/manifest/v1"
)

// throughProxy sends one GET of https://<host>/ through the proxy door's
// CONNECT to authority with the headers given, and answers what the upstream
// saw of it.
func throughProxy(t *testing.T, h *harness, trust *x509.CertPool, authority string, headers map[string]string) seen {
	t.Helper()
	conn, err := net.Dial("tcp", h.proxy.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	connect := "CONNECT " + authority + " HTTP/1.1\r\nHost: " + authority +
		"\r\nProxy-Authorization: Basic " + basic(egress.ProxyUser, "c") + "\r\n\r\n"
	if _, err = io.WriteString(conn, connect); err != nil {
		t.Fatal(err)
	}
	answer, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = answer.Body.Close()
	if answer.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT %s answered %d", authority, answer.StatusCode)
	}
	host, _, _ := strings.Cut(authority, ":")
	secured := tls.Client(conn, &tls.Config{RootCAs: trust, ServerName: host, MinVersion: tls.VersionTLS12})
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+authority+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	if err = req.Write(secured); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(secured), req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return decodeSeen(t, string(body))
}

// TestTheProxyDoorHoldsThePortScope: of two entries on one host, the one
// scoped to a port goes only toward that port and the one that names none
// goes toward each, and a map that moves the scope moves both.
func TestTheProxyDoorHoldsThePortScope(t *testing.T) {
	upstream, trust := upstreamEcho(t)
	h := newHarness(t, hostPort(t, upstream.URL), trust)
	ca, caPEM, _, err := pkgegress.GenerateCA(CACommonName)
	if err != nil {
		t.Fatal(err)
	}
	h.gate.gateway.CA = ca
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)

	scoped, everywhere := bearerEntry(egress.MintPlaceholder(), "api.example.com"), bearerEntry(egress.MintPlaceholder(), "api.example.com")
	everywhere.Secret, everywhere.Header, everywhere.Scheme = "key", "X-Api-Key", egress.SchemeRaw
	everywhere.Ports, everywhere.Value = nil, "key-real"
	sent := map[string]string{"Authorization": "Bearer " + scoped.Placeholder, "X-Api-Key": everywhere.Placeholder}
	apply := func(version int64, entries ...egress.Entry) {
		h.store.Apply(egress.Map{
			Principal: "sandbox:sbx_a", Version: version, Credential: "c",
			Mode: v1.EgressAllowlist, Allow: []string{"api.example.com"}, Entries: entries,
		})
	}
	const value, withheld = "Bearer ghp_real", "Bearer "
	check := func(authority string, substituted bool) {
		t.Helper()
		got := throughProxy(t, h, pool, authority, sent)
		want := withheld + scoped.Placeholder
		if substituted {
			want = value
		}
		if got.Authorization != want {
			t.Errorf("toward %s the scoped entry arrived as %q, want %q", authority, got.Authorization, want)
		}
		if got.APIKey != everywhere.Value {
			t.Errorf("toward %s the entry with no port arrived as %q, want %q", authority, got.APIKey, everywhere.Value)
		}
	}

	scoped.Ports = []int{443}
	apply(1, scoped, everywhere)
	check("api.example.com:443", true)
	check("api.example.com:8443", false)
	check("api.example.com:9443", false)

	scoped.Ports = []int{8443}
	apply(2, scoped, everywhere)
	check("api.example.com:443", false)
	check("api.example.com:8443", true)
}

// TestASnapshotKeepsTheTablesItHolds: a table that both the gateway and a
// snapshot have is there at every moment of the snapshot, since a request on
// an open connection can read it at any.
func TestASnapshotKeepsTheTablesItHolds(t *testing.T) {
	entry := bearerEntry(egress.MintPlaceholder(), "api.example.com")
	entry.Ports = []int{443}
	var snapshot []egress.Map
	for i := range 50 {
		snapshot = append(snapshot, egress.Map{
			Principal: fmt.Sprintf("sandbox:sbx_%d", i), Version: 1, Credential: fmt.Sprintf("c%d", i),
			Mode: v1.EgressOpen, Entries: []egress.Entry{entry},
		})
	}
	last := tableOf(snapshot[len(snapshot)-1].Principal, 443)
	s := newStore(nil)
	s.Replace(snapshot)
	// The engine holds the registry and reads it without the store's lock.
	registry := s.Registry()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 100 {
			s.Replace(snapshot)
		}
	}()
	for {
		if table, held := registry.Get(last); !held || !table.HostHasSecret("api.example.com") {
			t.Error("a snapshot left a moment without the table")
			break
		}
		select {
		case <-done:
			return
		default:
		}
	}
	<-done
}

// TestAnOpenConnectionFollowsTheMap: a secret that is replaced or deleted
// while a sandbox keeps a connection open is not sent on it again.
func TestAnOpenConnectionFollowsTheMap(t *testing.T) {
	upstream, trust := upstreamEcho(t)
	h := newHarness(t, hostPort(t, upstream.URL), trust)
	ca, caPEM, _, err := pkgegress.GenerateCA(CACommonName)
	if err != nil {
		t.Fatal(err)
	}
	h.gate.gateway.CA = ca
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	client := proxyClient(t, h.proxy.Listener.Addr().String(), "c", pool)

	entry := bearerEntry(egress.MintPlaceholder(), "api.example.com")
	entry.Ports = []int{443}
	replaced := entry
	replaced.Value = "ghp_next"
	for i, step := range []struct {
		entries []egress.Entry
		want    string
	}{
		{[]egress.Entry{entry}, "Bearer " + entry.Value},
		{[]egress.Entry{replaced}, "Bearer ghp_next"},
		{nil, "Bearer " + entry.Placeholder},
	} {
		h.store.Apply(egress.Map{
			Principal: "sandbox:sbx_a", Version: int64(i + 1), Credential: "c",
			Mode: v1.EgressAllowlist, Allow: []string{"api.example.com"}, Entries: step.entries,
		})
		reused := false
		ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
			GotConn: func(c httptrace.GotConnInfo) { reused = c.Reused },
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.example.com/", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+entry.Placeholder)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if got := decodeSeen(t, string(body)).Authorization; got != step.want {
			t.Errorf("request %d arrived with %q, want %q", i+1, got, step.want)
		}
		if reused != (i > 0) {
			t.Fatalf("request %d reused the connection: %v", i+1, reused)
		}
	}
}

// TestAPrincipalLeavesWithEveryTable: a purge and a snapshot take each table
// a map had, a table's refusal is filed under its principal, and a map that
// no longer names a port leaves no table for it.
func TestAPrincipalLeavesWithEveryTable(t *testing.T) {
	entry := bearerEntry(egress.MintPlaceholder(), "api.example.com")
	entry.Ports = []int{443, 8443}
	m := egress.Map{Principal: "sandbox:sbx_a", Version: 1, Credential: "c", Mode: v1.EgressOpen, Entries: []egress.Entry{entry}}
	s := newStore(nil)
	s.Apply(m)
	table, held := s.HasSecretFor(m.Principal, "api.example.com", 8443)
	if !held || principalOf(table) != m.Principal {
		t.Fatalf("the table for a scoped port is %q, %v", table, held)
	}
	if _, held = s.HasSecretFor(m.Principal, "api.example.com", 9443); held {
		t.Error("a port no entry names has something to substitute")
	}
	entry.Ports = []int{443}
	m.Version, m.Entries = 2, []egress.Entry{entry}
	s.Apply(m)
	if n := s.Registry().Len(); n != 2 {
		t.Errorf("the registry holds %d tables, want the principal's and port 443's", n)
	}
	s.Remove(m.Principal)
	if n := s.Registry().Len(); n != 0 {
		t.Errorf("a purge left %d tables", n)
	}
	s.Apply(m)
	s.Replace(nil)
	if n := s.Registry().Len(); n != 0 {
		t.Errorf("a snapshot without the principal left %d tables", n)
	}
}
