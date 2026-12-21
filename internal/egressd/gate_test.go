// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package egressd

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pkgegress "latere.ai/x/pkg/egress"

	"latere.ai/x/cella/egress"
	v1 "latere.ai/x/cella/manifest/v1"
)

// harness is a gate with a store a test fills, a dialer that answers one
// address whatever was asked for, and the records the doors produced.
type harness struct {
	gate    *gate
	store   *store
	proxy   *httptest.Server
	reverse *httptest.Server
	dialed  atomic.Int64
	// upstream is where every admitted dial actually lands, so a test needs
	// no name resolution and reaches nothing but loopback.
	upstream string

	mu      sync.Mutex
	records []egress.Record
}

func (h *harness) taken() []egress.Record {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]egress.Record(nil), h.records...)
}

// newHarness builds the gate over a loopback upstream.
func newHarness(t *testing.T, upstream string, trust *x509.CertPool) *harness {
	t.Helper()
	h := &harness{store: newStore(nil), upstream: upstream}
	tlsConfig := &tls.Config{RootCAs: trust, MinVersion: tls.VersionTLS12}
	ca, _, _, err := pkgegress.GenerateCA(CACommonName)
	if err != nil {
		t.Fatal(err)
	}
	var dialer net.Dialer
	dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
		h.dialed.Add(1)
		return dialer.DialContext(ctx, network, h.upstream)
	}
	h.gate = &gate{
		store: h.store, private: []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16")}, dial: dial,
		upstream: &http.Transport{DialContext: dial, TLSClientConfig: tlsConfig},
		records: func(r egress.Record) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.records = append(h.records, r)
		},
		log:  slog.Default(),
		now:  func() time.Time { return time.Now().UTC() },
		idle: idleTimeout,
	}
	h.gate.gateway = h.gate.engine(ca, tlsConfig)
	h.proxy = httptest.NewServer(http.HandlerFunc(h.gate.ServeProxy))
	t.Cleanup(h.proxy.Close)
	h.reverse = httptest.NewServer(http.HandlerFunc(h.gate.ServeReverse))
	t.Cleanup(h.reverse.Close)
	return h
}

// TestGateMatrix is the decision table: mode against the two lists, the
// destinations no boundary admits, and a caller the gateway does not know.
// Every case is decided with no dial.
func TestGateMatrix(t *testing.T) {
	h := newHarness(t, "127.0.0.1:1", nil)
	h.store.Apply(egress.Map{Principal: "sandbox:sbx_none", Version: 1, Credential: "none", Mode: v1.EgressNone})
	h.store.Apply(egress.Map{Principal: "sandbox:sbx_allow", Version: 1, Credential: "allow", Mode: v1.EgressAllowlist, Allow: []string{"api.example.com", "*.cdn.example.com"}})
	h.store.Apply(egress.Map{Principal: "sandbox:sbx_open", Version: 1, Credential: "open", Mode: v1.EgressOpen, Deny: []string{"blocked.example.com", "*.blocked.example.net"}})
	// A credential the store knows of no map for, which is what a purge
	// racing a connection looks like.
	h.store.mu.Lock()
	h.store.byCredential["orphan"] = "sandbox:sbx_gone"
	h.store.mu.Unlock()

	for _, tc := range []struct {
		name       string
		credential string
		host       string
		verdict    string
		reason     string
	}{
		{"noCredential", "", "api.example.com", egress.DecisionDenied, reasonNoCredential},
		{"anotherSandboxsCredential", "wrong", "api.example.com", egress.DecisionDenied, reasonNoCredential},
		{"noMap", "orphan", "api.example.com", egress.DecisionUnknown, reasonNoMap},
		{"noneRefusesEveryHost", "none", "api.example.com", egress.DecisionDenied, reasonModeNone},
		{"allowlistAdmitsAListedHost", "allow", "api.example.com", egress.DecisionPassthrough, ""},
		{"allowlistAdmitsUnderAWildcard", "allow", "one.cdn.example.com", egress.DecisionPassthrough, ""},
		{"allowlistRefusesTheWildcardsApex", "allow", "cdn.example.com", egress.DecisionDenied, reasonNotAllowed},
		{"allowlistRefusesAnythingElse", "allow", "other.example.com", egress.DecisionDenied, reasonNotAllowed},
		{"openAdmits", "open", "anything.example.org", egress.DecisionPassthrough, ""},
		{"openRefusesADeniedHost", "open", "blocked.example.com", egress.DecisionDenied, reasonDenied},
		{"openRefusesUnderADeniedWildcard", "open", "one.blocked.example.net", egress.DecisionDenied, reasonDenied},
		{"loopbackByName", "open", "localhost", egress.DecisionDenied, reasonLocalTarget},
		{"loopbackByAddress", "open", "127.0.0.1", egress.DecisionDenied, reasonLocalTarget},
		{"theUnspecifiedAddress", "open", "0.0.0.0", egress.DecisionDenied, reasonLocalTarget},
		{"theSixLoopback", "open", "::1", egress.DecisionDenied, reasonLocalTarget},
		{"theLinkLocalMetadataAddress", "open", "169.254.169.254", egress.DecisionDenied, reasonLocalTarget},
		{"aNameUnderLocalhost", "open", "db.localhost", egress.DecisionDenied, reasonLocalTarget},
		{"thePrivateNetwork", "open", "10.0.0.1", egress.DecisionDenied, reasonNonPublic},
		{"theCarrierGradeNAT", "allow", "100.64.0.1", egress.DecisionDenied, reasonNonPublic},
		{"aMappedPrivateAddress", "open", "::ffff:192.168.1.1", egress.DecisionDenied, reasonNonPublic},
		{"aUniqueLocalAddress", "open", "[fd00::1]", egress.DecisionDenied, reasonNonPublic},
		{"aRangeTheOperatorNamed", "open", "10.20.1.1", egress.DecisionPassthrough, ""},
		{"thePlatformsOwnHostIsAnyHost", "open", "api.latere.ai", egress.DecisionPassthrough, ""},
		{"aPublicAddress", "open", "203.0.114.1", egress.DecisionPassthrough, ""},
		{"noDestination", "open", "", egress.DecisionDenied, reasonBadDestination},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := h.dialed.Load()
			d := h.gate.decide(tc.credential, tc.host, 443)
			if d.verdict != tc.verdict || d.reason != tc.reason {
				t.Fatalf("decide(%q, %q) = %q/%q, want %q/%q", tc.credential, tc.host, d.verdict, d.reason, tc.verdict, tc.reason)
			}
			if h.dialed.Load() != before {
				t.Fatal("the gate dialed while deciding")
			}
		})
	}
}

