// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

// Package local is the driver of the process isolation class (spec 081): each
// sandbox's commands run on the machine the driver runs on, confined by the
// operating system's own sandbox through latere.ai/x/pkg/hostsandbox, which is
// Seatbelt on macOS and bubblewrap with seccomp on Linux.
//
// It is built for a person's own computer. The person grants folders, and a
// sandbox may work in one of them in place: the folder is bound as it is,
// never copied, and never deleted with the sandbox. Everything else a sandbox
// holds is a scratch directory under the driver's data directory, which is
// all a delete removes. The home directory is denied to every command but for
// what is granted, the always-deny table of credential paths holds even inside
// a grant, and the network is the host's own: an allow list, none, or any
// public host but those it blocks, which macOS's own sandbox alone enforces.
//
// A command with no stdin runs as a detached stage, so it survives a crash of
// the process that started it, and one with stdin as an attached stage whose
// pipes this driver holds. The file operations run in this process, outside
// the operating system's sandbox, so they enforce the same grants and the
// same deny table themselves.
package local

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"syscall"

	"latere.ai/x/pkg/hostsandbox"

	v1 "latere.ai/x/cella/manifest/v1"
	driver "latere.ai/x/cella/runtime"
)

// Name is this driver's name.
const Name = "local"

// The network modes a host allows. NetworkAny admits any public host but
// those Network.Blocked names; it is enforced only under Seatbelt, in a
// program whose main calls hostsandbox.Main, and New refuses it elsewhere
// with ErrNetworkUnenforceable.
const (
	NetworkNone      = "none"
	NetworkAllowlist = "allowlist"
	NetworkAny       = "any"
)

// ErrRunsAsRoot is a driver started as root. It confines a person's own
// account, and as root every grant would mean nothing. Its code is
// local_runs_as_root: a worker stops on it before it registers, so no
// response carries it, and a program running the worker tests for it with
// errors.Is.
var ErrRunsAsRoot = errors.New("local_runs_as_root: the local driver refuses to run as root; run it as the person whose folders it grants")

// ErrNetworkUnenforceable is NetworkAny where the operating system's sandbox
// cannot enforce it: under srt, the sandbox runtime on Linux and in a program
// that does not call hostsandbox.Main, which admits only the hosts it is
// given. It wraps hostsandbox.ErrUnenforceableNetwork.
var ErrNetworkUnenforceable = fmt.Errorf("%w: a network of any host is enforced only by macOS's own sandbox, in a program whose main calls hostsandbox.Main; srt admits only the hosts it is given",
	hostsandbox.ErrUnenforceableNetwork)

// ErrLost is an attached command that ended with the process that held its
// pipes, which reports exit code -1.
var ErrLost = fmt.Errorf("%w: the command was lost with the process that held it", driver.ErrNotRunning)

// Options configures the driver. Grants, ReadPaths, Deny and Network are the
// host's policy, which no caller widens.
type Options struct {
	// DataDir holds every sandbox's scratch directory, sandboxes/<id> below
	// it.
	DataDir string
	// Grants are the host folders a sandbox may use as its workspace.
	Grants []Grant
	// ReadPaths are files or folders a command may read where they are, such
	// as a toolchain outside every PATH directory. None may be on the deny
	// table.
	ReadPaths []string
	// Deny are paths an embedder denies on top of the always-deny table,
	// such as its own configuration. A leading ~ is the home directory.
	Deny []string
	// Network is what the host allows a sandbox to reach.
	Network Network
	// Home is the person's home directory, denied to every command but for
	// what is granted. Empty reads it from the operating system.
	Home string
	// Lookup reads one variable of the process environment, which a command
	// inherits its allowlisted variables from, PATH among them. Nil is
	// os.LookupEnv.
	Lookup func(string) (string, bool)
	// Isolation is the operating system's sandbox each command runs under.
	// The zero value picks Seatbelt on macOS in a program whose main calls
	// hostsandbox.Main, and srt otherwise.
	Isolation hostsandbox.Isolation
	// OnRefused, when set, hears of each connection a command's network
	// refused by its host or its port, under Seatbelt: the host and port it
	// asked for and the sandbox it ran in, never the request. A command
	// with no network reports nothing. It is called from the driver's own
	// goroutines, concurrently for commands that run at once, and a
	// detached command reports for as long as this process runs.
	OnRefused func(Refusal)
	// Allowed, when set, names what a sandbox's next command may reach
	// beyond the host's network, read as each command starts: entries as
	// Network.Hosts names them, a host or host:port (HostEntry builds one).
	// Under an allow list each joins it. Under NetworkAny each lifts the
	// host's own block of that host by name, an entry naming it alone or
	// with that port, and one with a port beyond 443 and 80 admits that
	// port; a host a wildcard entry blocks stays refused. A sandbox with no
	// network is not widened, and a command that runs keeps the network it
	// started with. It is called under the driver's lock, so it calls no
	// method of the driver.
	Allowed func(sandbox string, labels map[string]string) []string
}

