# Managed HA on Rhiza v0.29.0

This guide deploys Yeoul through the Rhiza v1alpha2 managed reference host. It
does not change the local single-writer `yeould` deployment in
`deploy/kubernetes/`. The managed path uses an operator-created `RhizaCluster`,
three voters, per-Pod `emptyDir`, and a shared object store with `before-ack`
durability.

The source contract is Rhiza tag `v0.29.0`, annotated tag object
`246f4b0bad06fd75a6c4b186c5d352623ca29cf1`, commit
`274ae38ef8dc1ad30401eb29dd2344a1e7d783d3`. The published operator/init image
index resolves to:

```text
ghcr.io/mrchypark/rhiza-operator@sha256:96d057ce7d2d7ccfa7dc7b657453f8f39ae1e52b85860feb82f8f6cab346191a
```

Pull the image by that digest. Do not substitute a digest copied from a
different release or an unversioned `latest` tag.

## Prerequisites

- A Kubernetes cluster with the Rhiza v1alpha2 CRD and the v0.29.0 operator
  installed (in the same namespace or watching selected namespaces).
- The operator-created ServiceAccount `rhiza-managed-host` in that namespace.
- A Yeoul HA image containing `/usr/local/bin/rhiza-ha-init` and the Yeoul HTTP
  service. Every voter runs the same managed backend and replacement loop.
- A shared S3, GCS, or Azure object store that is independent of the voter
  failure domains. Use a disposable prefix for tests.
- A dedicated namespace for one managed cluster. The upstream operator labels
  generated Pods with the CR UID and generation, but the UID does not exist when
  static Services and PDBs are authored.

The three image roles are independent:

| Role | Configured by | Purpose |
| --- | --- | --- |
| Rhiza operator | Your upstream operator installation | Runs the controller and creates the managed Deployment. |
| Profile `InitImage` | Private runtime profile / Secret | Runs `prepare-identity` and `await-bootstrap-plan` in the generated Pods. |
| Yeoul workload image | `images` in the base or concrete overlay | Provides `/usr/local/bin/rhiza-ha-init` and the Yeoul HTTP service in the main container. |

The operator image and profile `InitImage` can use the same upstream digest by
default, but changing one does not change the other. The checked-in manifests do
not install the upstream operator or CRD.

## Private profile

Create the runtime profile outside the repository and replace every placeholder
with the target environment's values. For the S3 shape, `objstore_endpoint` is
`host[:port]`, not a URL. GCS and Azure profiles use their provider-specific
fields rather than the S3 credential fields.

```json
{
  "ApplicationProtocol": "rhiza-managed-request-graph-append-only/v1",
  "InitImage": "ghcr.io/mrchypark/rhiza-operator@sha256:96d057ce7d2d7ccfa7dc7b657453f8f39ae1e52b85860feb82f8f6cab346191a",
  "PeerPort": 9000,
  "EvidenceFormat": "rhiza-managed-request-graph-append-only/v1",
  "ProfileSecretName": "yeoul-runtime",
  "Storage": {
    "enable_reconfiguration": true,
    "admin_token": "REPLACE_WITH_PRIVATE_RANDOM_ADMIN_TOKEN",
    "objstore_provider": "s3",
    "objstore_endpoint": "REPLACE_WITH_OBJECT_STORE_HOST_AND_PORT",
    "objstore_bucket": "REPLACE_WITH_EXISTING_BUCKET",
    "objstore_prefix": "REPLACE_WITH_DEDICATED_PREFIX",
    "objstore_region": "REPLACE_WITH_REGION",
    "objstore_access_key": "REPLACE_WITH_ACCESS_KEY",
    "objstore_secret_key": "REPLACE_WITH_SECRET_KEY",
    "objstore_durability": "before-ack"
  }
}
```

`ProfileSecretName` must exactly match the Secret name. Mount the file as
`runtime.json`, the key expected by the operator and managed host:

```sh
namespace=yeoul-ha-example
profile=/absolute/path/to/private/runtime.json

kubectl create namespace "$namespace"
kubectl -n "$namespace" create secret generic yeoul-runtime \
  --from-file=runtime.json="$profile"
```

Never commit the profile or its Secret. The Yeoul bearer token is
`Storage.admin_token`; the same value authenticates `/readyz` and Yeoul HTTP
API requests. The profile is mounted read-only at
`/etc/rhiza/managed/runtime.json`.

## Deploy

The base is intentionally namespace-free. Apply the example child overlay, or
copy it to an environment-specific overlay and set the target `namespace` and
HA `images` entry. `RhizaCluster/yeoul` binds to the same-namespace Secret
`yeoul-runtime` via `spec.runtimeProfileRef`.

Set the Yeoul workload image in the same overlay's `images` entry. The example
uses a placeholder that must be replaced with the pushed HA image digest before
production use.