// TestADeniedHostBeatsASecretsScope is the rule that keeps a secret from
// buying reach its sandbox does not have. The map compiler drops the entry,
// and the gate refuses the host whether or not one survived.
func TestADeniedHostBeatsASecretsScope(t *testing.T) {
	h := newHarness(t, "127.0.0.1:1", nil)
	m := egress.Map{
		Principal: "sandbox:sbx_a", Version: 1, Credential: "c", Mode: v1.EgressOpen,
		Deny: []string{"api.example.com"},
		Entries: []egress.Entry{{
			Secret: "token", Placeholder: egress.MintPlaceholder(), Hosts: []string{"api.example.com"},
		}},
	}
	h.store.Apply(m)
	if d := h.gate.decide("c", "api.example.com", 443); d.verdict != egress.DecisionDenied || d.reason != reasonDenied {
		t.Fatalf("decide = %q/%q, want the denied host to win", d.verdict, d.reason)
	}
}

// TestProxyDoorRefusesBeforeAnyDial holds the whole point of the gate: a
// destination the boundary does not admit never reaches the network.
func TestProxyDoorRefusesBeforeAnyDial(t *testing.T) {
	h := newHarness(t, "127.0.0.1:1", nil)
	h.store.Apply(egress.Map{Principal: "sandbox:sbx_a", Version: 1, Credential: "c", Mode: v1.EgressAllowlist, Allow: []string{"api.example.com"}})
	resp := connect(t, h.proxy.Listener.Addr().String(), "other.example.com:443", "c")
	if resp != http.StatusForbidden {
		t.Fatalf("CONNECT answered %d, want %d", resp, http.StatusForbidden)
	}
	if h.dialed.Load() != 0 {
		t.Fatal("the gateway dialed a destination the boundary refused")
	}
	records := h.taken()
	if len(records) != 1 || records[0].Decision != egress.DecisionDenied || records[0].Host != "other.example.com" {
		t.Fatalf("records = %+v, want one denial naming the host", records)
	}
	if records[0].Principal != "sandbox:sbx_a" || records[0].Door != egress.DoorProxy {
		t.Fatalf("record = %+v", records[0])
	}
}

// TestANameThatResolvesInwardIsRefusedAtTheDial is the half of the rule a
// name cannot get past: the boundary admits the name, and the address it
// resolves to is not public, so neither door connects though something
// listens there, and the record says why.
func TestANameThatResolvesInwardIsRefusedAtTheDial(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	h := newHarness(t, ln.Addr().String(), nil)
	// Every name resolves to the listener on loopback, which is what a name
	// pointed at the gateway's own network looks like to the dialer.
	public := pkgegress.PublicDialer(nil)
	inward := func(ctx context.Context, network, _ string) (net.Conn, error) {
		h.dialed.Add(1)
		return public(ctx, network, h.upstream)
	}
	h.gate.dial = inward
	h.gate.upstream = &http.Transport{DialContext: inward}
	h.store.Apply(egress.Map{Principal: "sandbox:sbx_a", Version: 1, Credential: "c", Mode: v1.EgressAllowlist, Allow: []string{"inward.example.com"}})

	if got := connect(t, h.proxy.Listener.Addr().String(), "inward.example.com:443", "c"); got != http.StatusForbidden {
		t.Fatalf("CONNECT answered %d, want %d", got, http.StatusForbidden)
	}
	req, err := http.NewRequest(http.MethodGet, h.reverse.URL+"/inward.example.com/v1/x", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(egress.CredentialHeader, "c")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("the reverse door answered %d, want %d", resp.StatusCode, http.StatusForbidden)
	}
	if h.dialed.Load() == 0 {
		t.Fatal("neither door dialed, so the refusal came from somewhere else")
	}
	records := h.taken()
	if len(records) != 2 {
		t.Fatalf("records = %+v, want one per door", records)
	}
	for _, r := range records {
		if r.Decision != egress.DecisionDenied || r.Reason != reasonNonPublic || r.Host != "inward.example.com" {
			t.Fatalf("record = %+v, want a denial for %s", r, reasonNonPublic)
		}
	}
}