// Refusal is one connection a command was refused: the host it asked for,
// as hostsandbox reports it, the port, and the sandbox it ran in with its
// labels. It carries nothing of the request itself.
type Refusal struct {
	Sandbox string
	Labels  map[string]string
	Host    string
	Port    int
}

// Grant is one host folder a sandbox may use: an absolute, clean path to an
// existing directory the process's user owns, writable or read-only.
type Grant struct {
	Path  string
	Write bool
}

// Network is what the host allows: none, an allow list of Hosts, or any
// public host but those Blocked names. Under NetworkAny, Hosts adds ports
// beyond 443 and 80, each as host:port. A Blocked entry is a host, an
// address or a "*." wildcard over a host, alone or as host:port, and the
// wildcard does not cover the host itself.
type Network struct {
	Mode    string
	Hosts   []string
	Blocked []string
}

// systemDirs are the directories no grant may be or be under, by operating
// system: what the person's tools run from and the system's own state.
var systemDirs = map[string][]string{
	"darwin": {"/System", "/usr", "/bin", "/sbin", "/etc", "/var", "/Library", "/Applications", "/opt"},
	"linux":  {"/usr", "/bin", "/sbin", "/etc", "/var", "/boot", "/proc", "/sys", "/dev"},
}

// Driver runs sandboxes as confined host processes. One Driver owns its data
// directory; a second built over the same directory reads the sandboxes back
// from their records.
type Driver struct {
	data    string
	home    string
	grants  []Grant
	reads   []string
	deny    []string
	network Network
	lookup  func(string) (string, bool)
	sandbox *hostsandbox.Driver
	// onRefused and allowed are Options.OnRefused and Options.Allowed.
	onRefused func(Refusal)
	allowed   func(string, map[string]string) []string
	// goos and euid are the platform and the effective user, read once and
	// replaced by tests that check the refusals of another platform.
	goos string
	euid int

	mu sync.Mutex
	// attached is every command with stdin running now, by sandbox, which a
	// stop, a delete and Close end.
	attached map[string]map[*attachedExec]struct{}
	// self is this process as the record of an attached command names its
	// holder, read by holder the first time it is needed.
	self process
}

var (
	_ driver.Driver        = (*Driver)(nil)
	_ driver.FileStore     = (*Driver)(nil)
	_ driver.HostDescriber = (*Driver)(nil)
)

