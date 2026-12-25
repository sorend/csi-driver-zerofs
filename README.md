# ZeroFS CSI Driver

[![Build Status](https://github.com/sorend/csi-driver-zerofs/actions/workflows/build.yaml/badge.svg)](https://github.com/sorend/csi-driver-zerofs/actions/workflows/build.yaml)
[![Latest Release](https://img.shields.io/github/v/release/sorend/csi-driver-zerofs?display_name=tag)](https://github.com/sorend/csi-driver-zerofs/releases/latest)

<p align="center">
  <img src="docs/logo.svg" alt="ZeroFS Logo" width="180"/>
</p>

A Kubernetes CSI driver that provides persistent storage backed by S3-compatible object storage via [ZeroFS](https://github.com/barre/zerofs). Volumes are served over NFS (ReadWriteMany) or 9P (ReadWriteOnce).

## Upgrading from ZeroFS 1.x

**ZeroFS 2.x cannot open 1.x volumes.** The [2.0 release changed the storage format](https://github.com/barre/zerofs/releases/tag/v2.0.0), and there is no in-place migration tool. Leave existing volume servers on 1.x. To migrate, provision a new 2.x PVC backed by a separate S3 prefix, copy the files through the mounted filesystems, and verify the copy before switching workloads. Do not delete the old PVC to trigger a migration; a `Delete` reclaim policy can remove its data.

## Quick Start with RustFS

### 1. Deploy the CSI driver and RustFS

```bash
kubectl apply -f https://github.com/sorend/csi-driver-zerofs/releases/latest/download/install.yaml
kubectl apply -f https://github.com/sorend/csi-driver-zerofs/releases/latest/download/rustfs.yaml
```

`install.yaml` creates the `zerofs-csi` namespace, the CSI controller/node, and a default credentials secret (`minioadmin` / `minioadmin123`).

`rustfs.yaml` deploys [RustFS](https://github.com/rustfs/rustfs), an S3-compatible object store used as the development/test backend. Any other S3-compatible backend works too — set `awsEndpoint` in your StorageClass and matching credentials in the secret accordingly.

### 2. Apply StorageClasses

The example StorageClasses are provided separately. Apply the defaults or use them as a template for your own configuration:

```bash
kubectl apply -f https://github.com/sorend/csi-driver-zerofs/releases/latest/download/storageclasses.yaml
```

This creates two StorageClasses: `zerofs-nfs` (NFS, ReadWriteMany) and `zerofs-ninep` (9P, ReadWriteOnce), both pointing at the RustFS instance deployed above.

Release manifests downloaded from `releases/latest/download` are pinned to the newest tagged CSI driver image when the release is published.

### 3. Create the bucket

```bash
kubectl wait -n zerofs-csi deployment/rustfs --for=condition=Available --timeout=60s
kubectl run s3-init --image=amazon/aws-cli:latest --restart=Never -n zerofs-csi \
  --env=AWS_ACCESS_KEY_ID=minioadmin \
  --env=AWS_SECRET_ACCESS_KEY=minioadmin123 \
  --env=AWS_DEFAULT_REGION=us-east-1 \
  --command -- /bin/sh -c \
  "aws --endpoint-url http://rustfs.zerofs-csi.svc.cluster.local:9000 s3 mb s3://zerofs-data"
kubectl wait pod/s3-init -n zerofs-csi --for=jsonpath='{.status.phase}'=Succeeded --timeout=120s
```

### 3. Use it

Create a PVC using the `zerofs-nfs` StorageClass (NFS, ReadWriteMany):

```yaml
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: my-pvc
spec:
  accessModes: [ReadWriteMany]
  storageClassName: zerofs-nfs
  resources:
    requests:
      storage: 10Gi
```

Or use `zerofs-ninep` for 9P (ReadWriteOnce).

### 9P memory mapping and SQLite WAL

9P mounts default to `cache=mmap` so shared writable memory mappings work.
Without it, Linux's default `cache=none` disables these mappings and SQLite WAL
fails with `disk I/O error` (`SQLITE_IOERR_SHMMAP`), even when ordinary file I/O
and SQLite's rollback journal work.

`cache=mmap` enables a client-side writeback data cache without the loose metadata
caching of `cache=loose`. Use 9P volumes from a single client node; independent
mounts are not a coherent shared cache. Applications must still use `fsync` for
durability. These checks do not establish crash safety under node/server failure.

StorageClass/PV `mountOptions` are passed through CSI mount flags and override
driver defaults (and legacy `volumeAttributes.mountOptions`). An explicit
`cache=none` opts out of mmap support. On an existing installation, upgrading
the node plugin does not change mounts already in use: stop all consumers of
the affected PVC, allow kubelet to unstage it, then restart them. Changing only
a StorageClass does not update existing PVs.

### 9P server addresses and restarts

9P uses TCP to the per-volume ZeroFS Service. The node plugin prefers the
Service's stable `serverIP` over the `podIP` recorded when the volume was
provisioned, because Pod IPs can change even after a node reboot. Existing PVs
with both addresses do not need to be recreated. If only a `server` hostname is
available, the plugin resolves it to IPv4 before mounting; the kernel mount
does not resolve Service DNS names itself. Pod-IP-only legacy volumes remain
supported, but their addresses are not stable across server replacements.

A Service lets **new mounts** reach a replacement server. It does not repair an
already-open 9P TCP session or restore its server-side file handles: a broken
mount may still need all consumers stopped and the volume unstaged/remounted.
Same-node TCP traffic stays on the node; cross-node traffic uses the cluster
network.

### Recover a 9P volume after node loss

The server is initially pinned to the first consumer's node. Kubernetes does
not move it on node loss. Use `relocate-ninep` with the CSI volume handle
(`spec.csi.volumeHandle` on the PV), not the PVC name. This works with existing
Service-backed 9P volumes in both legacy and shared S3 configuration modes.

1. **Fence the source first.** For example, power it off and prevent it from
   restarting. Confirm that the old ZeroFS process cannot write to S3 and that
   no old consumer on any node can resume writes. Stop other consumers and
   keep the source fenced while recovery is in progress. `NotReady`, an empty
   Service, or force-deleting a Pod is **not** fencing; a partitioned node can
   still be running. Do not recover concurrently with deletion of the PVC.
2. From an admin machine, build the binary with `make build` or use a release
   binary with the command. Run it against the affected cluster:

   ```bash
   bin/csi-driver-zerofs relocate-ninep <volume-handle> \
     --context <cluster-context> --namespace zerofs-csi \
     --source-node <fenced-node> --target-node <ready-node> \
     --confirm-source-fenced
   ```

   The caller needs to read Nodes and Services, read/update the Deployment,
   list ReplicaSets and Pods, and delete the fenced server's Pods. The command
   scales down the old server, removes its stuck Pod objects, then repins one
   replica to the target. It does not change the Service, PV, or S3 prefix.
   If interrupted, retry with the **same** source and target after checking
   that fencing still holds. Do not manually scale an interrupted relocation
   back up. Finish any in-progress shared credential rollout before relocating.
3. Wait for the ZeroFS Deployment to become ready, then mount the PVC from a
   fresh consumer on one healthy node. Existing 9P mounts do not reconnect
   transparently. Writes not made durable before the failure may be lost.

## StorageClass Parameters

| Parameter | Description | Default |
|-----------|-------------|---------|
| `storageUrl` | S3 URL, e.g. `s3://zerofs-data` | — |
| `awsSecretName` | Secret with `awsAccessKeyID` / `awsSecretAccessKey` | — |
| `awsEndpoint` | S3 endpoint URL | — |
| `awsAllowHTTP` | Allow non-HTTPS endpoint | `true` |
| `protocol` | `nfs` or `ninep` | `nfs` |
| `encryptionPassword` | Encryption key for data at rest | `default-zerofs-encryption-key` |
| `cacheSizeGB` | Local cache size in GB | `10` |

Credentials must come from a Secret (raw keys in parameters are ignored).

### Shared S3 credentials and per-volume encryption

For an installation that uses one S3 credential pair, enable shared mode by
adding these arguments to the `zerofs-plugin` container in the
`zerofs-csi-controller` Deployment:

```yaml
- --s3-secret-name=zerofs-aws-credentials
- --s3-endpoint=http://rustfs.zerofs-csi.svc.cluster.local:9000
- --s3-region=us-east-1
- --s3-allow-http
```

Use an HTTPS endpoint and omit `--s3-allow-http` for production TLS. The named
Secret must be in the controller namespace and contain `awsAccessKeyID` and
`awsSecretAccessKey`. For example:

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: zerofs-shared
provisioner: zerofs.csi.sorend.github.com
parameters:
  storageUrl: s3://zerofs-data
reclaimPolicy: Delete
volumeBindingMode: Immediate
allowVolumeExpansion: true
mountOptions: [nolock, vers=3, tcp, port=2049, mountport=2049]
```

For 9P, copy the existing 9P StorageClass with a new name, keep its mount
options and `WaitForFirstConsumer` binding, and remove its `aws*` parameters.
Shared mode ignores PVC configuration overrides and rejects
per-class credentials, endpoint, passwords, cache settings, and TOML overlays.
`env.RUST_LOG` remains available.

The controller creates the immutable `zerofs-s3-config-v1` ConfigMap. Each
server mounts it and reads Secret-backed environment variables on startup.
New volumes get independent, immutable `zerofs-key-*` Secrets. Keep the
encryption Secrets backed up with their S3 data, including for retained PVs;
losing the password makes the matching `zerofs.key` unusable. Do not edit the
password Secret to rotate S3 credentials.

**Rotate S3 credentials:** create a new pair with access to the same bucket and
prefixes. Update both keys in the shared Secret in a single API update. The
controller checks access to each volume's wrapped key and replaces the servers
one at a time. A Deployment shows
`zerofs.csi.sorend.github.com/s3-credential-rollout` while being replaced;
`zerofs.csi.sorend.github.com/s3-credential-ready` records the last completed
revision. Inspect controller logs if the rollout stalls. Keep the previous pair
valid until every affected server is ready and workloads can read and write.
Restore the previous pair in the shared Secret if necessary. A separate Pod
restart also reads the current Secret, so publish only a complete pair. Use a
maintenance window: NFS I/O can be interrupted, and 9P consumers must unmount
and remount after their server is replaced. Keep the Secret name stable after
provisioning.

**Existing volumes:** enabling shared mode does not rewrite existing servers.
The simplest migration, and the one that gives existing data a new generated
password, is to provision a new shared-mode PVC and copy the data while keeping
the original intact. For an in-place configuration migration, first verify
that the shared S3 endpoint and credentials can reach the same objects and
that the existing server image and storage format support the template. Stop
all consumers, scale the old server to zero, and wait for its Pod to exit. Save
its current configuration securely for rollback. Copy its **effective
encryption password** into an immutable `zerofs-key-<volume-id>` Secret in the
controller namespace under `encryptionPassword`, with the full volume ID in
the `zerofs.csi.sorend.github.com/volume-id` annotation. For a usual
`pvc-<uuid>` volume, the Secret name is `zerofs-key-pvc-<uuid>`.

While the server is stopped, update the existing Deployment to use the
ConfigMap mount and environment variables described in
[`pkg/zerofs/shared.go`](pkg/zerofs/shared.go). Preserve its selector, node
placement, protocol, effective S3 URL, and Service. Update the Deployment's
`aws-secret-name`, `aws-access-key-id-key`, `aws-secret-access-key-key`,
`aws-endpoint`, `aws-allow-http`, and `aws-region` annotations (under
`zerofs.csi.sorend.github.com/`) to match the shared settings. Set the Deployment
label `zerofs.csi.sorend.github.com/config-mode=shared` and use the `Recreate`
strategy. Start the server and verify a fresh mount and persisted data before
removing the legacy config Secret. If a volume depends on incompatible image,
cache, or TOML settings, leave it in legacy mode or migrate by copying data.

### Config overlays and environment

Parameters with a `zerofs.` prefix are overlaid on the generated `zerofs.toml`
by dotted path, and parameters with an `env.` prefix become environment
variables on the ZeroFS server pod:

```yaml
parameters:
  zerofs.aws.disable_bulk_delete: "true"   # [aws] disable_bulk_delete = "true"
  zerofs.lsm.max_concurrent_compactions: "4" # [lsm] max_concurrent_compactions = 4
  env.RUST_LOG: "warn"                     # RUST_LOG=warn
```

- Overlays can add new keys or tables and replace generated ones.
- Integer and float values become TOML numbers; everything else, including
  `true`/`false`, is a string. Keys the generated config already defines as
  strings (such as `aws.allow_http`) stay strings.
- Malformed keys are rejected with `InvalidArgument` when the volume is created.
- Overlays and env vars apply when a volume is provisioned; changing a
  StorageClass does not update existing volumes.

## Monitoring

Newly provisioned ZeroFS volume servers expose native Prometheus metrics at
`/metrics` on port `9091`, through both the Pod and its internal ClusterIP Service.
See [Monitoring](docs/monitoring.md) for scrape configuration, existing-volume
upgrade considerations, and the metrics available from the CSI driver and sidecars.

## Testing

```bash
make test         # unit tests
make sanity-test  # csi-sanity suite against the driver in a kind cluster
make e2e-test     # Kubernetes external storage e2e suite in a kind cluster
make integration-test # PVC lifecycle suite in a prepared kind-zerofs-integration cluster
make ninep-relocation-test # opt-in destructive regression in that throwaway cluster
```

`make sanity-test` creates a throwaway kind cluster, deploys the driver with a
RustFS backend and runs the [csi-sanity](https://github.com/kubernetes-csi/csi-test)
suite against it. See [test/sanity/README.md](test/sanity/README.md) for details.

`make e2e-test` runs the upstream Kubernetes external storage e2e suite
(`test/e2e/storage/external`) against the driver. It needs several nodes to
exercise the multi-node tests, so it uses a dedicated three-worker kind
config. See [test/e2e/README.md](test/e2e/README.md) for details.

`make integration-test` uses the setup described in
[`test/integration-test.bats`](test/integration-test.bats). Its 9P regression
stops and fully unstages the consumer, replaces the server with a different Pod
IP, and verifies a fresh mount, persisted data and new writes without editing
the original PV's stale `podIP`.

For `make ninep-relocation-test`, prepare `kind-zerofs-integration` as in
[`test/integration-test.bats`](test/integration-test.bats), but create it with
`test/e2e/kind-config.yaml` for multiple workers. Keep the CSI controller and
RustFS off `zerofs-integration-worker`, which the test stops to fence the source.
The host kernel must support 9P over TCP. Never run this test in a cluster you
need to keep running.

To check an existing **test pod** with Python 3 and a volume mounted at `/data`:

```bash
make ninep-io-test NINEP_TEST_NAMESPACE=my-tests NINEP_TEST_POD=my-test-pod
```

Override `NINEP_TEST_PATH` for another mount path. The probe checks file I/O,
shared writable mmap, and concurrent SQLite WAL/rollback-journal transactions
with full synchronization, integrity checks and payload verification. It uses
and removes its own temporary directory; it does not restart workloads or
modify the CSI installation.

## Uninstall

```bash
kubectl delete -f https://github.com/sorend/csi-driver-zerofs/releases/latest/download/storageclasses.yaml
kubectl delete -f https://github.com/sorend/csi-driver-zerofs/releases/latest/download/install.yaml
```

## Releases

Tagged releases are published to GHCR with GoReleaser. Pushing a `v*` tag publishes the multi-arch image to `ghcr.io/sorend/csi-driver-zerofs:<tag>`, updates `ghcr.io/sorend/csi-driver-zerofs:latest`, and attaches version-pinned Kubernetes manifests (`install.yaml`, `storageclasses.yaml`, `examples.yaml`, and `rustfs.yaml`) to the GitHub release.

## License

Apache License 2.0
