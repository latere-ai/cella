// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package k8s

import (
	"context"
	"encoding/json/v2"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"latere.ai/x/cella/egress"
	driver "latere.ai/x/cella/runtime"
)

// tokenSpec is a create that carries an identity.
func tokenSpec(id string, token string) driver.CreateSpec {
	s := spec(id)
	s.Token = []byte(token)
	return s
}

// secretOf reads the sandbox's token Secret from the cluster double.
func (h *harness) secretOf(t *testing.T, id string) *corev1.Secret {
	t.Helper()
	secret, err := h.cs.CoreV1().Secrets(namespace).Get(t.Context(), tokenSecretName(id), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("token secret %s: %v", id, err)
	}
	return secret
}

// TestTokenIsASecretProjectedReadOnly is spec 006's identity as a cluster
// holds it: one Secret per sandbox, projected on the reserved directory,
// created before the Pod that mounts it.
func TestTokenIsASecretProjectedReadOnly(t *testing.T) {
	h := newHarness(t)
	const id = "sbx_token"
	h.created(t, tokenSpec(id, "first"))

	secret := h.secretOf(t, id)
	if got := string(secret.Data[tokenKey]); got != "first" {
		t.Errorf("the secret holds %q, want %q", got, "first")
	}
	if secret.Labels[labelID] != id || secret.Labels[labelManagedBy] != managedValue {
		t.Errorf("the secret is stamped %v", secret.Labels)
	}

	pod := h.podOf(t, id)
	volume := volumeNamed(t, pod, tokenVolume)
	if volume.Projected == nil || len(volume.Projected.Sources) != 1 {
		t.Fatalf("the token volume is %+v, want one projected source", volume)
	}
	source := volume.Projected.Sources[0].Secret
	if source == nil || source.Name != tokenSecretName(id) {
		t.Fatalf("the projected source is %+v, want the sandbox's secret", source)
	}
	if source.Optional == nil || !*source.Optional {
		t.Error("the projected secret is required, so a Pod outlives its own identity badly")
	}
	// The token and the gateway's authority, each at its reserved path, the
	// authority readable by every user of the sandbox.
	if len(source.Items) != 2 || source.Items[0].Key != tokenKey || source.Items[0].Path != path.Base(driver.TokenPath) ||
		source.Items[1].Key != authorityKey || source.Items[1].Path != path.Base(egress.CAPath) ||
		source.Items[1].Mode == nil || *source.Items[1].Mode != authorityMode {
		t.Errorf("the projected items are %v, want the token at %s and the authority at %s", source.Items, driver.TokenPath, egress.CAPath)
	}
	if volume.Projected.DefaultMode == nil || *volume.Projected.DefaultMode != tokenMode {
		t.Errorf("the projected mode is %v, want %o", volume.Projected.DefaultMode, tokenMode)
	}

	mount := mountNamed(t, pod, tokenVolume)
	if mount.MountPath != tokenMount || !mount.ReadOnly {
		t.Errorf("the token mount is %+v, want %s read-only", mount, tokenMount)
	}
	if got := h.envOf(t, pod)[driver.TokenFileEnv]; got != driver.TokenPath {
		t.Errorf("%s = %q, want %q", driver.TokenFileEnv, got, driver.TokenPath)
	}
}

// TestTokenIsNotInTheClaimsRecord holds the one rule a projected credential
// has on a cluster: the claim keeps the shape of the sandbox, and an
// annotation is readable by everyone who can read the claim.
func TestTokenIsNotInTheClaimsRecord(t *testing.T) {
	h := newHarness(t)
	const id = "sbx_record"
	h.created(t, tokenSpec(id, "a-secret-token"))
	pvc := h.claimOf(t, id)
	for key, value := range pvc.Annotations {
		if strings.Contains(value, "a-secret-token") {
			t.Errorf("the claim annotation %s carries the token", key)
		}
	}
	if pvc.Annotations[annToken] != "true" {
		t.Errorf("the claim does not record that a token was projected: %v", pvc.Annotations)
	}
	var s driver.CreateSpec
	if err := json.Unmarshal([]byte(pvc.Annotations[annSpec]), &s); err != nil {
		t.Fatal(err)
	}
	if len(s.Token) != 0 {
		t.Errorf("the recorded spec carries a token of %d bytes", len(s.Token))
	}
}

