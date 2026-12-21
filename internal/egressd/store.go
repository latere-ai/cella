// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package egressd

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	pkgegress "latere.ai/x/pkg/egress"

	"latere.ai/x/cella/egress"
	v1 "latere.ai/x/cella/manifest/v1"
)

// store is what one gateway knows: the boundary of every principal the
// control plane has pushed, indexed by the credential both doors
// authenticate, together with the substitution engine's own registry, which
// holds the entries that carry a value.
//
// The two live side by side rather than in one structure because they answer
// different questions at different moments: the boundary decides whether a
// connection happens at all, before any dial, and the registry decides what
// is rewritten inside one that did.
type store struct {
	mu           sync.RWMutex
	maps         map[string]egress.Map // principal to its boundary
	byCredential map[string]string     // credential to principal
	registry     *pkgegress.Registry
	// entries is one table per entry, keyed by principal and placeholder.
	// The registry answers "what may be substituted toward this host"; these
	// answer "what may be substituted in this one place", which is what makes
	// an entry's injection placement a rule on the door this role builds the
	// request on.
	entries map[string]map[string]*pkgegress.Map
	// resolvers are the token sources of the oauth entries, kept across a
	// map at a higher version so a re-push does not throw away a token that
	// is still good.
	resolvers map[string]map[string]*resolver
	// tokenClient is what a resolver mints with: the gateway's own upstream
	// path, so the operator's authority and the dial seam reach the token
	// endpoint too.
	tokenClient *http.Client

	// report hands a use to the stream and now is the clock it is stamped
	// with. A store with no report substitutes the same and reports nothing.
	report func(egress.Use)
	now    func() time.Time
	// reportedMu guards reported, the instant each pair of a principal and
	// a secret id was last reported. It is its own lock and not mu, because
	// it is taken on the request path while a map is being applied.
	reportedMu sync.Mutex
	reported   map[string]time.Time
}

func newStore(tokenClient *http.Client) *store {
	return &store{
		maps:         map[string]egress.Map{},
		byCredential: map[string]string{},
		registry:     pkgegress.NewRegistry(),
		entries:      map[string]map[string]*pkgegress.Map{},
		resolvers:    map[string]map[string]*resolver{},
		tokenClient:  tokenClient,
		reported:     map[string]time.Time{},
	}
}

// Apply takes one map when its version is above the held one. It reports
// whether the map was applied; either way the caller acknowledges the version
// it now holds, so the control plane learns that a repeat was a repeat.
func (s *store) Apply(m egress.Map) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if held, ok := s.maps[m.Principal]; ok && held.Version >= m.Version {
		return false
	}
	s.setLocked(m)
	return true
}

// Replace is the snapshot: after it the gateway holds exactly these maps and
// no others, so a purge that arrived while the stream was down still lands. A
// table the snapshot has as well is replaced and never missing, since a
// request on an open connection can read it at any moment.
func (s *store) Replace(maps []egress.Map) {
	s.mu.Lock()
	defer s.mu.Unlock()
	held := s.maps
	s.maps = make(map[string]egress.Map, len(maps))
	s.byCredential = make(map[string]string, len(maps))
	s.entries = make(map[string]map[string]*pkgegress.Map, len(maps))
	s.resolvers = make(map[string]map[string]*resolver, len(maps))
	for _, m := range maps {
		s.setLocked(m)
	}
	for principal, m := range held {
		s.dropTablesLocked(m, s.maps[principal])
	}
	// A snapshot is a stream made whole, which after a handoff is a writer
	// that has seen none of this gateway's uses, so the next use of every
	// pair is reported at once.
	s.reportedMu.Lock()
	clear(s.reported)
	s.reportedMu.Unlock()
}

// Remove drops one principal, which is what a purge and a delete both mean.
func (s *store) Remove(principal string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if held, ok := s.maps[principal]; ok {
		delete(s.byCredential, held.Credential)
		s.dropTablesLocked(held, egress.Map{})
	}
	delete(s.maps, principal)
	delete(s.entries, principal)
	delete(s.resolvers, principal)
	s.reportedMu.Lock()
	for key := range s.reported {
		if strings.HasPrefix(key, principal+reportedSeparator) {
			delete(s.reported, key)
		}
	}
	s.reportedMu.Unlock()
}

// reportedSeparator joins a principal and a secret id into one key. Neither
// holds a NUL byte, so no two pairs share a key.
const reportedSeparator = "\x00"

// used reports that one secret's value went into a request of one sandbox, at
// most once per pair per v1.SecretLastUsedResolution: the control plane moves
// the stamp no more often than that, so a report inside the interval would
// cost a frame and change nothing. The report is queued and never waited on,
// so the request that caused it is not held by it.
func (s *store) used(principal, secretID string) {
	if s.report == nil || s.now == nil || secretID == "" {
		return
	}
	now := s.now()
	key := principal + reportedSeparator + secretID
	s.reportedMu.Lock()
	if last, seen := s.reported[key]; seen && now.Sub(last) < v1.SecretLastUsedResolution {
		s.reportedMu.Unlock()
		return
	}
	s.reported[key] = now
	s.reportedMu.Unlock()
	s.report(egress.Use{Principal: principal, Secret: secretID, At: now})
}

