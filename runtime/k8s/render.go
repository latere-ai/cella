// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package k8s

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"maps"
	"math"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"latere.ai/x/cella/manifest"
	driver "latere.ai/x/cella/runtime"
	"latere.ai/x/cella/runtime/display"
)

// prefix qualifies every label and annotation key the driver writes. The
// domain is the contract's own, declared once in the manifest package, so a
// key this driver stamps and a key the API refuses from a body are the same
// namespace.
const prefix = manifest.ReservedKeyDomain + "/"

// The label half of the stamped identity: what a cluster can select on.
const (
	labelManagedBy = prefix + "managed-by"
	labelID        = prefix + "id"
	labelName      = prefix + "name"
	managedValue   = "cella"
	// labelPool marks a prewarmed entry. It is a label rather than an
	// annotation because it is what the pool's own list selects on, and
	// because the guarded patch of an adoption tests it (spec 020).
	labelPool = driver.PoolLabel
)

// The annotation half: what is read back rather than selected on. Each instant
// the reaper reads is its own key, so a sweep never parses the spec.
const (
	annOwner      = prefix + "owner"
	annCreatedAt  = prefix + "created-at"
	annStartedAt  = prefix + "started-at"
	annStoppedAt  = prefix + "stopped-at"
	annActivityAt = prefix + "last-activity-at"
	annExpiresAt  = prefix + "expires-at"
	annAutoStop   = prefix + "auto-stop"
	annAutoDelete = prefix + "auto-delete"
	annImage      = prefix + "image"
	// annSpec is the claim's record: the CreateSpec as JSON without its
	// credentials. The values of the environment and the gateway credential
	// are kept in the sandbox's Secret (credentials.go), because every
	// account that may read the namespace's claims reads their annotations.
	annSpec = prefix + "spec"
	// annToken records that a workload token was projected into this
	// sandbox. The token itself is never written here: the claim's record
	// is the shape of the sandbox, and a credential is not part of it. It
	// is what a Start reads to render the mount the create rendered.
	annToken = prefix + "token"
	// annProjectedAt is on the Pod alone: when the kubelet was last asked to
	// read the sandbox's Secret again (syncProjection).
	annProjectedAt = prefix + "projected-at"
)

// managedSelector narrows every list to the objects this contract owns.
const managedSelector = labelManagedBy + "=" + managedValue

// stamp is the timestamp format: RFC 3339 with nanoseconds, so a stamp taken
// twice in one millisecond is two instants and Touch is observable.
const stamp = time.RFC3339Nano

var (
	// validID is the id shape the driver accepts. The bound is the label value
	// limit, since the id is carried as one.
	validID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$`)
	// dns1123 is a legal object name.
	dns1123 = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	// labelValue is what a label may hold.
	labelValue = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9_.-]{0,61}[A-Za-z0-9])?$`)
)

// objectName derives the name of the claim and the Pod from a sandbox id. An
// id that is already a legal object name is its own name; any other is
// lowercased with its illegal bytes replaced and suffixed with eight hex
// digits of its hash, so two ids never land on one object.
func objectName(id string) string {
	if dns1123.MatchString(id) {
		return id
	}
	lower := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			return r
		case r >= 'A' && r <= 'Z':
			return r + ('a' - 'A')
		default:
			return '-'
		}
	}, id)
	sum := sha256.Sum256([]byte(id))
	return strings.Trim(lower, "-") + "-" + hex.EncodeToString(sum[:4])
}

// workspacePath is where the claim is mounted inside the sandbox.
func workspacePath(s driver.CreateSpec) string {
	if s.Workspace.Path != "" {
		return s.Workspace.Path
	}
	return driver.DefaultWorkdir
}

// checkPath refuses anything that is not an absolute, clean, non-root path.
func checkPath(p string) error {
	if p == "" || !path.IsAbs(p) || strings.Contains(p, "\x00") ||
		path.Clean(p) != p || p == "/" || slices.Contains(strings.Split(p, "/"), "..") {
		return fmt.Errorf("%w: path %q", driver.ErrInvalid, p)
	}
	return nil
}

