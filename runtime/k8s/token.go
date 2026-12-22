// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package k8s

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"latere.ai/x/cella/egress"
	driver "latere.ai/x/cella/runtime"
)

// The projection of spec 006's identity and spec 018's trust file on a
// cluster: one Secret per sandbox, mounted read-only on the directory the
// control plane reserves, with the token as one key and the trust file, the
// public roots and the gateway's certificate authority, as another. The same
// Secret keeps the sandbox's credentials under the keys of credentials.go,
// which the projection does not list and so never mounts.
const (
	// tokenVolume is the name of the projected volume inside the Pod.
	tokenVolume = "cella-token"
	// tokenKey is the Secret key and the file name inside the mount, so the
	// file lands exactly at runtime.TokenPath.
	tokenKey = "token"
	// tokenMode is what the file is created with. Group read is added by
	// the kubelet where the Pod carries an fsGroup, which the baseline sets
	// to the sandbox's own group, so the sandbox reads its identity and
	// nothing outside the Pod can.
	tokenMode int32 = 0o400
	// authorityKey is the trust file, the public roots and the gateway's
	// authority, and the file name that lands it at egress.CAPath beside the
	// token.
	authorityKey = "egress-ca.pem"
	// authorityMode is readable by every user of the sandbox: it holds
	// certificates and no secret, and a tool the workload runs as another
	// user verifies through it as well.
	authorityMode int32 = 0o444
)

// tokenMount is the directory the Secret is projected on, which is the parent
// of the reserved path. It is a directory and not a subPath mount of one key,
// because a subPath does not follow a Secret that changes and a rotation
// would then need a restart.
var tokenMount = path.Dir(driver.TokenPath)

// tokenSecretName is the Secret of one sandbox. It is derived from the object
// name, so a start rebuilds the reference from the id alone.
func tokenSecretName(id string) string { return "cella-token-" + objectName(id) }

// tokenProjection is the volume and the mount every Pod of a sandbox with an
// identity or a trust file carries. Both keys are listed whichever the Secret
// holds, so a prewarmed entry that is adopted later receives both through the
// kubelet's sync. The source is optional, which covers a missing
// key as well as a missing Secret, so a Pod whose Secret was removed starts
// with an empty directory rather than staying Pending forever.
func tokenProjection(id string) (corev1.Volume, corev1.VolumeMount) {
	mode := tokenMode
	optional := true
	volume := corev1.Volume{
		Name: tokenVolume,
		Projected: &corev1.ProjectedVolumeSource{
			DefaultMode: &mode,
			Sources: []corev1.VolumeProjection{{
				Secret: &corev1.SecretProjection{
					Name: tokenSecretName(id),
					Items: []corev1.KeyToPath{
						{Key: tokenKey, Path: path.Base(driver.TokenPath)},
						{Key: authorityKey, Path: path.Base(egress.CAPath), Mode: ptr(authorityMode)},
					},
					Optional: &optional,
				},
			}},
		},
	}
	return volume, corev1.VolumeMount{Name: tokenVolume, MountPath: tokenMount, ReadOnly: true}
}

// putTrust adds the trust file to the Secret data a write carries: the
// driver's public roots, then the gateway's authority the sandbox was created
// with. A sandbox created with no authority carries no trust file.
func (d *Driver) putTrust(data map[string][]byte, authority string) {
	if bundle := egress.TrustBundle(d.opts.TrustRoots, authority); bundle != nil {
		data[authorityKey] = bundle
	}
}

// putSecret creates the sandbox's Secret, or writes the keys given into the
// one there and leaves every other key as it is. A token rotation is such a
// write, of the token and the trust file: the kubelet writes the projected
// files again at its next sync and the workload keeps running.
//
// owner is the sandbox's claim as the cluster last answered it. The Secret
// names it as its owner, so a claim removed by anything other than this
// driver takes the Secret, and the credentials in it, with it. A claim with no
// uid, which only a client double answers, is named by no reference.
//
// replaced, when set, names keys the write owns as a set: one it reports
// that is not in data is removed, so a variable an earlier start carried does
// not outlive it. A write that loses a race to another writer of the Secret
// reads it again and merges again, since what it merges is fixed keys.
func (d *Driver) putSecret(ctx context.Context, id string, owner *corev1.PersistentVolumeClaim, data map[string][]byte, replaced func(string) bool) error {
	secrets := d.cs.CoreV1().Secrets(d.opts.Namespace)
	secret := &corev1.Secret{
		Name: tokenSecretName(id), Namespace: d.opts.Namespace,
		Labels: map[string]string{labelManagedBy: managedValue, labelID: id},
		Type:   corev1.SecretTypeOpaque,
		Data:   maps.Clone(data),
	}
	secret.OwnerReferences = ownedBy(nil, owner)
	_, err := secrets.Create(ctx, secret, metav1.CreateOptions{})
	if !apierrors.IsAlreadyExists(err) {
		return mapErr(err, "token secret create")
	}
	var last error
	for range patchAttempts {
		current, err := secrets.Get(ctx, secret.Name, metav1.GetOptions{})
		if err != nil {
			return mapErr(err, "token secret get")
		}
		if current.Data == nil {
			current.Data = map[string][]byte{}
		}
		if replaced != nil {
			maps.DeleteFunc(current.Data, func(key string, _ []byte) bool {
				_, kept := data[key]
				return replaced(key) && !kept
			})
		}
		maps.Copy(current.Data, data)
		current.OwnerReferences = ownedBy(current.OwnerReferences, owner)
		_, err = secrets.Update(ctx, current, metav1.UpdateOptions{})
		if !apierrors.IsConflict(err) {
			return mapErr(err, "token secret update")
		}
		last = err
	}
	return fmt.Errorf("token secret update lost %d attempts: %w", patchAttempts, last)
}