// TestATerminatedRequestThatResolvesInwardIsRefused is the same rule for a
// destination with a credential bound to it: the engine terminates the
// tunnel, the dialer refuses the address, the workload reads 403, and each
// refused request is filed as a denial beside the tunnel's own record.
func TestATerminatedRequestThatResolvesInwardIsRefused(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	h := newHarness(t, ln.Addr().String(), nil)
	public := pkgegress.PublicDialer(nil)
	h.gate.gateway.Dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
		h.dialed.Add(1)
		return public(ctx, network, h.upstream)
	}
	ca, caPEM, _, err := pkgegress.GenerateCA(CACommonName)
	if err != nil {
		t.Fatal(err)
	}
	h.gate.gateway.CA = ca
	trust := x509.NewCertPool()
	trust.AppendCertsFromPEM(caPEM)
	m := egress.Map{Principal: "sandbox:sbx_a", Version: 1, Credential: "c", Mode: v1.EgressAllowlist, Allow: []string{"inward.example.com"}}
	h.store.Apply(m)
	h.store.registry.Set(m.Principal, []pkgegress.Entry{{
		Placeholder: []byte(egress.MintPlaceholder()), Secret: []byte("a value"), AllowedHosts: []string{"inward.example.com"},
	}})

	resp, err := proxyClient(t, h.proxy.Listener.Addr().String(), "c", trust).Get("https://inward.example.com/v1/x")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("the terminated request answered %d, want %d", resp.StatusCode, http.StatusForbidden)
	}
	if h.dialed.Load() == 0 {
		t.Fatal("the engine never dialed, so the refusal came from somewhere else")
	}
	records := waitForRecords(t, h, 2)
	denied := slices.IndexFunc(records, func(r egress.Record) bool {
		return r.Decision == egress.DecisionDenied && r.Reason == reasonNonPublic &&
			r.Host == "inward.example.com" && r.Port == 443 && r.Method == http.MethodGet && r.Path == "/v1/x"
	})
	if denied < 0 {
		t.Fatalf("records = %+v, want the refused request filed as %s", records, reasonNonPublic)
	}
}

// TestATerminatedRequestReadsTheProtocolItSpoke: an HTTP/1.1 workload whose
// request the gateway terminates reads an HTTP/1.1 status line, though the
// gateway reached the upstream over HTTP/2. A strict client, as Bun's is,
// refuses a status line that names HTTP/2.0 on an HTTP/1.1 connection.
func TestATerminatedRequestReadsTheProtocolItSpoke(t *testing.T) {
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "proto="+strconv.Itoa(r.ProtoMajor))
	}))
	up.EnableHTTP2 = true
	up.StartTLS()
	t.Cleanup(up.Close)
	upstreamTrust := x509.NewCertPool()
	upstreamTrust.AddCert(up.Certificate())
	h := newHarness(t, up.Listener.Addr().String(), upstreamTrust)
	var dialer net.Dialer
	h.gate.gateway.Dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, h.upstream)
	}
	ca, caPEM, _, err := pkgegress.GenerateCA(CACommonName)
	if err != nil {
		t.Fatal(err)
	}
	h.gate.gateway.CA = ca
	trust := x509.NewCertPool()
	trust.AppendCertsFromPEM(caPEM)
	// example.com is a name the test server's certificate holds.
	m := egress.Map{Principal: "sandbox:sbx_a", Version: 1, Credential: "c", Mode: v1.EgressAllowlist, Allow: []string{"example.com"}}
	h.store.Apply(m)
	h.store.registry.Set(m.Principal, []pkgegress.Entry{{
		Placeholder: []byte(egress.MintPlaceholder()), Secret: []byte("a value"), AllowedHosts: []string{"example.com"},
	}})

	resp, err := proxyClient(t, h.proxy.Listener.Addr().String(), "c", trust).Get("https://example.com/")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.Proto != "HTTP/1.1" || string(body) != "proto=2" {
		t.Fatalf("the workload read %s with %q, want HTTP/1.1 over an upstream that spoke h2", resp.Proto, body)
	}
}