// under reports whether p is dir or below it.
func under(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/")
}

// validate refuses a spec the cluster cannot render before any object exists.
func (d *Driver) validate(s driver.CreateSpec) error {
	if !validID.MatchString(s.ID) {
		return fmt.Errorf("%w: id %q", driver.ErrInvalid, s.ID)
	}
	if s.Image == "" {
		return fmt.Errorf("%w: a container needs an image", driver.ErrInvalid)
	}
	if len(s.Args) > 0 && len(s.Command) == 0 {
		return fmt.Errorf("%w: args without a command", driver.ErrInvalid)
	}
	if s.Lifecycle.TTL < 0 || s.Lifecycle.AutoStop < 0 || s.Lifecycle.AutoDelete < 0 {
		return fmt.Errorf("%w: a negative lifecycle duration", driver.ErrInvalid)
	}
	ws := workspacePath(s)
	if err := checkPath(ws); err != nil {
		return err
	}
	if err := checkMounts(s.Volumes, ws); err != nil {
		return err
	}
	if s.Workdir != "" {
		if err := checkPath(s.Workdir); err != nil {
			return err
		}
	}
	if _, _, err := runAs(s.User); err != nil {
		return err
	}
	if _, err := d.resources(s.Resources); err != nil {
		return err
	}
	_, err := d.diskQuantity(s.Resources.Disk)
	return err
}

// runAs reads a uid or a uid:gid pair. A user name has no numeric field on a
// Pod, and uid 0 contradicts the baseline's runAsNonRoot, so both are refused
// rather than silently dropped.
func runAs(user string) (uid, gid int64, err error) {
	if user == "" {
		return 0, 0, nil
	}
	first, second, pair := strings.Cut(user, ":")
	uid, err = strconv.ParseInt(first, 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("%w: a Pod runs as a uid, not the user name %q", driver.ErrUnsupported, user)
	}
	if uid <= 0 {
		return 0, 0, fmt.Errorf("%w: uid %d, and a sandbox never runs as root", driver.ErrInvalid, uid)
	}
	gid = uid
	if pair {
		if gid, err = strconv.ParseInt(second, 10, 64); err != nil || gid <= 0 {
			return 0, 0, fmt.Errorf("%w: gid in %q", driver.ErrInvalid, user)
		}
	}
	return uid, gid, nil
}

// resources renders the container's requests and limits. Limits are the spec's
// as written; requests are the configured fraction of them. A spec that names
// a CPU limit above its CPU runs with that limit and with the request still a
// fraction of the CPU it was granted, so the workload is guaranteed what it
// asked for and uses up to the limit when the node has it idle (spec 078).
func (d *Driver) resources(r driver.Resources) (corev1.ResourceRequirements, error) {
	cpu, err := quantity(r.CPU, d.opts.DefaultCPU, "cpu")
	if err != nil {
		return corev1.ResourceRequirements{}, err
	}
	mem, err := quantity(r.Memory, d.opts.DefaultMemory, "memory")
	if err != nil {
		return corev1.ResourceRequirements{}, err
	}
	cpuLimit := cpu
	if r.CPULimit != "" {
		if cpuLimit, err = quantity(r.CPULimit, "", "cpu limit"); err != nil {
			return corev1.ResourceRequirements{}, err
		}
		if cpuLimit.Cmp(cpu) < 0 {
			return corev1.ResourceRequirements{}, fmt.Errorf("%w: the cpu limit %q is below the cpu %q", driver.ErrInvalid, r.CPULimit, cpu.String())
		}
	}
	cpuReq := resource.NewMilliQuantity(scale(cpu.MilliValue(), d.opts.CPURequestRatio), resource.DecimalSI)
	memReq := resource.NewQuantity(scale(mem.Value(), d.opts.MemoryRequestRatio), resource.BinarySI)
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: *cpuReq, corev1.ResourceMemory: *memReq},
		Limits:   corev1.ResourceList{corev1.ResourceCPU: cpuLimit, corev1.ResourceMemory: mem},
	}, nil
}

