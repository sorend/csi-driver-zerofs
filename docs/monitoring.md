# Monitoring

## ZeroFS metrics

For newly provisioned NFS and 9P volumes, the CSI driver enables ZeroFS's native
Prometheus endpoint with this configuration:

```toml
[prometheus]
addresses = ["0.0.0.0:9091"]
```

Both the ZeroFS container and its per-volume ClusterIP Service expose a port named
`metrics` on TCP `9091`. Inside the cluster, scrape:

```text
http://<volume-service>.zerofs-csi.svc.cluster.local:9091/metrics
```

Use the actual CSI namespace if it is not `zerofs-csi`. Each volume has its own
server and endpoint; scraping the CSI controller does not collect these metrics.
The endpoint is unauthenticated HTTP. Do not publish it through an Ingress or
LoadBalancer; restrict Pod access with NetworkPolicy where appropriate.

To inspect one endpoint locally, replace `<volume-service>` with the Service name
(usually `zerofs-<volume-id>`), then run:

```sh
kubectl -n zerofs-csi port-forward service/<volume-service> 9091:metrics
```

In another terminal:

```sh
curl --fail http://127.0.0.1:9091/metrics
```

### Prometheus Operator

The following optional `ServiceMonitor` discovers all per-volume ZeroFS Services
and preserves their volume ID and protocol as metric labels. Prometheus Operator
and its CRDs must already be installed; the driver does not install them.

```yaml
apiVersion: monitoring.coreos.com/v1
kind: ServiceMonitor
metadata:
  name: zerofs-servers
  namespace: zerofs-csi
spec:
  namespaceSelector:
    matchNames:
      - zerofs-csi
  selector:
    matchLabels:
      app.kubernetes.io/name: zerofs-server
      app.kubernetes.io/component: server
  endpoints:
    - port: metrics
      path: /metrics
      interval: 15s
      relabelings:
        - sourceLabels:
            - __meta_kubernetes_service_label_zerofs_csi_sorend_github_com_volume_id
          targetLabel: volume_id
        - sourceLabels:
            - __meta_kubernetes_service_label_zerofs_csi_sorend_github_com_protocol
          targetLabel: protocol
```

Add any metadata labels required by your Prometheus resource's
`serviceMonitorSelector`, and ensure its `serviceMonitorNamespaceSelector` includes
the monitor's namespace. Prometheus also needs discovery permissions and network
access to the ZeroFS Pods. The `volume_id` label is the driver's Kubernetes-safe
volume ID, not the PVC name.

### Plain Prometheus

Without Prometheus Operator, each per-volume Service can be a scrape target:

```yaml
scrape_configs:
  - job_name: zerofs
    scrape_interval: 15s
    metrics_path: /metrics
    static_configs:
      - targets:
          - zerofs-pvc-12345.zerofs-csi.svc.cluster.local:9091
        labels:
          volume_id: pvc-12345
          protocol: nfs
```

Replace the example with real Services. Static targets must be updated as volumes
are created and deleted; Kubernetes service discovery can automate this instead.

### Available metrics

ZeroFS collects metric values every 5 seconds; a 15-second scrape interval is
appropriate. Counters reset when the server restarts, so use `rate()` or
`increase()` rather than subtracting counter values directly.

| Area | Example metrics |
|------|-----------------|
| I/O operations | `zerofs_read_operations_total`, `zerofs_write_operations_total` |
| I/O bytes | `zerofs_bytes_read_total`, `zerofs_bytes_written_total` |
| Filesystem usage | `zerofs_used_bytes`, `zerofs_used_inodes` |
| File activity | `zerofs_files_created_total`, `zerofs_files_deleted_total` |
| Segment footprint | `zerofs_segment_live_bytes`, `zerofs_segment_reclaimable_bytes`, `zerofs_segment_dead_ratio` |
| Reclamation | `zerofs_segment_reclaim_active_repacks`, `zerofs_segment_reclaim_cycles_total` |
| Memory | `zerofs_jemalloc_allocated_bytes`, `zerofs_jemalloc_resident_bytes` |
| Metadata LSM | `lsm_compactor_bytes_compacted`, `lsm_compactor_running_compactions` |

For example, write throughput in bytes/sec is:

```promql
rate(zerofs_bytes_written_total[5m])
```