// TestStartKeepsTheProjection rebuilds the Pod from the claim's record, which
// does not hold the token, and still mounts the identity the sandbox has.
func TestStartKeepsTheProjection(t *testing.T) {
	h := newHarness(t)
	const id = "sbx_restart"
	h.created(t, tokenSpec(id, "first"))
	if err := h.Stop(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if err := h.Start(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	pod := h.podOf(t, id)
	mountNamed(t, pod, tokenVolume)
	if got := h.envOf(t, pod)[driver.TokenFileEnv]; got != driver.TokenPath {
		t.Errorf("%s = %q after a start, want %q", driver.TokenFileEnv, got, driver.TokenPath)
	}
	if got := string(h.secretOf(t, id).Data[tokenKey]); got != "first" {
		t.Errorf("the secret holds %q after a start, want %q", got, "first")
	}
}

// TestUpdateReprojectsTheToken is the rotation the reaper drives: the Secret
// is replaced in place, so the kubelet re-syncs the file and the workload is
// never restarted.
func TestUpdateReprojectsTheToken(t *testing.T) {
	h := newHarness(t)
	const id = "sbx_rotate"
	h.created(t, tokenSpec(id, "first"))
	h.cs.ClearActions()
	if err := h.Update(t.Context(), id, driver.Change{Token: []byte("second")}); err != nil {
		t.Fatal(err)
	}
	if got := string(h.secretOf(t, id).Data[tokenKey]); got != "second" {
		t.Errorf("the secret holds %q, want %q", got, "second")
	}
	for _, action := range h.cs.Actions() {
		if action.GetResource().Resource == "pods" && action.GetVerb() != "get" && action.GetVerb() != "patch" {
			t.Errorf("the rotation %sd the Pod; a re-projection keeps the workload running", action.GetVerb())
		}
	}
}

// TestARotatedTokenIsWhatTheNextCommandReads: the token before is revoked once
// the update answers, so the update answers when the file holds the new one,
// also where the kubelet's first sync still read the Secret as it was.
func TestARotatedTokenIsWhatTheNextCommandReads(t *testing.T) {
	for name, behind := range map[string]int{"AtTheFirstSync": 0, "AtTheSecondSync": 1} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			const id = "sbx_rotate"
			h.created(t, tokenSpec(id, "first"))
			dir := t.TempDir()
			h.onThisHost(t, id, dir)
			if err := os.WriteFile(filepath.Join(dir, path.Base(driver.TokenPath)), []byte("first"), 0o600); err != nil {
				t.Fatal(err)
			}
			h.tokenSyncs(t, id, dir, behind)
			if err := h.Update(t.Context(), id, driver.Change{Token: []byte("second")}); err != nil {
				t.Fatal(err)
			}
			if got := h.readToken(t, id); got != "second" {
				t.Errorf("the first command after the rotation reads the token %q", got)
			}
			for _, c := range h.exec.ran() {
				if strings.Contains(strings.Join(c.argv, " "), "second") {
					t.Errorf("a request for a command names the token: %q", c.argv)
				}
			}
		})
	}
}

// TestARotationNeedsNoAnswerFromTheContainer: the Secret holds the new token
// whatever the container says, so a rotation holds where no container runs,
// where the Pod shows no token, and where the image has no shell to ask with.
func TestARotationNeedsNoAnswerFromTheContainer(t *testing.T) {
	h := newHarness(t)
	h.created(t, tokenSpec("sbx_stopped", "first"))
	if err := h.Stop(t.Context(), "sbx_stopped"); err != nil {
		t.Fatal(err)
	}
	h.created(t, spec("sbx_late"))
	h.created(t, tokenSpec("sbx_no_shell", "first"))
	h.exec.handle = func(context.Context, execCall, io.Reader, io.Writer, io.Writer) error { return exited(127) }
	for id, asked := range map[string]int{"sbx_stopped": 0, "sbx_late": 0, "sbx_no_shell": 1} {
		before := h.exec.count()
		if err := h.Update(t.Context(), id, driver.Change{Token: []byte("second")}); err != nil {
			t.Errorf("the rotation of %s answered %v", id, err)
		}
		if got := h.exec.count() - before; got != asked {
			t.Errorf("the rotation of %s ran %d commands, want %d", id, got, asked)
		}
		if got := string(h.secretOf(t, id).Data[tokenKey]); got != "second" {
			t.Errorf("the secret of %s holds %q", id, got)
		}
	}
}

// TestUpdateOfAMissingSandboxProjectsNothing keeps a rotation against a
// sandbox this cluster does not have from creating the Secret of one.
func TestUpdateOfAMissingSandboxProjectsNothing(t *testing.T) {
	h := newHarness(t)
	if err := h.Update(t.Context(), "sbx_gone", driver.Change{Token: []byte("first")}); err == nil {
		t.Fatal("a re-projection into a sandbox that does not exist was reported as a success")
	}
	if _, err := h.cs.CoreV1().Secrets(namespace).Get(t.Context(), tokenSecretName("sbx_gone"), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("the refused re-projection left a secret behind: %v", err)
	}
}