```sh
kubectl kustomize deploy/kubernetes/ha >/tmp/yeoul-ha.yaml
kubectl apply --validate=strict -k deploy/kubernetes/ha/overlays/example
```

Render the aggregate base only for inspection. Do not apply the namespace-free
base directly; use a concrete overlay that sets the target `namespace` and
HA image digest.

The resources are:

- `RhizaCluster/yeoul`: graph append-only protocol, `voterCount: 3`,
  `replicas: 3`, reconfiguration enabled through the private profile,
  `before-ack` object-store durability, `automaticRecovery: OFF`, and
  `deletionPolicy: Orphan`.
- `Service/yeoul`: client traffic on port 80 to managed-host port 8080.
- `Service/yeoul-peer`: optional headless peer discovery on port 9000. Direct
  Pod-to-Pod connectivity is still required.
- `PodDisruptionBudget/yeoul-voters`: keeps at least two generation-zero voters.

The client, peer, and PDB selectors use `rhiza.mrchypark.dev/generation: "0"`
because the `RhizaCluster` `v1alpha2` CRD forbids `podTemplate.metadata`
overrides. Run one managed cluster per namespace. If clusters must share a
namespace, replace those selectors after creation with the live
`rhiza.mrchypark.dev/cluster-uid` value.

## Runtime behavior

- Each voter opens the managed backend and waits until `backend.Ready(ctx)`
  succeeds (including learner catch-up on replacement Pods) before opening
  `yeoul.Engine` and serving `/readyz` (`204`).
- Every Ready voter serves Yeoul HTTP directly (Multi-Active) without a separate
  application leader Lease or reverse proxy. Reads and writes operate directly
  against Rhiza `YeoulRecord` rows without Pod-local full-state mirroring, and
  concurrent mutations to the same record coordinate via per-record optimistic
  CAS (`YeoulRecord.version` + `YeoulCommit`) on Rhiza quorum.
- Three voters tolerate one voter loss for writes and linearizable reads. Two
  losses leave quorum unavailable; writes and linearizable reads fail closed.
- A replaced Pod gets a new identity and is admitted with certified ADD-first
  repair. Pod deletion is not proof of process termination or storage
  completion.

Per-Pod `/var/lib/rhiza` is disposable `emptyDir`, not durable authority. HA
object data is append-only and has no online delete GC in this release. Whole-
cluster disaster recovery, arbitrary partition fencing, and automatic generation
recovery are not supplied by Rhiza v0.29.0. Because Rhiza v0.29.0 includes the
`latticedb-go` `v0.17.0` Graph catalog format change introduced in `v0.28.0`,
mixed-version HA and rolling upgrades from earlier releases are unsupported.

## Verification

Render and check the manifest contract without a cluster:

```sh
./scripts/ci/test-rhiza-managed-ha.sh
```

An opt-in Kiri lab applies only to a pre-provisioned dedicated namespace whose
name starts with `yeoul-ha-lab-`. The namespace must already contain the CRD,
operator Deployment, and `rhiza-managed-host` ServiceAccount. The script creates
the profile Secret and managed resources from placeholders, waits for three
Ready Pods, runs `check-ready` in every voter, and removes the resources it
created. The namespace and operator remain. Use a disposable object-store prefix
because append-only HA data is not deleted by this cleanup.

```sh
YEOUL_HA_KIRI_LAB=1 \
YEOUL_HA_KIRI_NAMESPACE=yeoul-ha-lab-manual \
YEOUL_HA_PROFILE=/absolute/path/to/private/runtime.json \
YEOUL_HA_IMAGE=ghcr.io/example/yeoul@sha256:REPLACE_WITH_HA_IMAGE_DIGEST \
./scripts/ci/test-rhiza-managed-ha.sh
```

After deployment, verify the CR UID, bootstrap plan, generated Deployment, and
three ready Pods. Check that each voter's authenticated `/readyz` is `204`, then
send an authenticated linearizable read through `Service/yeoul`. A readiness
probe or a running operator alone is not proof of current quorum.

## Upstream references

- [Operator managed installation](https://github.com/mrchypark/rhiza/blob/274ae38ef8dc1ad30401eb29dd2344a1e7d783d3/deploy/operator-managed/README.md)
- [Managed Pod/init contract](https://github.com/mrchypark/rhiza/blob/274ae38ef8dc1ad30401eb29dd2344a1e7d783d3/pkg/operator/bootstrap_members_v1alpha2.go)
- [Managed graph profile](https://github.com/mrchypark/rhiza/blob/234602aeb1783f11f1e878a5e1a4793ff7a473d6/docs/managed-graph-ha.md)
- [Quorum and membership](https://github.com/mrchypark/rhiza/blob/234602aeb1783f11f1e878a5e1a4793ff7a473d6/docs/quorum-membership.md)