// scale multiplies by a ratio, rounding up, and never returns zero for a
// non-zero value: a request of zero is a request the scheduler ignores.
func scale(v int64, ratio float64) int64 {
	return max(int64(math.Ceil(float64(v)*ratio)), 1)
}

func quantity(value, fallback, field string) (resource.Quantity, error) {
	if value == "" {
		value = fallback
	}
	q, err := resource.ParseQuantity(value)
	if err != nil || q.Sign() <= 0 {
		return resource.Quantity{}, fmt.Errorf("%w: %s %q", driver.ErrInvalid, field, value)
	}
	return q, nil
}

func (d *Driver) diskQuantity(disk string) (resource.Quantity, error) {
	return quantity(disk, d.opts.DefaultDisk, "disk")
}

// identity is the stamped record of one sandbox: the label half, the
// annotation half, and the spec the Pod is rendered from.
func (d *Driver) identity(s driver.CreateSpec, createdAt time.Time) (labels, annotations map[string]string, err error) {
	labels = map[string]string{labelManagedBy: managedValue, labelID: s.ID}
	if labelValue.MatchString(s.Name) {
		labels[labelName] = s.Name
	}
	if s.Prewarm {
		labels[labelPool] = "true"
	}
	// The tree position of spec 022 is the label half, because the mesh is
	// what the policy and the Service select on and the parent is what a
	// list of one sandbox's children reads.
	if labelValue.MatchString(s.Mesh.ID) {
		labels[labelMesh] = s.Mesh.ID
	}
	if labelValue.MatchString(s.Parent) {
		labels[labelParent] = s.Parent
	}
	encoded, err := encodeRecord(s)
	if err != nil {
		return nil, nil, err
	}
	annotations = map[string]string{
		annOwner:      s.Owner,
		annImage:      s.Image,
		annCreatedAt:  createdAt.Format(stamp),
		annActivityAt: createdAt.Format(stamp),
		annSpec:       encoded,
	}
	maps.Copy(annotations, lifecycleAnnotations(s.Lifecycle, createdAt))
	return labels, annotations, nil
}

// lifecycleAnnotations renders the deadline half the reaper reads. A zero
// duration is an absent key, so "never" is the absence of a deadline rather
// than a value that means never.
func lifecycleAnnotations(l driver.Lifecycle, createdAt time.Time) map[string]string {
	out := map[string]string{}
	if l.TTL > 0 {
		out[annExpiresAt] = createdAt.Add(l.TTL).Format(stamp)
	}
	if l.AutoStop > 0 {
		out[annAutoStop] = l.AutoStop.String()
	}
	if l.AutoDelete > 0 {
		out[annAutoDelete] = l.AutoDelete.String()
	}
	return out
}

// claim renders the workspace claim, the durable half of a sandbox.
func (d *Driver) claim(s driver.CreateSpec, now time.Time) (*corev1.PersistentVolumeClaim, error) {
	size, err := d.diskQuantity(s.Resources.Disk)
	if err != nil {
		return nil, err
	}
	labels, annotations, err := d.identity(s, now)
	if err != nil {
		return nil, err
	}
	annotations[annStartedAt] = now.Format(stamp)
	pvc := &corev1.PersistentVolumeClaim{
		Name: objectName(s.ID), Namespace: d.opts.Namespace,
		Labels: labels, Annotations: annotations,
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: size}},
		},
	}
	if d.opts.StorageClass != "" {
		class := d.opts.StorageClass
		pvc.Spec.StorageClassName = &class
	}
	return pvc, nil
}

// keepAlive is the command of a sandbox whose manifest names none: a process
// that holds the Pod open for Exec and leaves on the first TERM.
var keepAlive = []string{"/bin/sh", "-c", "trap 'exit 0' TERM; while :; do sleep 60 & wait $!; done"}

