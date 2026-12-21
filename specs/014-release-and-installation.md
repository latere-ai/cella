---
title: "Release and installation: images, binaries, attestations, the deploy manifests, cellad check, upgrades"
status: in-progress
track: core
depends_on:
  - specs/.archive/002-repository-scaffold.md
  - specs/012-test-stubs-and-tiers.md
  - specs/015-conformance-suite.md
affects: [.github/workflows/release.yml, .github/workflows/verify.yml, Dockerfile.ci, deploy/, tools/release/, docs/install.md, docs/upgrades/, cmd/cellad/]
effort: medium
created: 2026-09-12
updated: 2026-11-05
author: changkun
---

# Release and installation

## Overview

A `v*` tag is a release: two binaries for four platforms, three images,
checksums, signatures, bills of materials, provenance, a deploy
archive, and a GitHub release whose notes are the CHANGELOG section for
that version. Installation is one document that `verify.yml` walks on
every push, so it is never stale. `cellad check` tells an operator
whether an installation meets the requirements before the first
manifest.

## Current state

The pipeline first ran on v0.2.0 ([[048-release-and-check]],
[[049-stubs-and-tiers]]) and has run on every `v*` tag since. It holds
back a release whose checks fail: v0.2.0, v0.6.0 and v0.7.0 were tagged
and not published, and v0.2.1, v0.6.1 and v0.7.1 carry their notes'
changes. A release cited below is the CHANGELOG section that describes
the change.

Built:

- `release.yml` on a `v*` tag: the tag's commit must have passed
  verify; the eight archives and `checksums.txt`; `cellad` pushed by
  digest, signed, with SBOM and provenance attestations; the kind stack
  from the candidate running the conformance suite; then the release,
  whose notes are the CHANGELOG section; then `install-release` and
  `release-verify` from clean runners ([[048-release-and-check]],
  v0.2.0). `cella-display` joined it, built and signed the same way
  ([[064-k8s-display]], v0.4.0). Through v0.22.5, `cella-stubs` was
  pushed under the tag for amd64, neither signed nor attested, because
  nothing an operator deploys names it.
- From the release after v0.22.5, the build, publish and verify steps are
  latere-ai/ci's shared stages, `image-build.yml`, `image-publish.yml`
  and `release-verify.yml`, with `conformance` and `install-release`
  cella's own jobs between and after them. The signatures name those
  stages, run for this repository. `cella-stubs` is the build stage's
  third image, so it is signed and attested like the other two and tagged
  only in publish. `checksums.txt` covers every attached file. The module
  graph's bill of materials is no longer attached, because the build
  stage writes a bill of materials per image and none over the source
  tree. The comparison of the image's `cellad` with the archive's moved
  from `release-verify` into `install-release`, because the shared verify
  stage does not make it.
- `deploy/`, its base with the Pod security fields, the disruption
  budget, the network policy and the PrometheusRule, the bootstrap and
  the examples; `cellad check`; and `docs/install.md`, walked against a
  kind cluster with `cella-stubs` by the `install` job on every push
  ([[048-release-and-check]], [[049-stubs-and-tiers]], v0.2.0).
- The refusal of a tag without a CHANGELOG section, at pre-push and in
  the pipeline.
- More than one replica: `docs/kubernetes.md` names what a Deployment
  changes to roll with no gap ([[076-rolling-replicas]], v0.9.0).

Open:

- `docs/upgrades/` does not exist: an upgrade's steps are in its
  CHANGELOG section. The rollback walk, `TestUpgradeDocRollback`, and
  the restore walk over the schema guard, `TestRestoreSchemaGuard`, are
  not written.
- The release notes name no image digest; they are the CHANGELOG
  section alone.

## Design

### Artifacts