func (s *store) setLocked(m egress.Map) {
	held := s.maps[m.Principal]
	if held.Credential != m.Credential {
		delete(s.byCredential, held.Credential)
	}
	s.maps[m.Principal] = m
	if m.Credential != "" {
		s.byCredential[m.Credential] = m.Principal
	}
	s.setTablesLocked(held, m)
	compiled := s.substitutions(m)
	byEntry := make(map[string]*pkgegress.Map, len(compiled))
	for _, entry := range compiled {
		byEntry[string(entry.Placeholder)] = pkgegress.NewMap([]pkgegress.Entry{entry})
	}
	s.entries[m.Principal] = byEntry
	// A secret the map no longer carries takes its token source with it.
	for name := range s.resolvers[m.Principal] {
		if !slices.ContainsFunc(m.Entries, func(e egress.Entry) bool { return e.Secret == name }) {
			delete(s.resolvers[m.Principal], name)
		}
	}
}

// tableOf names the registry's table of one principal's entries for a port
// some entry of its map is scoped to. The entries that name no port have the
// table of the principal alone, which serves every port no entry names.
func tableOf(principal string, port int) string {
	return principal + tableSeparator + strconv.Itoa(port)
}

// principalOf is the principal a table belongs to.
func principalOf(table string) string {
	principal, _, _ := strings.Cut(table, tableSeparator)
	return principal
}

// tableSeparator joins a principal and a port into one name. No principal
// holds a NUL byte.
const tableSeparator = "\x00"

// tablesOf is every table one map takes in the registry. The substitution
// engine holds an entry to its hosts and knows no ports, so each port the
// map's entries name has a table of its own, which holds only the entries
// that admit it.
func tablesOf(m egress.Map) map[string]egress.Map {
	unscoped := m
	unscoped.Entries = entriesOn(m, 0)
	out := map[string]egress.Map{m.Principal: unscoped}
	for _, e := range m.Entries {
		for _, port := range e.Ports {
			scoped := m
			scoped.Entries = entriesOn(m, port)
			out[tableOf(m.Principal, port)] = scoped
		}
	}
	return out
}

// entriesOn is the map's entries that substitute toward a port. No entry
// names port 0, so those of port 0 are the ones that name none.
func entriesOn(m egress.Map, port int) []egress.Entry {
	var out []egress.Entry
	for _, e := range m.Entries {
		if entryAdmitsPort(e, port) {
			out = append(out, e)
		}
	}
	return out
}

// setTablesLocked writes one map's tables, then drops those its principal
// had for a port the map no longer names.
func (s *store) setTablesLocked(held, m egress.Map) {
	for table, scoped := range tablesOf(m) {
		s.registry.Set(table, s.substitutions(scoped))
	}
	s.dropTablesLocked(held, m)
}

// dropTablesLocked removes the tables of a held map that the one in its place
// does not have, which are all of them when there is none.
func (s *store) dropTablesLocked(held, next egress.Map) {
	kept := tablesOf(next)
	for table := range tablesOf(held) {
		if _, ok := kept[table]; !ok {
			s.registry.Delete(table)
		}
	}
}

// Principal answers which sandbox a credential belongs to. It is the whole of
// the gateway's authentication: the credential travels in the map, so nothing
// the gateway checks reaches a key set or rotates under a running process.
func (s *store) Principal(credential string) (string, bool) {
	if credential == "" {
		return "", false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	principal, ok := s.byCredential[credential]
	return principal, ok
}

// Map is one principal's boundary.
func (s *store) Map(principal string) (egress.Map, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	m, ok := s.maps[principal]
	return m, ok
}

// Versions is what the gateway holds, which its hello carries so the control
// plane sees at a glance what a reconnect changed.
func (s *store) Versions() map[string]int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]int64, len(s.maps))
	for principal, m := range s.maps {
		out[principal] = m.Version
	}
	return out
}

// HasSecretFor reports whether this principal has something to substitute
// toward this destination, which is what decides between terminating the
// connection and tunneling it untouched. The table is the one the connection
// is served from, by its name in the registry.
func (s *store) HasSecretFor(principal, host string, port int) (table string, found bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	table = tableOf(principal, port)
	m, held := s.registry.Get(table)
	if !held {
		table = principal
		m, held = s.registry.Get(table)
	}
	return table, held && m.HostHasSecret(host)
}

// Registry is the substitution engine's own store, which the gateway reads on
// a terminated connection.
func (s *store) Registry() *pkgegress.Registry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.registry
}