// homeEnv is the variable that names the workload's home.
const homeEnv = "HOME"

// homeDir is the directory of the workspace claim that holds the image's home
// (Options.Home), so what is written there outlives a restart.
const homeDir = ".home"

// homeMounted reports whether the sandbox's Pod mounts the image's home from
// its claim: the driver names a home, and the home and the workspace are
// apart. A home that holds the workspace would be filled with a copy of the
// claim itself, and one inside the workspace is on the claim already.
func (d *Driver) homeMounted(s driver.CreateSpec) bool {
	ws := workspacePath(s)
	return d.opts.Home != "" && !under(d.opts.Home, ws) && !under(ws, d.opts.Home)
}

// fillHome is the init container's program, with the image's home as $1 and
// the directory on the claim as $2. It fills the directory once, the first
// time the sandbox starts, and leaves it as the workload left it on every
// start after, so a setting or an install is never overwritten by the
// image's copy. The copy is made beside the directory and renamed into
// place, so a start that died half way fills it again. An image with no such
// home gets an empty one.
const fillHome = `set -e
[ -d "$2" ] && exit 0
rm -rf "$2.fill"
mkdir "$2.fill"
if [ -d "$1" ]; then cp -a "$1/." "$2.fill/"; fi
mv "$2.fill" "$2"`

// mountHome makes the image's home writable: the workload mounts the
// directory homeDir of the workspace claim at home, and an init container of
// the same image, under the same baseline and limits, fills that directory
// from the image's own copy before the workload starts.
func mountHome(pod *corev1.Pod, home, ws string, resources corev1.ResourceRequirements) {
	main := &pod.Spec.Containers[0]
	main.VolumeMounts = append(main.VolumeMounts, corev1.VolumeMount{Name: "workspace", MountPath: home, SubPath: homeDir})
	pod.Spec.InitContainers = append(pod.Spec.InitContainers, corev1.Container{
		Name:            HomeContainer,
		Image:           main.Image,
		Command:         []string{"sh", "-c", fillHome, HomeContainer, home, path.Join(ws, homeDir)},
		Resources:       resources,
		VolumeMounts:    []corev1.VolumeMount{{Name: "workspace", MountPath: ws}},
		SecurityContext: hardened(),
	})
}

// workloadEnv is the environment the workload container starts with: the
// sandbox's own, the token's path where it carries an identity, the gateway's
// doors, the sandbox's credential and the trust variables, so every client
// that honors them leaves through the gateway the rule leaves open (spec
// 018), and the screen to draw on beside the desktop of spec 023.
//
// HOME, where the sandbox's own environment names none, is a place the
// workload writes and a restart keeps: the image's home made writable
// (Options.Home), or else the workspace. The root file system is read only,
// so a tool that keeps its settings or its installs under an unwritable
// home fails.
func (d *Driver) workloadEnv(s driver.CreateSpec, token bool) map[string]string {
	environment := maps.Clone(s.Env)
	if environment == nil {
		environment = map[string]string{}
	}
	if _, named := environment[homeEnv]; !named {
		environment[homeEnv] = workspacePath(s)
		if d.homeMounted(s) {
			environment[homeEnv] = d.opts.Home
		}
	}
	if token {
		environment[driver.TokenFileEnv] = driver.TokenPath
	}
	environment = egressEnv(environment, s.Egress)
	if s.Display != nil {
		environment = withDisplayEnv(environment)
	}
	return environment
}