// TestATerminatedStreamEndsWhereTheUpstreamEnded: an event stream an HTTP/2
// upstream sends, with no length, reaches an HTTP/1.1 workload with its end
// marked, so the workload reads it to the end and sends its next request on
// the same connection. A model's streamed answer is such a stream.
func TestATerminatedStreamEndsWhereTheUpstreamEnded(t *testing.T) {
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, part := range []string{"data: a\n\n", "data: b\n\n"} {
			_, _ = io.WriteString(w, part)
			w.(http.Flusher).Flush()
		}
	}))
	up.EnableHTTP2 = true
	up.StartTLS()
	t.Cleanup(up.Close)
	upstreamTrust := x509.NewCertPool()
	upstreamTrust.AddCert(up.Certificate())
	h := newHarness(t, up.Listener.Addr().String(), upstreamTrust)
	var dialer net.Dialer
	h.gate.gateway.Dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, h.upstream)
	}
	ca, caPEM, _, err := pkgegress.GenerateCA(CACommonName)
	if err != nil {
		t.Fatal(err)
	}
	h.gate.gateway.CA = ca
	trust := x509.NewCertPool()
	trust.AppendCertsFromPEM(caPEM)
	m := egress.Map{Principal: "sandbox:sbx_a", Version: 1, Credential: "c", Mode: v1.EgressAllowlist, Allow: []string{"example.com"}}
	h.store.Apply(m)
	h.store.registry.Set(m.Principal, []pkgegress.Entry{{
		Placeholder: []byte(egress.MintPlaceholder()), Secret: []byte("a value"), AllowedHosts: []string{"example.com"},
	}})

	client := proxyClient(t, h.proxy.Listener.Addr().String(), "c", trust)
	client.Timeout = 5 * time.Second
	for i := range 2 {
		resp, err := client.Get("https://example.com/")
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatalf("request %d: the stream did not end: %v", i, err)
		}
		if string(body) != "data: a\n\ndata: b\n\n" {
			t.Fatalf("request %d: read %q", i, body)
		}
	}
}

// TestTheReverseDoorTakesANameInASCII: the reverse door reads the destination
// in the form the boundary is written in, and refuses any other before a
// dial.
func TestTheReverseDoorTakesANameInASCII(t *testing.T) {
	upstream, trust := upstreamEcho(t)
	h := newHarness(t, hostPort(t, upstream.URL), trust)
	h.store.Apply(egress.Map{Principal: "sandbox:sbx_a", Version: 1, Credential: "c", Mode: v1.EgressOpen, Deny: []string{"xn--mnchen-3ya.example.com"}})
	for path, want := range map[string]int{
		"/xn--mnchen-3ya.example.com/x":                         http.StatusForbidden,
		"/" + url.PathEscape("m\u00fcnchen.example.com") + "/x": http.StatusBadRequest,
	} {
		if resp, body := reverse(t, h.reverse.URL+path, "c", nil); resp.StatusCode != want {
			t.Errorf("%s answered %d %q, want %d", path, resp.StatusCode, body, want)
		}
	}
	if n := h.dialed.Load(); n != 0 {
		t.Errorf("the gateway dialed %d times for a destination the boundary denies", n)
	}
	if resp, _ := reverse(t, h.reverse.URL+"/xn--bcher-kva.example.com/x", "c", nil); resp.StatusCode != http.StatusOK {
		t.Errorf("an admitted name in its ASCII form answered %d", resp.StatusCode)
	}
}

// TestTheReverseDoorStreams: what the upstream has sent reaches the client
// behind the reverse door while the answer is still open.
func TestTheReverseDoorStreams(t *testing.T) {
	next := make(chan struct{})
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []string{"", "data: one\n\n", "data: two\n\n"} {
			_, _ = io.WriteString(w, event)
			_ = http.NewResponseController(w).Flush()
			select {
			case <-next:
			case <-r.Context().Done():
				return
			}
		}
	}))
	defer upstream.Close()
	trust := x509.NewCertPool()
	trust.AddCert(upstream.Certificate())
	h := newHarness(t, hostPort(t, upstream.URL), trust)
	h.store.Apply(egress.Map{Principal: "sandbox:sbx_a", Version: 1, Credential: "c", Mode: v1.EgressAllowlist, Allow: []string{"api.example.com"}})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.reverse.URL+"/api.example.com/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(egress.CredentialHeader, "c")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("the head of an open answer did not arrive: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	next <- struct{}{}
	for _, want := range []string{"data: one\n\n", "data: two\n\n"} {
		got := make([]byte, len(want))
		if _, err = io.ReadFull(resp.Body, got); err != nil || string(got) != want {
			t.Fatalf("the open answer read %q, %v, want %q", got, err, want)
		}
		next <- struct{}{}
	}
	if rest, err := io.ReadAll(resp.Body); err != nil || len(rest) != 0 {
		t.Errorf("the answer ended with %q, %v", rest, err)
	}
	if r := waitForRecords(t, h, 1)[0]; r.BytesIn != 22 {
		t.Errorf("the record counts %d bytes, want 22", r.BytesIn)
	}
}

// TestTheReverseDoorKeepsThePathAsWritten: the upstream reads the path and
// the query in the escapes the client wrote.
func TestTheReverseDoorKeepsThePathAsWritten(t *testing.T) {
	var asked atomic.Value
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { asked.Store(r.RequestURI) }))
	defer upstream.Close()
	trust := x509.NewCertPool()
	trust.AddCert(upstream.Certificate())
	h := newHarness(t, hostPort(t, upstream.URL), trust)
	h.store.Apply(egress.Map{Principal: "sandbox:sbx_a", Version: 1, Credential: "c", Mode: v1.EgressAllowlist, Allow: []string{"api.example.com"}})
	for _, want := range []string{
		"/projects/group%2Fproject/issues",
		"/a%20b/c%3Fd?q=%2F&r=a+b",
		"//double//slash/",
		"/",
	} {
		if resp, body := reverse(t, h.reverse.URL+"/api.example.com"+want, "c", nil); resp.StatusCode != http.StatusOK {
			t.Errorf("%s answered %d %q", want, resp.StatusCode, body)
		} else if asked.Load() != want {
			t.Errorf("the upstream was asked for %q, want %q", asked.Load(), want)
		}
	}
}