// New builds the driver over its options, refusing a grant, a read path or a
// network the host's policy cannot hold.
func New(o Options) (*Driver, error) {
	if o.DataDir == "" {
		return nil, fmt.Errorf("%w: the local driver needs a data directory", driver.ErrInvalid)
	}
	data, err := filepath.Abs(o.DataDir)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(filepath.Join(data, "sandboxes"), 0o700); err != nil {
		return nil, err
	}
	home := o.Home
	if home == "" {
		if home, err = os.UserHomeDir(); err != nil {
			return nil, fmt.Errorf("local: reading the home directory: %w", err)
		}
	}
	home = resolved(filepath.Clean(home))
	lookup := o.Lookup
	if lookup == nil {
		lookup = os.LookupEnv
	}
	d := &Driver{
		data: resolved(data), home: home, lookup: lookup, goos: goruntime.GOOS, euid: os.Geteuid(),
		onRefused: o.OnRefused, allowed: o.Allowed, attached: map[string]map[*attachedExec]struct{}{},
	}
	for _, p := range append(slices.Clone(hostsandbox.AlwaysDenyRead), o.Deny...) {
		d.deny = append(d.deny, expand(home, p))
	}
	for _, g := range o.Grants {
		grant, err := d.checkGrant(g)
		if err != nil {
			return nil, err
		}
		d.grants = append(d.grants, grant)
	}
	for _, p := range o.ReadPaths {
		read, err := d.checkRead(p)
		if err != nil {
			return nil, err
		}
		d.reads = append(d.reads, read)
	}
	if d.network, err = checkNetwork(o.Network); err != nil {
		return nil, err
	}
	d.sandbox = newSandbox(hostsandbox.Config{
		Home: home, Lookup: lookup, Isolation: o.Isolation,
		Alternative: "Or run this worker with another runtime, such as CELLA_RUNTIME=podman.",
	})
	if d.network.Mode == NetworkAny && !d.sandbox.Capabilities().NetworkModes[hostsandbox.NetworkDenylist] {
		return nil, ErrNetworkUnenforceable
	}
	// A worker killed outright leaves its attached commands running, and
	// this is the next worker over the same data directory starting.
	if err = d.endOrphans(); err != nil {
		return nil, fmt.Errorf("local: reading the sandboxes: %w", err)
	}
	return d, nil
}

// newSandbox builds the operating system's sandbox the driver runs stages
// under. A test replaces it to resolve the sandbox runtime to a stand-in.
var newSandbox = hostsandbox.New

// expand resolves a leading ~ against home and cleans the path.
func expand(home, p string) string {
	switch {
	case p == "~":
		return home
	case strings.HasPrefix(p, "~/"):
		return filepath.Join(home, p[2:])
	}
	return filepath.Clean(p)
}

// resolved is a path with its symbolic links followed, or the path as it is
// where it does not exist yet.
func resolved(p string) string {
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	return p
}

// under reports whether p is base or below it.
func under(p, base string) bool {
	return p == base || base == "/" || strings.HasPrefix(p, base+string(filepath.Separator))
}

// spelled is a path as the host's rules compare it: a volume of macOS
// ignores the case of a name, so there it is lowercased.
func (d *Driver) spelled(p string) string {
	if d.goos == "darwin" {
		return strings.ToLower(p)
	}
	return p
}

// denied reports whether a host path is on or under the deny table. A path
// is also read by what it is on disk, itself and every folder above it,
// since a volume can answer to more spellings of a name than one.
func (d *Driver) denied(p string) bool {
	if d.deniedName(p) {
		return true
	}
	files := d.deniedFiles()
	for {
		if info, err := os.Lstat(p); err == nil && sameFile(files, info) {
			return true
		}
		parent := filepath.Dir(p)
		if parent == p {
			return false
		}
		p = parent
	}
}

// carriesDenied reports whether the tree at source holds something the deny
// table would name once that tree is at place: a rename of a folder above a
// denied path takes it out of the table's reach, one onto such a folder's
// name puts something of the sandbox's there, and a removal takes it along.
func (d *Driver) carriesDenied(source, place string) bool {
	at, err := os.Lstat(place)
	for _, entry := range d.deny {
		for above := filepath.Dir(entry); above != filepath.Dir(above); above = filepath.Dir(above) {
			same := d.spelled(above) == d.spelled(place)
			if !same && err == nil {
				info, aboveErr := os.Lstat(above)
				same = aboveErr == nil && os.SameFile(info, at)
			}
			if !same {
				continue
			}
			if _, inside := os.Lstat(filepath.Join(source, strings.TrimPrefix(entry, above))); inside == nil {
				return true
			}
			break
		}
	}
	return false
}