// pod renders the compute half. Every field of the security baseline is set
// here rather than inherited, so a cluster with permissive defaults grants a
// sandbox nothing extra.
//
// token says whether the sandbox carries an identity, which a create reads
// off the spec it was given and a start off the claim's record, because the
// value the create carried is not kept anywhere this call can reach.
//
// Every variable of the workload container is a reference to a key of the
// sandbox's Secret, named for the start at now; the caller writes those keys
// before it creates the Pod (podEnvData).
func (d *Driver) pod(s driver.CreateSpec, now time.Time, token bool) (*corev1.Pod, error) {
	if err := d.validate(s); err != nil {
		return nil, err
	}
	name := objectName(s.ID)
	labels, annotations, err := d.identity(s, now)
	if err != nil {
		return nil, err
	}
	for _, key := range []string{annSpec, annActivityAt, annExpiresAt, annAutoStop, annAutoDelete} {
		delete(annotations, key)
	}
	// The rule of spec 018 selects the Pod by this label, which the helper
	// of a transfer carries as well.
	labels[labelSandbox] = s.ID
	if token {
		annotations[annToken] = "true"
	}
	uid, gid, err := runAs(s.User)
	if err != nil {
		return nil, err
	}
	if uid == 0 {
		uid, gid = d.opts.RunAsUser, d.opts.RunAsGroup
	}
	limits, err := d.resources(s.Resources)
	if err != nil {
		return nil, err
	}
	ws := workspacePath(s)
	workdir := s.Workdir
	if workdir == "" {
		workdir = ws
	}
	command := s.Command
	args := s.Args
	if len(command) == 0 {
		command, args = keepAlive, nil
	}
	pod := &corev1.Pod{
		Name: name, Namespace: d.opts.Namespace,
		Labels: labels, Annotations: annotations,
		Spec: corev1.PodSpec{
			// A mesh member is addressed at its own name under the mesh's
			// headless Service, which is the two fields the kubelet writes
			// into the cluster's DNS (spec 022).
			Hostname:                      meshHostname(s),
			Subdomain:                     meshSubdomain(s),
			RestartPolicy:                 corev1.RestartPolicyNever,
			AutomountServiceAccountToken:  ptr(false),
			EnableServiceLinks:            ptr(false),
			HostNetwork:                   false,
			HostPID:                       false,
			HostIPC:                       false,
			ShareProcessNamespace:         ptr(false),
			TerminationGracePeriodSeconds: ptr(int64(d.opts.GracePeriod / time.Second)),
			NodeSelector:                  maps.Clone(d.opts.NodeSelector),
			Tolerations:                   tolerations(d.opts.Tolerations),
			ImagePullSecrets:              pullSecrets(d.opts.ImagePullSecrets),
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot:   ptr(true),
				RunAsUser:      ptr(uid),
				RunAsGroup:     ptr(gid),
				FSGroup:        ptr(gid),
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			Containers: []corev1.Container{{
				Name:       Container,
				Image:      s.Image,
				Command:    slices.Clone(command),
				Args:       slices.Clone(args),
				Env:        secretEnv(s.ID, generation(now), d.workloadEnv(s, token)),
				WorkingDir: workdir,
				Resources:  limits,
				VolumeMounts: []corev1.VolumeMount{
					{Name: "workspace", MountPath: ws},
					{Name: "tmp", MountPath: "/tmp"},
				},
				SecurityContext: hardened(),
			}},
			Volumes: []corev1.Volume{
				{Name: "workspace",
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: name}},
				{Name: "tmp", EmptyDir: &corev1.EmptyDirVolumeSource{}},
			},
		},
	}
	// The volumes the sandbox mounts (spec 019), read-only where the mount
	// is. The record on the claim keeps them, so a start renders them again.
	mountVolumes(pod, s.Volumes)
	if d.homeMounted(s) {
		mountHome(pod, d.opts.Home, ws, limits)
	}
	if token || s.Egress.CAPEM != "" {
		volume, mount := tokenProjection(s.ID)
		pod.Spec.Volumes = append(pod.Spec.Volumes, volume)
		container := &pod.Spec.Containers[0]
		container.VolumeMounts = append(container.VolumeMounts, mount)
	}
	// The desktop of spec 023 is a second container sharing the workload's
	// /tmp, which is where the X socket lands. The workload is told which
	// screen to draw on (workloadEnv) and needs none of the desktop's own
	// tools.
	if s.Display != nil {
		desktop, err := d.displayContainer(*s.Display)
		if err != nil {
			return nil, err
		}
		pod.Spec.Containers = append(pod.Spec.Containers, desktop)
	}
	return pod, nil
}