These are ZeroFS filesystem and internal-engine metrics, not measurements of
application latency or physical S3 bucket usage. See the
[upstream v2.3.7 metrics reference](https://github.com/Barre/ZeroFS/blob/v2.3.7/documentation/src/app/prometheus/page.mdx)
for the full list and metric semantics.

### Existing volumes

Upgrading the CSI controller does **not** retrofit existing volume servers. The
driver does not automatically reconcile their configuration, Deployments, or
Services, and restarting a Pod alone does not enable metrics.

For an existing volume, use a planned maintenance window to:

1. Confirm its ZeroFS image supports `[prometheus]` (the current default is 2.3.7).
   Do not upgrade a 1.x volume to 2.x just to obtain metrics: the storage formats
   are incompatible.
2. Stop consumers and allow the volume to unstage before replacing the server,
   especially for 9P, whose established sessions do not survive server replacement.
   Scale the per-volume server Deployment to zero and wait for its Pod to terminate
   before changing the configuration or Pod template, to avoid overlapping
   read-write servers during a rolling update.
3. Add the `[prometheus]` section above to the existing `zerofs.toml` in that
   volume's configuration Secret, preserving its storage URL, encryption password,
   credentials, and other settings. Treat that file as sensitive.
4. Add a named `metrics` container port (`9091`, TCP) to the existing Deployment,
   and a `metrics` Service port (`9091`, TCP, `targetPort: metrics`) to the existing
   Service. Preserve all existing protocol ports and the Service's ClusterIP.
5. Scale the volume server Deployment back to one replica to load the configuration,
   verify `/metrics`, and then restart consumers.

Do not delete or recreate the PVC to enable metrics: its reclaim policy may delete
the stored data. Do not run a second read-write server on the same storage prefix.

## CSI driver and sidecar metrics

The Go CSI plugin has no custom Prometheus endpoint, `csi_plugin_*` metrics, or
server-side gRPC latency/error instrumentation. Enabling the native ZeroFS endpoint
does not add those metrics.

The node plugin implements CSI `NodeGetVolumeStats`, reporting bytes and inodes
from `statfs` on the mounted volume. Kubelet can expose these at its own `/metrics`
endpoint for mounted PVCs:

| Metric | Meaning |
|--------|---------|
| `kubelet_volume_stats_capacity_bytes` | Reported filesystem capacity |
| `kubelet_volume_stats_available_bytes` | Reported available bytes |
| `kubelet_volume_stats_used_bytes` | Reported used bytes |
| `kubelet_volume_stats_inodes` | Reported total inodes |
| `kubelet_volume_stats_inodes_free` | Reported available inodes |
| `kubelet_volume_stats_inodes_used` | Reported used inodes |

These normally carry `namespace` and `persistentvolumeclaim` labels. Availability
and accuracy depend on kubelet collection and the mounted protocol's `statfs`
reporting. They do not measure physical object-store usage, and should not be
assumed to enforce the requested PVC size. The driver does not return a CSI
`VolumeCondition`, so it does not supply volume-health status through this RPC.

The shipped sidecars have separate behavior:

- **liveness-probe:** the controller and node manifests already enable
  `http://<csi-pod-ip>:9808/metrics` via `--http-endpoint`. Its
  `csi_sidecar_operations_seconds_bucket`, `csi_sidecar_operations_seconds_sum`,
  and `csi_sidecar_operations_seconds_count` series describe only the RPCs that
  this sidecar makes (startup discovery and health probes), with `driver_name`,
  `method_name`, and `grpc_status_code` labels. It also exposes
  `process_start_time_seconds`. This is not a record of all controller/node
  operations, and no automatic Prometheus scrape discovery is configured.
- **csi-provisioner:** supports a metrics HTTP endpoint, but the supplied manifest
  leaves it disabled. Enabling its `--http-endpoint` on a distinct port would
  expose provisioning-side `csi_sidecar_operations_seconds_*` metrics, including
  its `CreateVolume` and `DeleteVolume` calls. This is separate from ZeroFS scraping.
- **csi-node-driver-registrar:** port `9809` is configured as a health endpoint;
  do not treat it as the ZeroFS metrics endpoint.

Use kubelet/cAdvisor for container CPU, memory, and network metrics,
kube-state-metrics for readiness/restarts/PVC state, and the object store's own
monitoring for S3 latency, errors, and physical storage usage.