// TestTheReverseDoorReadsAPort: a destination written with a port on the
// reverse door is decided by its host, refused before any dial where that
// host is an address no boundary admits, and dialed and filed at the port
// it named.
func TestTheReverseDoorReadsAPort(t *testing.T) {
	h := newHarness(t, "127.0.0.1:1", nil)
	h.store.Apply(egress.Map{Principal: "sandbox:sbx_a", Version: 1, Credential: "c", Mode: v1.EgressOpen})
	for _, target := range []string{"127.0.0.1:8443", "169.254.169.254:80", "[::1]:8443", "10.1.2.3:8443"} {
		resp, _ := reverse(t, h.reverse.URL+"/"+target+"/v1/x", "c", nil)
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("the reverse door answered %d for %s, want %d", resp.StatusCode, target, http.StatusForbidden)
		}
	}
	if h.dialed.Load() != 0 {
		t.Fatal("the reverse door dialed an address no boundary admits")
	}
	for _, r := range h.taken() {
		if r.Decision != egress.DecisionDenied || r.Port == 443 {
			t.Fatalf("record = %+v, want a denial at the port named", r)
		}
	}

	var asked atomic.Value
	h.gate.upstream = &http.Transport{DialContext: func(_ context.Context, _, address string) (net.Conn, error) {
		asked.Store(address)
		return nil, errors.New("no upstream in this test")
	}}
	if resp, _ := reverse(t, h.reverse.URL+"/api.example.com:8443/v1/x", "c", nil); resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("the reverse door answered %d for a host with a port, want the dial it made to fail", resp.StatusCode)
	}
	if got, _ := asked.Load().(string); got != "api.example.com:8443" {
		t.Fatalf("the request was dialed to %q, want api.example.com:8443", got)
	}
	last := h.taken()[len(h.taken())-1]
	if last.Host != "api.example.com" || last.Port != 8443 {
		t.Fatalf("record = %+v, want api.example.com at 8443", last)
	}
}

// TestProxyDoorNeedsTheSandboxsOwnCredential answers a caller the gateway
// cannot place with the challenge, and files no record: there is no
// principal to file one under.
func TestProxyDoorNeedsTheSandboxsOwnCredential(t *testing.T) {
	h := newHarness(t, "127.0.0.1:1", nil)
	h.store.Apply(egress.Map{Principal: "sandbox:sbx_a", Version: 1, Credential: "c", Mode: v1.EgressOpen})
	for _, credential := range []string{"", "wrong"} {
		if got := connect(t, h.proxy.Listener.Addr().String(), "api.example.com:443", credential); got != http.StatusProxyAuthRequired {
			t.Fatalf("CONNECT with %q answered %d, want %d", credential, got, http.StatusProxyAuthRequired)
		}
	}
	if len(h.taken()) != 0 {
		t.Fatalf("records = %+v, want none for a caller with no principal", h.taken())
	}
	if h.dialed.Load() != 0 {
		t.Fatal("the gateway dialed for a caller it could not place")
	}
}

// TestProxyDoorTunnelsAnAdmittedHost is the other half: a destination the
// boundary admits is reached, untouched, and the connection is recorded with
// what moved.
func TestProxyDoorTunnelsAnAdmittedHost(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "hello from "+r.Host)
	}))
	defer upstream.Close()
	trust := x509.NewCertPool()
	trust.AddCert(upstream.Certificate())

	h := newHarness(t, hostPort(t, upstream.URL), trust)
	h.store.Apply(egress.Map{Principal: "sandbox:sbx_a", Version: 1, Credential: "c", Mode: v1.EgressAllowlist, Allow: []string{"api.example.com"}})

	client := proxyClient(t, h.proxy.Listener.Addr().String(), "c", trust)
	resp, err := client.Get("https://api.example.com/hello")
	if err != nil {
		t.Fatalf("the admitted host was not reachable: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "hello from api.example.com") {
		t.Fatalf("the upstream answered %q", body)
	}
	if h.dialed.Load() != 1 {
		t.Fatalf("the gateway dialed %d times, want once", h.dialed.Load())
	}
	client.CloseIdleConnections()
	records := waitForRecords(t, h, 1)
	r := records[0]
	if r.Decision != egress.DecisionPassthrough || r.Host != "api.example.com" || r.Port != 443 {
		t.Fatalf("record = %+v, want a passthrough to the admitted host", r)
	}
	if r.BytesIn == 0 || r.BytesOut == 0 {
		t.Fatalf("record = %+v, want the bytes that moved", r)
	}
	// A tunnel is never read, so the record says nothing about the request.
	if r.Method != "" || r.Path != "" || r.Status != 0 {
		t.Fatalf("record = %+v, want nothing of a connection the gateway did not read", r)
	}
}