// TestUpdateAddsTheProjectionToASandboxWithout gives a sandbox created before
// this control plane minted anything an identity at its next start.
func TestUpdateAddsTheProjectionToASandboxWithout(t *testing.T) {
	h := newHarness(t)
	const id = "sbx_late"
	h.created(t, spec(id))
	if err := h.Update(t.Context(), id, driver.Change{Token: []byte("first")}); err != nil {
		t.Fatal(err)
	}
	if h.claimOf(t, id).Annotations[annToken] != "true" {
		t.Fatal("the claim does not record the projection the update made")
	}
	if err := h.Stop(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if err := h.Start(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	mountNamed(t, h.podOf(t, id), tokenVolume)
}

// TestDeleteRemovesTheSecret leaves no identity behind: the sandbox is gone
// and so is the material that spoke for it.
func TestDeleteRemovesTheSecret(t *testing.T) {
	h := newHarness(t)
	const id = "sbx_gone_token"
	h.created(t, tokenSpec(id, "first"))
	if err := h.Delete(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if _, err := h.cs.CoreV1().Secrets(namespace).Get(t.Context(), tokenSecretName(id), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("the token secret outlived the sandbox: %v", err)
	}
	// A second delete of the same sandbox is the state this asks for.
	if err := h.Delete(t.Context(), id); err != nil {
		t.Fatalf("a repeated delete: %v", err)
	}
}

// TestNoTokenProjectsNothing is the hosted regression restated on a cluster.
func TestNoTokenProjectsNothing(t *testing.T) {
	h := newHarness(t)
	const id = "sbx_plain"
	h.created(t, spec(id))
	pod := h.podOf(t, id)
	if slices.ContainsFunc(pod.Spec.Volumes, func(v corev1.Volume) bool { return v.Name == tokenVolume }) {
		t.Error("a token volume was rendered for a sandbox that carries none")
	}
	if _, ok := h.envOf(t, pod)[driver.TokenFileEnv]; ok {
		t.Errorf("%s is set on a sandbox with no token", driver.TokenFileEnv)
	}
	if h.claimOf(t, id).Annotations[annToken] != "" {
		t.Error("the claim records a projection that did not happen")
	}
	if _, held := h.secretOf(t, id).Data[tokenKey]; held {
		t.Error("the Secret of a sandbox with no token holds one")
	}
}

// TestFileHelperCarriesNoToken keeps the transfer Pod out of the identity: it
// reaches the claim's files and nothing the sandbox holds.
func TestFileHelperCarriesNoToken(t *testing.T) {
	h := newHarness(t)
	const id = "sbx_helper"
	h.created(t, tokenSpec(id, "first"))
	helper, err := h.helperPod(id, tokenSpec(id, "first"))
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(helper.Spec.Volumes, func(v corev1.Volume) bool { return v.Name == tokenVolume }) {
		t.Error("the transfer helper mounts the sandbox's identity")
	}
}

func volumeNamed(t *testing.T, pod *corev1.Pod, name string) corev1.Volume {
	t.Helper()
	for _, v := range pod.Spec.Volumes {
		if v.Name == name {
			return v
		}
	}
	t.Fatalf("the Pod has no volume %q; it has %v", name, pod.Spec.Volumes)
	return corev1.Volume{}
}

func mountNamed(t *testing.T, pod *corev1.Pod, name string) corev1.VolumeMount {
	t.Helper()
	for _, m := range pod.Spec.Containers[0].VolumeMounts {
		if m.Name == name {
			return m
		}
	}
	t.Fatalf("the container has no mount %q; it has %v", name, pod.Spec.Containers[0].VolumeMounts)
	return corev1.VolumeMount{}
}

// resolved is the environment a rendered Pod's workload container would
// start with, given the Secret data its start writes: an inline value as
// written and a reference as the data holds its key. A reference whose key
// is not in the data is absent, so a comparison names it.
func resolved(pod *corev1.Pod, data map[string][]byte) map[string]string {
	out := map[string]string{}
	for _, e := range pod.Spec.Containers[0].Env {
		switch {
		case e.ValueFrom == nil:
			out[e.Name] = e.Value
		case e.ValueFrom.SecretKeyRef != nil:
			if value, ok := data[e.ValueFrom.SecretKeyRef.Key]; ok {
				out[e.Name] = string(value)
			}
		}
	}
	return out
}

// TestARotationWaitsForNoContainerThatIsSilent: a container that takes the
// question and never answers holds a rotation for its bound alone.
func TestARotationWaitsForNoContainerThatIsSilent(t *testing.T) {
	h := newHarness(t)
	const id = "sbx_silent"
	h.created(t, tokenSpec(id, "first"))
	h.exec.handle = func(ctx context.Context, _ execCall, _ io.Reader, _, _ io.Writer) error {
		<-ctx.Done()
		return ctx.Err()
	}
	began := time.Now()
	if err := h.Update(t.Context(), id, driver.Change{Token: []byte("second")}); err != nil {
		t.Errorf("the rotation answered %v", err)
	}
	if took := time.Since(began); took >= adoptionArrival {
		t.Errorf("the rotation took %v", took)
	}
	if got := string(h.secretOf(t, id).Data[tokenKey]); got != "second" {
		t.Errorf("the secret holds %q", got)
	}
}

// tokenSyncs has a kubelet write the token of the sandbox's Secret into dir a
// moment after each change of its Pod, which is when a real one reads a Secret
// again before its own period is over. It answers the first changes, as many
// as behind says, from the Secret as it was.
func (h *harness) tokenSyncs(t *testing.T, id, dir string, behind int) {
	var syncs sync.WaitGroup
	t.Cleanup(syncs.Wait)
	h.cs.PrependReactor("patch", "pods", func(k8stesting.Action) (bool, kruntime.Object, error) {
		if behind > 0 {
			behind--
			return false, nil, nil
		}
		syncs.Go(func() {
			time.Sleep(20 * time.Millisecond)
			secret, err := h.cs.CoreV1().Secrets(namespace).Get(context.WithoutCancel(t.Context()), tokenSecretName(id), metav1.GetOptions{})
			if err == nil {
				err = os.WriteFile(filepath.Join(dir, path.Base(driver.TokenPath)), secret.Data[tokenKey], 0o600)
			}
			if err != nil {
				t.Errorf("the kubelet's sync: %v", err)
			}
		})
		return false, nil, nil
	})
}

// readToken is the token file as one command of the sandbox reads it.
func (h *harness) readToken(t *testing.T, id string) string {
	t.Helper()
	e, err := h.Exec(t.Context(), id, driver.ExecRequest{Command: []string{"cat", driver.TokenPath}})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = io.Copy(io.Discard, e.Stderr()) }()
	out, err := io.ReadAll(e.Stdout())
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// envOf is the environment the kubelet gives a Pod's workload container: an
// inline value as written and a reference resolved against the Secret it
// names as the cluster double holds it now. A reference to a key that is not
// there fails the test, as it keeps a real container from starting.
func (h *harness) envOf(t *testing.T, pod *corev1.Pod) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, e := range pod.Spec.Containers[0].Env {
		if e.ValueFrom == nil {
			out[e.Name] = e.Value
			continue
		}
		ref := e.ValueFrom.SecretKeyRef
		if ref == nil {
			t.Fatalf("%s is neither a value nor a Secret reference: %+v", e.Name, e.ValueFrom)
		}
		secret, err := h.cs.CoreV1().Secrets(pod.Namespace).Get(t.Context(), ref.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("%s references the Secret %s: %v", e.Name, ref.Name, err)
		}
		value, ok := secret.Data[ref.Key]
		if !ok {
			t.Fatalf("%s references the key %s, which the Secret %s does not hold", e.Name, ref.Key, ref.Name)
		}
		out[e.Name] = string(value)
	}
	return out
}

// TestUpdateCarriesTheTokenBesideTheOtherFields keeps one call that changes
// the labels and the identity from dropping either half.
func TestUpdateCarriesTheTokenBesideTheOtherFields(t *testing.T) {
	h := newHarness(t)
	const id = "sbx_both"
	h.created(t, spec(id))
	labels := map[string]string{"team": "a"}
	if err := h.Update(t.Context(), id, driver.Change{Labels: &labels, Token: []byte("first")}); err != nil {
		t.Fatal(err)
	}
	pvc := h.claimOf(t, id)
	if pvc.Annotations[annToken] != "true" {
		t.Errorf("the claim does not record the projection: %v", pvc.Annotations)
	}
	s, err := specOf(pvc)
	if err != nil {
		t.Fatal(err)
	}
	if s.Labels["team"] != "a" {
		t.Errorf("the labels the same call carried were dropped: %v", s.Labels)
	}
	if got := string(h.secretOf(t, id).Data[tokenKey]); got != "first" {
		t.Errorf("the secret holds %q, want %q", got, "first")
	}
}