// deniedName is the deny table read by name alone, which also holds for an
// entry that does not exist yet.
func (d *Driver) deniedName(p string) bool {
	return slices.ContainsFunc(d.deny, func(entry string) bool { return under(d.spelled(p), d.spelled(entry)) })
}

// deniedFiles are the deny table's entries as they are on disk now, without
// those that do not exist.
func (d *Driver) deniedFiles() []fs.FileInfo {
	var out []fs.FileInfo
	for _, entry := range d.deny {
		if info, err := os.Lstat(entry); err == nil {
			out = append(out, info)
		}
	}
	return out
}

// sameFile reports whether info describes one of files.
func sameFile(files []fs.FileInfo, info fs.FileInfo) bool {
	return slices.ContainsFunc(files, func(file fs.FileInfo) bool { return os.SameFile(file, info) })
}

// system reports whether a path is one of the platform's system directories,
// or below one when below is set.
func (d *Driver) system(p string, below bool) bool {
	return slices.ContainsFunc(systemDirs[d.goos], func(dir string) bool {
		p, dir := d.spelled(p), d.spelled(dir)
		return p == dir || (below && under(p, dir))
	})
}

// checkGrant holds one grant to the host's rules: an absolute clean path to a
// directory the user owns, not the root, the home directory or a system
// directory, and never on or under the deny table, through a link or not.
func (d *Driver) checkGrant(g Grant) (Grant, error) {
	refuse := func(why string) (Grant, error) {
		return Grant{}, fmt.Errorf("%w: the grant %s %s", driver.ErrInvalid, g.Path, why)
	}
	if !filepath.IsAbs(g.Path) || filepath.Clean(g.Path) != g.Path {
		return refuse("is not a clean absolute path")
	}
	real, err := filepath.EvalSymlinks(g.Path)
	if err != nil {
		return refuse("does not exist")
	}
	info, err := os.Stat(real)
	if err != nil || !info.IsDir() {
		return refuse("is not a directory")
	}
	for _, p := range []string{g.Path, real} {
		switch {
		case p == "/":
			return refuse("is the root")
		case d.spelled(p) == d.spelled(d.home):
			return refuse("is the home directory")
		case d.system(p, true):
			return refuse("is a system directory")
		case d.denied(p):
			return refuse("is on the deny table")
		}
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && int(stat.Uid) != os.Getuid() {
		return refuse("belongs to another user")
	}
	return Grant{Path: real, Write: g.Write}, nil
}

// checkRead holds one read path to the host's rules: an absolute path, not
// the home directory or a system directory, and never on or under the deny
// table.
func (d *Driver) checkRead(p string) (string, error) {
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("%w: the read path %s is not absolute", driver.ErrInvalid, p)
	}
	clean, real := filepath.Clean(p), resolved(filepath.Clean(p))
	for _, q := range []string{clean, real} {
		if d.spelled(q) == d.spelled(d.home) || q == "/" || d.system(q, false) || d.denied(q) {
			return "", fmt.Errorf("%w: the read path %s is the home directory, a system directory or on the deny table", driver.ErrInvalid, p)
		}
	}
	return real, nil
}

// checkNetwork reads the host's network: none when unset, an allow list of
// hosts, or any host but a deny list, each list lowercased with its repeats
// dropped. A deny list belongs to any alone, and each entry of it reads as
// hostsandbox reads one, or the network is refused rather than block
// nothing.
func checkNetwork(n Network) (Network, error) {
	if n.Mode != NetworkAny && len(clean(n.Blocked)) > 0 {
		return Network{}, fmt.Errorf("%w: a network of %q blocks nothing; a deny list is a network of %q's", driver.ErrInvalid, n.Mode, NetworkAny)
	}
	switch n.Mode {
	case "", NetworkNone:
		return Network{Mode: NetworkNone}, nil
	case NetworkAllowlist:
		return Network{Mode: NetworkAllowlist, Hosts: clean(n.Hosts)}, nil
	case NetworkAny:
		out := Network{Mode: NetworkAny, Hosts: clean(n.Hosts), Blocked: clean(n.Blocked)}
		for _, entry := range out.Blocked {
			if !validEntry(entry) {
				return Network{}, fmt.Errorf("%w: the blocked entry %q is not a host, an address or a wildcard over a host, alone or with a port from 1 to 65535", driver.ErrInvalid, entry)
			}
		}
		return out, nil
	}
	return Network{}, fmt.Errorf("%w: the network is none, allowlist or any, not %q", driver.ErrInvalid, n.Mode)
}