// TestATunnelEndsOneSideAtATime: a client that has sent all it has still
// reads the answer, one that keeps coming past the idle limit included, and a
// tunnel whose other side then says nothing ends at that limit.
func TestATunnelEndsOneSideAtATime(t *testing.T) {
	const idle = 200 * time.Millisecond
	for _, tc := range []struct {
		name   string
		answer func(io.Writer)
		want   string
	}{
		{"an answer after the question ended", func(w io.Writer) { _, _ = io.WriteString(w, "answer") }, "answer"},
		{"an answer slower than the limit in all", func(w io.Writer) {
			for range 6 {
				time.Sleep(idle / 2)
				_, _ = io.WriteString(w, ".")
			}
		}, "......"},
		{"no answer and no end", func(io.Writer) { time.Sleep(20 * idle) }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = ln.Close() }()
			asked := make(chan string, 1)
			go func() {
				conn, err := ln.Accept()
				if err != nil {
					asked <- err.Error()
					return
				}
				defer func() { _ = conn.Close() }()
				question, _ := io.ReadAll(conn)
				asked <- string(question)
				tc.answer(conn)
			}()
			h := newHarness(t, ln.Addr().String(), nil)
			h.gate.idle = idle
			h.store.Apply(egress.Map{Principal: "sandbox:sbx_a", Version: 1, Credential: "c", Mode: v1.EgressAllowlist, Allow: []string{"api.example.com"}})
			conn, err := net.Dial("tcp", h.proxy.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			if err = conn.SetDeadline(time.Now().Add(10 * idle)); err != nil {
				t.Fatal(err)
			}
			if _, err = io.WriteString(conn, "CONNECT api.example.com:443 HTTP/1.1\r\nHost: api.example.com:443\r\nProxy-Authorization: Basic "+
				basic(egress.ProxyUser, "c")+"\r\n\r\n"); err != nil {
				t.Fatal(err)
			}
			head := make([]byte, len("HTTP/1.1 200 Connection Established\r\n\r\n"))
			if _, err = io.ReadFull(conn, head); err != nil {
				t.Fatalf("the tunnel answered %q, %v", head, err)
			}
			if _, err = io.WriteString(conn, "question"); err != nil {
				t.Fatal(err)
			}
			if err = conn.(*net.TCPConn).CloseWrite(); err != nil {
				t.Fatal(err)
			}
			if got, err := io.ReadAll(conn); err != nil || string(got) != tc.want {
				t.Errorf("the client read %q, %v, want %q", got, err, tc.want)
			}
			if got := <-asked; got != "question" {
				t.Errorf("the upstream read %q", got)
			}
			if r := waitForRecords(t, h, 1)[0]; r.BytesOut != 8 || r.BytesIn != int64(len(tc.want)) {
				t.Errorf("the record counts %d bytes out and %d in, want 8 and %d", r.BytesOut, r.BytesIn, len(tc.want))
			}
		})
	}
}

// TestReverseDoor is the door for a runtime that ignores proxy variables: the
// destination in the first path segment, the credential in its own header.
func TestReverseDoor(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
		_, _ = io.WriteString(w, "the upstream saw "+r.URL.Path+" with "+r.Header.Get("X-Carried"))
	}))
	defer upstream.Close()
	trust := x509.NewCertPool()
	trust.AddCert(upstream.Certificate())
	h := newHarness(t, hostPort(t, upstream.URL), trust)
	h.store.Apply(egress.Map{Principal: "sandbox:sbx_a", Version: 1, Credential: "c", Mode: v1.EgressAllowlist, Allow: []string{"api.example.com"}})

	t.Run("anAdmittedHost", func(t *testing.T) {
		resp, body := reverse(t, h.reverse.URL+"/api.example.com/v1/things?page=2", "c", map[string]string{"X-Carried": "a header"})
		if resp.StatusCode != http.StatusTeapot {
			t.Fatalf("status = %d, want the upstream's", resp.StatusCode)
		}
		if !strings.Contains(body, "/v1/things") || !strings.Contains(body, "a header") {
			t.Fatalf("the upstream saw %q", body)
		}
	})
	t.Run("aRefusedHost", func(t *testing.T) {
		resp, _ := reverse(t, h.reverse.URL+"/other.example.com/v1/things", "c", nil)
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusForbidden)
		}
	})
	t.Run("noCredential", func(t *testing.T) {
		resp, _ := reverse(t, h.reverse.URL+"/api.example.com/v1/things", "", nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusUnauthorized)
		}
	})
	t.Run("noDestination", func(t *testing.T) {
		resp, _ := reverse(t, h.reverse.URL+"/", "c", nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusBadRequest)
		}
	})

	// Two records: the connection that was admitted and the one that was
	// refused. A request with no credential has no principal to file one
	// under, and one that names no destination is a client error rather
	// than a decision about a boundary.
	records := waitForRecords(t, h, 2)
	if records[0].Decision != egress.DecisionAllowed || records[0].Status != http.StatusTeapot {
		t.Fatalf("the admitted record = %+v", records[0])
	}
	if records[0].Method != http.MethodGet || records[0].Path != "/v1/things" {
		t.Fatalf("the admitted record = %+v, want the method and the path without the query", records[0])
	}
	if records[1].Decision != egress.DecisionDenied || records[1].Host != "other.example.com" {
		t.Fatalf("the refused record = %+v", records[1])
	}
	// No record carries the credential, a header, a body, or a query
	// string, whatever the door saw of the request.
	for _, r := range records {
		if strings.Contains(r.Path, "?") || strings.Contains(r.Path, "page=2") || strings.Contains(r.Path, "c") && r.Path == "c" {
			t.Fatalf("record = %+v", r)
		}
	}
}

