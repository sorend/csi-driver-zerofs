#!/usr/bin/env bats
# Destructive, opt-in regression. See README.md for cluster setup.

kube() { kubectl --kubeconfig "$config" "$@"; }
server() { kube -n zerofs-csi "$@"; }
client() { kube -n "$namespace" "$@"; }

create_consumer() {
    client apply -f - <<EOF
apiVersion: v1
kind: Pod
metadata: {name: $1}
spec:
  nodeSelector: {kubernetes.io/hostname: $2}
  containers:
    - name: app
      image: busybox:1.37
      command: [sleep, "3600"]
      volumeMounts: [{name: data, mountPath: /data}]
  volumes: [{name: data, persistentVolumeClaim: {claimName: data}}]
EOF
}

setup() {
    [ "${ZEROFS_FAILOVER_TEST:-}" = 1 ] || skip "requires a throwaway kind cluster; see README.md"
    config="$BATS_TEST_TMPDIR/kubeconfig"
    kind get kubeconfig --name zerofs-integration > "$config"
    source=zerofs-integration-worker
    target=zerofs-integration-worker2
    for node in "$source" "$target"; do
        [ "$(docker inspect -f '{{index .Config.Labels "io.x-k8s.kind.cluster"}}/{{index .Config.Labels "io.x-k8s.kind.role"}}/{{.State.Running}}' "$node")" = "zerofs-integration/worker/true" ]
        kube wait node/"$node" --for=condition=Ready --timeout=60s
    done
    [ -z "$(server get pods -l app=rustfs --field-selector "spec.nodeName=$source" -o name)" ]
    [ -z "$(server get pods -l app.kubernetes.io/component=controller --field-selector "spec.nodeName=$source" -o name)" ]
    namespace="zerofs-failover-test-$$"
    kube create namespace "$namespace"
}

teardown() {
    [ -n "${namespace:-}" ] || return 0
    if [ "${worker_stopped:-}" = 1 ]; then
        docker start "$source"
        kube wait node/"$source" --for=condition=Ready --timeout=120s || true
    fi
    if [ "${worker_tainted:-}" = 1 ]; then
        kube taint node "$source" node.kubernetes.io/out-of-service:NoExecute-
    fi
    kube delete namespace "$namespace" --timeout=120s
}

@test "9P: out-of-service server follows the replacement consumer and preserves the volume" {
    client apply -f - <<'EOF'
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: data}
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: zerofs-ninep
  resources:
    requests: {storage: 1Gi}
EOF
    create_consumer before "$source"
    client wait pod/before --for=condition=Ready --timeout=240s
    local pv volume name ip uid token ready deadline
    pv=$(client get pvc data -o jsonpath='{.spec.volumeName}')
    volume=$(kube get pv "$pv" -o jsonpath='{.spec.csi.volumeHandle}')
    uid=$(kube get pv "$pv" -o jsonpath='{.metadata.uid}')
    name="zerofs-$volume"
    ip=$(server get service "$name" -o jsonpath='{.spec.clusterIP}')
    [ -n "$ip" ]
    [ "$(server get deployment "$name" -o jsonpath='{.spec.template.spec.nodeName}')" = "$source" ]
    token="failover-${RANDOM}-${RANDOM}"
    client exec before -- sh -ec 'echo "$1" >/data/failover.txt; sync' sh "$token"

    docker stop "$source"
    worker_stopped=1
    [ "$(docker inspect -f '{{.State.Running}}' "$source")" = false ]
    deadline=$((SECONDS + 120))
    while :; do
        ready=$(kube get node "$source" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}')
        [[ "$ready" = Unknown || "$ready" = False ]] && break
        [ "$SECONDS" -lt "$deadline" ]
        sleep 2
    done
    create_consumer after "$target"
    client wait pod/after --for="jsonpath={.spec.nodeName}=$target" --timeout=60s
    sleep 12 # More than one driver reconciliation interval without a fence.
    [ "$(server get deployment "$name" -o jsonpath='{.spec.template.spec.nodeName}/{.spec.replicas}')" = "$source/1" ]

    kube taint node "$source" node.kubernetes.io/out-of-service=nodeshutdown:NoExecute
    worker_tainted=1
    server wait deployment/"$name" --for="jsonpath={.spec.template.spec.nodeName}=$target" --timeout=180s
    server rollout status deployment/"$name" --timeout=180s
    client wait pod/after --for=condition=Ready --timeout=240s
    [ "$(client exec after -- cat /data/failover.txt)" = "$token" ]
    client exec after -- awk -v ip="$ip" '$1 == ip && $2 == "/data" && $3 == "9p" {found=1} END {exit !found}' /proc/mounts
    [ "$(server get service "$name" -o jsonpath='{.spec.clusterIP}')" = "$ip" ]
    [ "$(kube get pv "$pv" -o jsonpath='{.metadata.uid}')" = "$uid" ]
}