// ownedBy adds the claim to a Secret's owner references when it is not there
// yet. The reference does not block the claim's deletion: blocking needs a
// grant on the claim's finalizers the Role does not hold, and this driver
// deletes the Secret itself before the claim on every path it removes one.
func ownedBy(refs []metav1.OwnerReference, owner *corev1.PersistentVolumeClaim) []metav1.OwnerReference {
	if owner == nil || owner.UID == "" {
		return refs
	}
	for _, ref := range refs {
		if ref.UID == owner.UID {
			return refs
		}
	}
	return append(refs, metav1.OwnerReference{
		APIVersion: "v1", Kind: "PersistentVolumeClaim", Name: owner.Name, UID: owner.UID,
	})
}

// How long a token written into a sandbox's Secret is waited for in its
// running container. An adoption that ends without it is undone, so it waits
// a slow node out. A rotation holds either way and its caller has other
// sandboxes to serve, so it waits for two syncs and no longer.
const (
	adoptionArrival = 10 * time.Second
	rotationArrival = 3 * time.Second
)

// arrivalProgram ends once the file it is given holds what it reads on its
// input. It exits 1 when that takes longer than a kubelet's sync does, and 2
// in an image that has nothing to read or to wait with.
const arrivalProgram = `want=$(cat) || exit 2; turns=0
until [ "$(cat "$0" 2>/dev/null)" = "$want" ]; do
  turns=$((turns+1)); [ "$turns" -lt 20 ] || exit 1
  sleep 0.05 2>/dev/null || sleep 1 || exit 2
done`

// rotateProjected has a running sandbox read the token its Secret was given,
// before the one it replaces is revoked. The Secret holds the token whatever
// happens here, and the kubelet writes it into the file within about a minute
// by itself, so what goes wrong is logged and fails no rotation.
func (d *Driver) rotateProjected(ctx context.Context, id string, token []byte) {
	pod, err := d.getPod(ctx, id)
	if err == nil {
		if pod == nil || !slices.ContainsFunc(pod.Spec.Volumes, func(v corev1.Volume) bool { return v.Name == tokenVolume }) {
			return
		}
		err = d.syncProjection(ctx, id)
	}
	if err == nil && started(pod) && pod.DeletionTimestamp == nil {
		err = d.awaitToken(ctx, id, token, rotationArrival)
	}
	if err != nil {
		slog.WarnContext(ctx, "a running sandbox was not seen to read its new token", "sandbox", id, "error", err)
	}
}

// awaitToken waits until the token's file in the running container holds the
// token its Secret was given. The kubelet writes the file when it syncs the
// Pod, which it does as soon as the Pod changes, so the caller has changed it.
// A sync can still read the Secret as it was, since the kubelet learns of the
// Secret and of the Pod apart, and then another is asked for. The token
// travels on the command's stdin, so the request names none.
func (d *Driver) awaitToken(ctx context.Context, id string, token []byte, limit time.Duration) error {
	if d.stream == nil {
		return fmt.Errorf("%w: this driver was built without a cluster connection", driver.ErrUnsupported)
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	o := execOpts{argv: []string{"sh", "-c", arrivalProgram, driver.TokenPath}, stdin: true}
	for {
		var diagnostic tail
		err := d.stream.stream(ctx, objectName(id), o, bytes.NewReader(token), &diagnostic, &diagnostic)
		if err == nil {
			return nil
		}
		if code, exited := exitCode(err); !exited || code != 1 {
			return fmt.Errorf("waiting for the token: %w: %s", err, strings.TrimSpace(diagnostic.String()))
		}
		if err := d.syncProjection(ctx, id); err != nil {
			return err
		}
	}
}

// syncProjection has the kubelet read the sandbox's Secret again now, by a
// change of the Pod that nothing else reads. By itself it does so about once
// a minute.
func (d *Driver) syncProjection(ctx context.Context, id string) error {
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"annotations": map[string]string{annProjectedAt: d.opts.Now().UTC().Format(stamp)},
	}}, outboundJSON)
	if err != nil {
		return err
	}
	_, err = d.cs.CoreV1().Pods(d.opts.Namespace).Patch(ctx, objectName(id), types.StrategicMergePatchType, patch, metav1.PatchOptions{})
	return mapErr(err, "pod projection patch")
}

// deleteToken removes the sandbox's Secret. A Secret that is already gone is
// the state this asks for.
func (d *Driver) deleteToken(ctx context.Context, id string) error {
	err := d.cs.CoreV1().Secrets(d.opts.Namespace).Delete(ctx, tokenSecretName(id), metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return mapErr(err, "token secret delete")
}