// TestTheProxyDoorAnswersOnlyConnect keeps the door from being read as an
// ordinary proxy, which would leak a plaintext request to a destination the
// gate has not decided on.
func TestTheProxyDoorAnswersOnlyConnect(t *testing.T) {
	h := newHarness(t, "127.0.0.1:1", nil)
	resp, err := http.Get(h.proxy.URL + "/anything")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusMethodNotAllowed)
	}
}

// TestTheGatewayAnswersAnUnreachableDestination keeps a destination that the
// boundary admits but the network does not from looking like a refusal.
func TestTheGatewayAnswersAnUnreachableDestination(t *testing.T) {
	h := newHarness(t, "127.0.0.1:1", nil)
	h.store.Apply(egress.Map{Principal: "sandbox:sbx_a", Version: 1, Credential: "c", Mode: v1.EgressOpen})
	if got := connect(t, h.proxy.Listener.Addr().String(), "api.example.com:443", "c"); got != http.StatusBadGateway {
		t.Fatalf("CONNECT answered %d, want %d", got, http.StatusBadGateway)
	}
	records := waitForRecords(t, h, 1)
	if records[0].Reason != "Unreachable" {
		t.Fatalf("record = %+v, want the destination named unreachable", records[0])
	}
}

func TestProxyCredential(t *testing.T) {
	for _, tc := range []struct{ header, want string }{
		{"Basic " + basic("sandbox", "secret"), "secret"},
		{"basic " + basic("sandbox", "secret"), "secret"}, // the scheme is case insensitive
		{"Bearer token", ""},
		{"Basic !!!not base64", ""},
		{"Basic " + basic("", "secret"), "secret"},
		{"", ""},
	} {
		if got := proxyCredential(tc.header); got != tc.want {
			t.Errorf("proxyCredential(%q) = %q, want %q", tc.header, got, tc.want)
		}
	}
	// A userinfo with no colon carries no credential.
	if got := proxyCredential("Basic " + base64Of("sandbox")); got != "" {
		t.Errorf("proxyCredential of a userinfo with no colon = %q", got)
	}
}

func TestSplitReversePath(t *testing.T) {
	for _, tc := range []struct {
		path, host, rest string
		ok               bool
	}{
		{"/api.example.com/projects/group%2Fproject?a=%2F&b=%26", "api.example.com", "/projects/group%2Fproject?a=%2F&b=%26", true},
		{"/api.example.com//v1//a%20b", "api.example.com", "//v1//a%20b", true},
		{"/api%2Eexample.com/v1", "api.example.com", "/v1", true},
		{"/api.example.com%2Fv1/things", "", "", false},
		{"/api.example.com/v1/things", "api.example.com", "/v1/things", true},
		{"/api.example.com", "api.example.com", "/", true},
		{"/api.example.com/", "api.example.com", "/", true},
		{"/", "", "", false},
		{"/xn--mnchen-3ya.example.com/v1", "xn--mnchen-3ya.example.com", "/v1", true},
		{"/m\u00fcnchen.example.com/v1", "", "", false},
	} {
		u, err := url.Parse("http://gateway" + tc.path)
		if err != nil {
			t.Fatal(err)
		}
		host, rest, ok := splitReversePath(u)
		if host != tc.host || rest.String() != tc.rest || ok != tc.ok {
			t.Errorf("splitReversePath(%q) = %q, %q, %v, want %q, %q, %v", tc.path, host, rest.String(), ok, tc.host, tc.rest, tc.ok)
		}
	}
}

func TestSplitHostPort(t *testing.T) {
	if host, port := splitHostPort("api.example.com:8443", 443); host != "api.example.com" || port != 8443 {
		t.Errorf("splitHostPort = %q, %d", host, port)
	}
	if host, port := splitHostPort("api.example.com", 443); host != "api.example.com" || port != 443 {
		t.Errorf("splitHostPort = %q, %d", host, port)
	}
}

func TestUpstreamTrust(t *testing.T) {
	if config, err := upstreamTLS(""); config != nil || err != nil {
		t.Fatalf("an empty bundle = %v, %v, want the system roots", config, err)
	}
	if _, err := upstreamTLS("not a certificate"); err == nil {
		t.Fatal("a bundle with no certificate was accepted")
	}
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer upstream.Close()
	pem := certPEM(t, upstream)
	config, err := upstreamTLS(pem)
	if err != nil || config == nil || config.RootCAs == nil {
		t.Fatalf("upstreamTLS = %v, %v", config, err)
	}
}

// ---- helpers ----