| Artifact | Name |
|---|---|
| binaries | `cellad_<tag>_<os>_<arch>.tar.gz`, `cella_<tag>_<os>_<arch>.tar.gz` for linux and darwin, amd64 and arm64, plus `checksums.txt` |
| images | `ghcr.io/<owner>/cellad:<tag>`, `ghcr.io/<owner>/cella-stubs:<tag>`, `ghcr.io/<owner>/cella-display:<tag>` (the desktop of [[023-computer-use-operations]]: an X server, a window manager, the capture tool), `cellad` and `cella-display` for amd64 and arm64 and `cella-stubs` for amd64, digest-pinned in the release notes |
| attestations | cosign signatures over the images and the checksums; per-image SBOM and build-provenance attestations (`actions/attest-sbom`, `actions/attest-build-provenance`); an SPDX SBOM per image, so `gh attestation verify oci://<image> --repo <owner>/<repo>` answers for an image before it runs |
| deploy archive | `deploy-<tag>.tar.gz`, the kustomize base and examples with the image references rewritten to the release |

The image namespace derives from the repository owner running the
workflow, overridable by the build-time variable `RELEASE_IMAGE_NAMESPACE`
(not a `CELLA_*` runtime setting, so it is absent from
[[002-repository-scaffold]]'s table), so a fork's tag publishes under the
fork's namespace; a test refuses a fixed `latere-ai` anywhere in the
workflow or the archive.

### Pipeline

`release.yml` runs on `v*`:

```mermaid
flowchart LR
  build[build: archives, images, signatures, attestations, deploy archive]
  conformance[conformance: kind stack from the published images runs the suite]
  deploy[deploy: Latere's installation, only where CELLA_RELEASE_DEPLOY is set]
  publish[publish: the GitHub release]
  install_release[install-release: docs/install.md against a bare kind cluster]
  release_verify[release-verify: the shared stage verifies sums, signatures, attestations from a clean runner]
  build --> conformance --> deploy --> publish --> install_release --> release_verify
```

build produces the archives, images, signatures, attestations, and the
deploy archive; conformance brings up the kind stack of
[[012-test-stubs-and-tiers]] from the published images and runs
[[015-conformance-suite]]; publish cuts the GitHub release; install-release
walks `docs/install.md` against a bare kind cluster using the published
artifacts, after comparing each platform's `cellad` in the published image
with the archive's byte for byte; release-verify, on a clean runner,
downloads the assets, verifies the checksum signature with
`cosign verify-blob`, the image signatures with `cosign verify`, and each
image's attestations with `gh attestation verify`. build, deploy, publish and
release-verify are latere-ai/ci's shared stages. A deploy to an
operator's own cluster is not part of the public pipeline; the archive is
the hand-off. The one exception is Latere's own installation: a `deploy` job
between conformance and publish applies `deploy/prod` through
`image-deploy.yml` with cellad and cella-display pinned by digest, waits for the `cellad` and
`cellad-egress` Deployments, and runs `tools/smoke/release.sh` against
`https://api.latere.ai/v1/environments`. It runs only while the repository
variable `CELLA_RELEASE_DEPLOY` is set, as the identity the operator-applied
`deploy/prod-bootstrap/rollout-identity.yaml` creates, and publish and every
job after it run whether it ran or was skipped. A failed deploy stops the
release before anything is tagged. `deploy/prod` and `deploy/prod-bootstrap`
are not in the archive.

The every-push install walk is the `kind-stack` suite of `.lateregate.yaml`
(`tools/kind/e2e.sh`, run by the shared gate's `lateregate e2e`), not a job in
`release.yml`: no tag exists at push time, so it renders the
`deploy/examples/kind` overlay with the image references overridden to
the branch's development image built earlier in the same run. On a tag,
`install-release` supersedes it against the published artifacts.

`Dockerfile.ci` copies the binary the pipeline built; its runtime stage
is byte-identical to `Dockerfile`'s between the markers, checked by a
test.

### Deploy manifests

`deploy/base` pins no namespace, so an overlay sets it: a Deployment, a
Service, a ServiceAccount with a Role and a RoleBinding limited to the
driver's own verb table, which is `get`, `list`, `create`, `delete` and
`patch` on Pods and PVCs, `create` and `get` on `pods/exec` (the exec's
WebSocket is a `GET`, its SPDY fallback a `POST`, [[063-k8s-attach]]),
`get` on `pods/log`, `get` and `create` on `pods/portforward` (dial and
the port proxy, [[060-dial-and-port-proxy]]), `create`, `get`, `update`
and `delete` on Secrets, `create` and `delete` on Services and
NetworkPolicies, and the two the driver starts without, `patch` on
`pods/resize` and `get` on the metrics API's `pods`
([[078-self-sizing-sandboxes]]), in the namespace the overlay set and the Deployment
reads from the downward API, a NetworkPolicy for `cellad` itself, and a
PodDisruptionBudget of `maxUnavailable: 1`, since `minAvailable: 1` over
one replica refuses every node drain. The Deployment runs one replica
with the `Recreate` strategy, because without a database desired state
is on the Pod's own disk, where two processes must never meet. With
`CELLA_DB_URL` an overlay may run a rolling set, one writer and
standbys that forward to it, under `RollingUpdate`, and sizes
`CELLA_DB_MAX_CONNS` so `(replicas + maxSurge)` replicas fit the
database's connection ceiling ([[010-state]], [[076-rolling-replicas]]);
`docs/kubernetes.md` names what the overlay changes. cellad's own Pod
carries a securityContext distinct from the sandbox baseline of
[[013-security-and-threat-model]]: `runAsNonRoot`, every capability
dropped, `seccomp: RuntimeDefault`, no privilege
escalation, and a read-only root filesystem with `CELLA_DATA_DIR`
writable. Unlike a sandbox Pod it mounts its ServiceAccount token, which
is how it reaches the API server with the Role's grants under
[[002-repository-scaffold]]'s in-cluster default. Beside the
kustomization but outside it, `prometheusrule.yaml` carries the alerts of
[[017-observability]] for a cluster that has the operator's CRD.
`deploy/bootstrap`: the Namespace and Secret templates for
`CELLA_TOKEN_KEY`, `CELLA_SECRET_KEY` and the webhook secrets, applied by
hand once. The Deployment and the check Job read `CELLA_SECRET_KEY` as a
required key of `cellad-db`, beside the signing key: once the store holds
anything sealed under it, a process without it cannot serve, so a Secret
that lost it keeps the Pod from starting, and the install document mints
one where the Secret is absent. `CELLA_DB_URL` in the same Secret stays
optional.
`deploy/examples/kind`, `deploy/examples/generic`: overlays an operator
starts from. Every overlay renders in CI.

`deploy/prod` is Latere's production target, the one tree a release applies,
and `deploy/prod-bootstrap` is its operator-applied half: the workloads
namespace, the cluster-scoped objects, the policies that select other
services' Pods, and the rollout identity of the `deploy` job. The identity is
a Role in `latere` over the kinds `deploy/prod` renders, and a test holds the
two to each other.

### cellad check

Reads the whole configuration and prints one line per requirement.
Mandatory in every configuration: issuer discovery reachable, token key
parses, the authorizer denies the reserved probe id ([[006-identity]]) so
an allow fails the line as an endpoint that does not read the request,
backend reachable with the permissions the Role grants, and the data
directory writable.

Two corrections, made when slice 048 built the command. The probe id is
the shared contract's `authz.ProbeID` and not the Cella-shaped string
this spec first named, as [[006-identity]] records. The backend line is
the driver's own `Preflight` and not a dry run of four creates:
`Preflight` runs one `SelfSubjectAccessReview` per entry of the driver's
verb table, which is the list the Role is written from, and it writes
nothing. The driver of [[036-k8s-driver]] writes one Secret per
sandbox, which holds the workload token, the trust file, and the
environment's values and gateway credential the claim's record leaves
out ([[004-runtime-contract]]), and never a mounted secret's value, which
stays sealed in the store under `CELLA_SECRET_KEY`, and a
NetworkPolicy per sandbox and per mesh beside a mesh's headless Service
([[018-egress-and-secrets]], [[022-mesh-and-spawn]]), so the table and
the Role carry those verbs too. The
authorizer probe holds even under the built-in owner policy, which denies
the probe too ([[006-identity]]). Each optional dependency is checked
only when its configuration is set and reported as not configured
otherwise: admission is named and not probed when `CELLA_ADMISSION_URL`
is set, since no manifest is one every endpoint refuses, the sink answers
a probe when `CELLA_EVENTS_URL` is set, and Postgres is reachable and at
the binary's schema when `CELLA_DB_URL` is set. Exit 1 on any failure.
The install document ends with it.

### cellad rotate and cellad unseal

Two runs against the database's direct `CELLA_DB_URL`, each with every
replica of `cellad serve` stopped, since a replica holds the key it
started with and seals what it writes. Each takes the writer lease for
its run and refuses while a replica holds it, and prints counts and
versions and never a value.

`cellad rotate` moves every data key the database holds wrapped, each
secret value's and each sealed sandbox row's, from `CELLA_SECRET_KEY` to
`CELLA_SECRET_KEY_NEXT` in one transaction, reading no value; a row
written meanwhile fails it whole. The replicas then start with the new
key as `CELLA_SECRET_KEY`.

`cellad unseal` is the rollback across the release that seals sandbox
credentials in the database. The steps are: stop every replica of this
release, since its writer seals each row again at its next write and all
of them when it takes over; run `cellad unseal` from this release with
the key the rows are sealed under, which puts every sandbox's
environment values and gateway credential back in its row and migrates
the schema down to version 6; deploy the earlier release, which starts
on that schema. A second run finds the schema below the sealed columns
and does nothing.

### Versioning

Semantic versions. Before `v1.0.0` a minor may change the schema or
the exported packages with a CHANGELOG entry; from `v1.0.0` the
manifest contract's rules ([[003-manifest-contract]]) and the
packages' promises ([[001-architecture]]) bind. `docs/upgrades/` says
what to verify, how to roll back, and that a downgrade across a schema
migration is refused.

### Backups

State lives only in Postgres when `CELLA_DB_URL` is set; without it,
desired state is one process's file snapshot under `CELLA_DATA_DIR`
([[026-direct-control-plane]]) and the event journal is in memory. When
it is set, a backup is a `pg_dump` of the tables [[010-state]] owns
(`objects`, `observed`, `secret_values`, `revocations`, `ledger`,
`events`, `operations`, `workers`, `leases`, `environment_keys`) and of
`schema_migrations`, which the guard below reads;
`secret_values` is ciphertext under `CELLA_SECRET_KEY`
([[018-egress-and-secrets]]), and so are the environment values and the
gateway credential of every sandbox row in `objects` once that key is
set ([[010-state]]), so a dump is safe only while that key is
held apart. A restore runs against a binary at or above the dumped
schema: a binary below it refuses to start, naming both versions, by the
same `schema_migrations` guard that refuses a downgrade
([[010-state]]). A downgrade below migration 7 is `cellad unseal`
above; the down migration alone refuses while any sandbox row holds
sealed values, which no earlier release reads.

## Not in this spec

The tiers themselves ([[012-test-stubs-and-tiers]]); the suite the
conformance job runs ([[015-conformance-suite]]).

Slice 048 ([[048-release-and-check]]) built this spec against
the tree of 2026-09-20, and its Outcome records which jobs run for real
and which wait on [[012-test-stubs-and-tiers]] and
[[015-conformance-suite]]. Both have since arrived: the conformance job
brings the kind stack up from the published images and runs the suite over
it, and nothing in the pipeline is a placeholder any more
([[052-conformance-suite]]).

## Acceptance criteria

| Criterion | Test that proves it | State |
|---|---|---|
| Every artifact in the table is attached to the release of a tag | the `release-verify` job | built for the two binaries of [[001-architecture]]: `tools/release/build.sh` writes the four `cellad_*` and the four `cella_*` archives from one checkout, `release-verify` checks that every attached file is in the signed `checksums.txt` and matches it, and `install-release` runs `./cella version` from the published archive ([[050-cella-command]]). The stubs image is the build stage's third image, for amd64 alone, `TestTheReleaseRunsTheStubsAndTheStack`. The display image is built for amd64 and arm64 and pushed by digest, signed, given an attested bill of materials and provenance, tagged only in publish, its bill of materials attached, and verified by tag in `release-verify`, `TestReleasePublishesTheDisplayImage` ([[064-k8s-display]]); every release from v0.4.0 carries its bill of materials. The module graph's bill of materials is no longer attached |
| A release deploys Latere's installation when `CELLA_RELEASE_DEPLOY` is set, after conformance, and publish runs either way | `TestTheDeployJobIsGatedAndCallsTheDeployStage`, `TestTheDeployWaitsForEveryJobThatProvesTheImage`, `TestEveryJobAfterTheDeployToleratesASkippedDeploy`, `TestProdTakesTheDigestsTheDeployPins`, `TestProdAppliedWithNoDigestsRunsTheStampedTag`, `TestTheRolloutIdentityCoversExactlyWhatProdApplies` | built; the variable and the `CELLA_KUBECONFIG` secret are set by an operator, per `deploy/prod-bootstrap/README.md` |
| The workflow and the archive fix no image namespace | `TestReleasePublishesUnderTheOwnersNamespace` | passing |
| `Dockerfile` and `Dockerfile.ci` share the runtime stage byte for byte | `TestRuntimeStagesMatch` | passing |
| Every overlay renders and the base carries every Pod security field | `TestOverlaysRender`, `TestBaseIsConfined` | passing |
| `docs/install.md` walks green against a bare kind cluster on every push | the `install` job | passing: slice 049 built the stub issuer, so the job creates one cluster, applies `deploy/examples/kind-stubs`, walks the document and then runs the kind tier against the same cluster. `install-release` walks the published artifacts and the published images on every tag, with no repository variable in the way |
| `cellad check` fails on each mandatory requirement removed one at a time and reports each optional dependency as not configured when its variable is unset | `TestCheckNamesEachFailure`, `TestEveryOptionalLineNamesItsVariableWhenUnset` | passing |
| A backup restores into a binary at or above the dumped schema and a lower binary refuses to start | `TestRestoreSchemaGuard` against [[010-state]]'s guard | open: the guard is built, and `cellad check` reports the schema against the binary's; the restore walk waits on `docs/upgrades/` |
| `docs/upgrades/` rollback steps walk green and a downgrade across a migration is refused | `TestUpgradeDocRollback` | open: `docs/upgrades/` does not exist and an upgrade's steps are in its CHANGELOG section, so there are no rollback steps to walk; the refusal of a binary below the database's schema is built at the store, `TestSchemaGuards` ([[010-state]]) |
| A tag without a CHANGELOG section is refused at pre-push and in the pipeline | the gate's `release` command | passing; `build` reads the section before it compiles and `publish` writes it as the body |
| `cellad unseal` takes a database this release sealed back to the schema of the release before it, with every row decoding as that release decodes it and every value in its row, does nothing a second time, and is refused without the key, under another key, and while a replica holds the writer lease; `cellad rotate` moves every data key to the next key in one transaction, after which the old key is refused at start, and fails whole where a row is written meanwhile; the Deployment and the check Job require the key | `TestUnsealTakesTheDatabaseBack`, `TestUnsealReadsTheSchemaFirst`, `TestAMaintenanceRunWaitsForNoWriter`, `TestRotateMovesTheKey`, `TestARotationThatRacesAWriteRotatesNothing`, `TestRotateThenUnsealADatabase`, `TestMaintenanceRefusesItsConfiguration`, `TestLoadMaintenance`, `TestOpenRefusesAKeyThatDoesNotOpenTheRows` | passing |