// clean is a list of hosts lowercased and trimmed, without empty entries or
// repeats.
func clean(hosts []string) []string {
	var out []string
	for _, h := range hosts {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" && !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	return out
}

// hostNetwork is the host's network as a worker registers it and as a
// sandbox's egress is narrowed to it: any is the manifest's open, blocking
// what the host blocks.
func (d *Driver) hostNetwork() v1.HostNetwork {
	if d.network.Mode == NetworkAny {
		return v1.HostNetwork{Mode: string(v1.EgressOpen), Hosts: slices.Clone(d.network.Hosts), Blocked: slices.Clone(d.network.Blocked)}
	}
	return v1.HostNetwork{Mode: d.network.Mode, Hosts: slices.Clone(d.network.Hosts)}
}

func (d *Driver) Name() string      { return Name }
func (d *Driver) Isolation() string { return v1.IsolationProcess }

// Capabilities declares what an operating system's sandbox around a host
// process provides: the egress modes its own proxy enforces, with no
// gateway, which are none and an allow list, and open on a host whose
// network is any; files; a stage that outlives this process; a granted host
// folder as the workspace; and stdin on an exec with no terminal. It declares
// no attach, dial, display, input, resize, pool, mesh, ingress, volume or
// snapshot.
func (d *Driver) Capabilities() driver.Capabilities {
	egress := []v1.EgressMode{v1.EgressNone, v1.EgressAllowlist}
	if d.network.Mode == NetworkAny {
		egress = append(egress, v1.EgressOpen)
	}
	return driver.Capabilities{
		Egress: egress,
		Files:  true, Detach: true, HostWorkspace: true, EgressLocal: true, ExecStdin: true,
	}
}

// Host is the machine this driver runs on as a worker registers it.
func (d *Driver) Host() v1.HostInfo {
	host := v1.HostInfo{OS: d.goos, Arch: goruntime.GOARCH, Network: d.hostNetwork()}
	for _, g := range d.grants {
		host.Grants = append(host.Grants, v1.HostGrant{Path: g.Path, Write: g.Write})
	}
	return host
}

// Preflight refuses a platform with no sandbox this driver drives, a process
// running as root, and a machine missing the sandbox runtime, whose refusal
// names what to install.
func (d *Driver) Preflight(ctx context.Context) error {
	if _, ok := systemDirs[d.goos]; !ok {
		return fmt.Errorf("%w: the local driver runs on macOS and Linux, not %s", driver.ErrUnsupported, d.goos)
	}
	if d.euid == 0 {
		return ErrRunsAsRoot
	}
	if err := d.sandbox.Preflight(ctx); err != nil {
		return fmt.Errorf("local: the sandbox runtime is not ready: %w", err)
	}
	return nil
}

// Ready reports whether the data directory is still there.
func (d *Driver) Ready(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := os.Stat(filepath.Join(d.data, "sandboxes"))
	return err
}

// Close ends every attached command, whose pipes this process holds. A
// detached stage is left running: it belongs to its sandbox, which a stop or
// a delete ends.
func (d *Driver) Close() error {
	d.mu.Lock()
	var all []*attachedExec
	for _, set := range d.attached {
		for e := range set {
			all = append(all, e)
		}
	}
	d.mu.Unlock()
	for _, e := range all {
		e.lose()
	}
	return nil
}