// connect opens one CONNECT and answers the status the gateway replied with.
func connect(t *testing.T, proxyAddr, target, credential string) int {
	t.Helper()
	conn, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	req := "CONNECT " + target + " HTTP/1.1\r\nHost: " + target + "\r\n"
	if credential != "" {
		req += "Proxy-Authorization: Basic " + basic("sandbox", credential) + "\r\n"
	}
	req += "\r\n"
	if _, err = io.WriteString(conn, req); err != nil {
		t.Fatal(err)
	}
	if err = conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(newReader(conn), &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode
}

// proxyClient is a workload's own client, configured the way the projected
// environment configures one.
func proxyClient(t *testing.T, proxyAddr, credential string, trust *x509.CertPool) *http.Client {
	t.Helper()
	proxyURL, err := url.Parse("http://" + url.UserPassword(egress.ProxyUser, credential).String() + "@" + proxyAddr)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{
		Timeout: 20 * time.Second,
		Transport: &http.Transport{
			Proxy:           http.ProxyURL(proxyURL),
			TLSClientConfig: &tls.Config{RootCAs: trust, MinVersion: tls.VersionTLS12},
		},
	}
}

func reverse(t *testing.T, target, credential string, headers map[string]string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	if credential != "" {
		req.Header.Set(egress.CredentialHeader, credential)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(body)
}

// waitForRecords waits for the doors to have filed n records. A tunnel files
// its record when both halves have finished, which is after the client saw
// the answer.
func waitForRecords(t *testing.T, h *harness, n int) []egress.Record {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		records := h.taken()
		if len(records) >= n {
			return records
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d records after the deadline, want %d: %+v", len(records), n, records)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func hostPort(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u.Host
}

func basic(user, password string) string { return base64Of(user + ":" + password) }

func base64Of(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func newReader(r io.Reader) *bufio.Reader { return bufio.NewReader(r) }

func certPEM(t *testing.T, server *httptest.Server) string {
	t.Helper()
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))
}

// TestAHostWithACredentialIsTerminated is the routing decision the Secret
// kind rests on: a destination the substitution engine holds an entry for is
// handed to the engine's own proxy, which terminates it, and every other
// destination is tunneled by the gate. The entry is put in the engine
// directly here, because the compiler carries no value yet.
func TestAHostWithACredentialIsTerminated(t *testing.T) {
	h := newHarness(t, "127.0.0.1:1", nil)
	m := egress.Map{Principal: "sandbox:sbx_a", Version: 1, Credential: "c", Mode: v1.EgressAllowlist, Allow: []string{"api.example.com", "plain.example.com"}}
	h.store.Apply(m)
	h.store.registry.Set(m.Principal, []pkgegress.Entry{{
		Placeholder:  []byte(egress.MintPlaceholder()),
		Secret:       []byte("a value"),
		AllowedHosts: []string{"api.example.com"},
	}})
	if d := h.gate.decide("c", "api.example.com", 443); !d.terminate || d.verdict != egress.DecisionAllowed {
		t.Fatalf("decide = %+v, want the host with a credential terminated", d)
	}
	if d := h.gate.decide("c", "plain.example.com", 443); d.terminate || d.verdict != egress.DecisionPassthrough {
		t.Fatalf("decide = %+v, want the host without one tunneled", d)
	}
	// The terminated connection goes to the engine's own proxy, which needs
	// the connection itself; a writer that cannot be hijacked is refused
	// there and never dialed here.
	recorder := httptest.NewRecorder()
	h.gate.ServeProxy(recorder, connectRequest(t, "api.example.com:443", "c"))
	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("the terminated connection answered %d, want the engine's own refusal", recorder.Code)
	}
	if h.dialed.Load() != 0 {
		t.Fatal("the gate dialed a connection it handed to the engine")
	}
	if records := h.taken(); len(records) != 1 || records[0].Decision != egress.DecisionAllowed {
		t.Fatalf("records = %+v, want the terminated connection filed as allowed", records)
	}
}

// TestATunnelNeedsTheConnectionItself keeps the door from answering a
// connection it cannot serve: the dial succeeded, so the upstream is closed
// rather than left open behind a refusal.
func TestATunnelNeedsTheConnectionItself(t *testing.T) {
	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = upstream.Close() }()
	go func() {
		for {
			conn, err := upstream.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	h := newHarness(t, upstream.Addr().String(), nil)
	h.store.Apply(egress.Map{Principal: "sandbox:sbx_a", Version: 1, Credential: "c", Mode: v1.EgressOpen})
	recorder := httptest.NewRecorder()
	h.gate.ServeProxy(recorder, connectRequest(t, "api.example.com:443", "c"))
	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("the tunnel answered %d, want a refusal a caller can read", recorder.Code)
	}
}

// TestARecordWithNoSinkIsDropped keeps a gate that reports to nothing from
// failing the connection it was deciding.
func TestARecordWithNoSinkIsDropped(t *testing.T) {
	(&gate{now: time.Now}).record(egress.Record{Principal: "sandbox:sbx_a"})
}

// connectRequest is one CONNECT as the proxy door receives it.
func connectRequest(t *testing.T, target, credential string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodConnect, "http://"+target, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = target
	if credential != "" {
		req.Header.Set("Proxy-Authorization", "Basic "+basic(egress.ProxyUser, credential))
	}
	return req
}