// withDisplayEnv adds what a workload beside the desktop needs to address the
// screen. The geometry and the home are the desktop's own and are not set on
// the workload, whose home is its own (workloadEnv).
func withDisplayEnv(environment map[string]string) map[string]string {
	out := maps.Clone(environment)
	if out == nil {
		out = map[string]string{}
	}
	out[display.DisplayEnv] = display.DisplayValue
	return out
}

// hardened is the container half of the baseline: no new privileges, no
// capabilities, and a root file system nothing writes to. The workspace and
// /tmp are the writable mounts.
func hardened() *corev1.SecurityContext {
	return &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr(false),
		Privileged:               ptr(false),
		ReadOnlyRootFilesystem:   ptr(true),
		RunAsNonRoot:             ptr(true),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}

// env renders an environment of the driver's own constants inline, sorted, so
// two renders of one spec are equal objects and a diff of a Pod is a diff of
// the sandbox. Only the desktop container's geometry is rendered this way;
// the workload's variables are references (secretEnv).
func env(m map[string]string) []corev1.EnvVar {
	out := make([]corev1.EnvVar, 0, len(m))
	for _, k := range slices.Sorted(maps.Keys(m)) {
		out = append(out, corev1.EnvVar{Name: k, Value: m[k]})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// tolerations reads the operator's generic maps into the cluster's type.
func tolerations(in []map[string]string) []corev1.Toleration {
	var out []corev1.Toleration
	for _, t := range in {
		tol := corev1.Toleration{
			Key:      t["key"],
			Operator: corev1.TolerationOperator(t["operator"]),
			Value:    t["value"],
			Effect:   corev1.TaintEffect(t["effect"]),
		}
		if tol.Operator == "" {
			tol.Operator = corev1.TolerationOpExists
			if tol.Value != "" {
				tol.Operator = corev1.TolerationOpEqual
			}
		}
		if seconds, err := strconv.ParseInt(t["tolerationSeconds"], 10, 64); err == nil {
			tol.TolerationSeconds = &seconds
		}
		out = append(out, tol)
	}
	return out
}

func pullSecrets(names []string) []corev1.LocalObjectReference {
	var out []corev1.LocalObjectReference
	for _, n := range names {
		out = append(out, corev1.LocalObjectReference{Name: n})
	}
	return out
}

func ptr[T any](v T) *T { return &v }

// specOf reads the CreateSpec back from the claim, without the credentials
// the record leaves out. It is the user's labels of Inspect, the size, the
// ports and the workdir; fullSpec puts the credentials back for the Pod a
// Start renders and the command an Exec runs.
func specOf(pvc *corev1.PersistentVolumeClaim) (driver.CreateSpec, error) {
	raw, ok := pvc.Annotations[annSpec]
	if !ok {
		return driver.CreateSpec{}, fmt.Errorf("%w: claim %s carries no spec annotation", driver.ErrInvalid, pvc.Name)
	}
	var s driver.CreateSpec
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return driver.CreateSpec{}, fmt.Errorf("%w: claim %s spec annotation: %w", driver.ErrInvalid, pvc.Name, err)
	}
	return s, nil
}

// parseStamp reads one stamped instant; an absent or unreadable value is the
// zero time, which every caller already reads as "not recorded".
func parseStamp(annotations map[string]string, key string) time.Time {
	t, err := time.Parse(stamp, annotations[key])
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

func parseDuration(annotations map[string]string, key string) time.Duration {
	d, err := time.ParseDuration(annotations[key])
	if err != nil || d < 0 {
		return 0
	}
	return d
}

// sortedEnv renders a merged environment as the argv assignments Exec passes
// to env, sorted so one request builds one command line.
func sortedEnv(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}
