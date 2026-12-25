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
    [ "${ZEROFS_RELOCATION_TEST:-}" = 1 ] || skip "requires a throwaway kind cluster; see README.md"
    config="$BATS_TEST_TMPDIR/kubeconfig"
    kind get kubeconfig --name zerofs-integration > "$config"
    source=zerofs-integration-worker
    target=zerofs-integration-worker2
    for node in "$source" "$target"; do
        [ "$(docker inspect -f '{{index .Config.Labels "io.x-k8s.kind.cluster"}}/{{index .Config.Labels "io.x-k8s.kind.role"}}/{{.State.Running}}' "$node")" = "zerofs-integration/worker/true" ]
        kube wait node/"$node" --for=condition=Ready --timeout=60s
    done
    # Losing the source must not also take down the CSI controller or S3.
    [ -z "$(server get pods -l 'app in (rustfs),app.kubernetes.io/component!=server' --field-selector "spec.nodeName=$source" -o name)" ]
    [ -z "$(server get pods -l 'app.kubernetes.io/component=controller' --field-selector "spec.nodeName=$source" -o name)" ]
    driver="$BATS_TEST_DIRNAME/../bin/csi-driver-zerofs"
    [ -x "$driver" ]
    namespace="zerofs-relocation-test-$$"
    kube create namespace "$namespace"
}

teardown() {
    [ -n "${namespace:-}" ] || return 0
    if [ "${worker_stopped:-}" = 1 ]; then
        client delete pod before --ignore-not-found --force --grace-period=0 --timeout=20s || true
        docker start "$source"
    fi
    kube delete namespace "$namespace" --timeout=120s
}

@test "9P: fenced source loss permits a fresh mount through the unchanged Service" {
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
    local pv volume deployment service ip uid token ready deadline
    pv=$(client get pvc data -o jsonpath='{.spec.volumeName}')
    volume=$(kube get pv "$pv" -o jsonpath='{.spec.csi.volumeHandle}')
    uid=$(kube get pv "$pv" -o jsonpath='{.metadata.uid}')
    deployment="zerofs-$volume"
    service="zerofs-$volume"
    ip=$(server get service "$service" -o jsonpath='{.spec.clusterIP}')
    [ -n "$ip" ]
    [ "$(server get deployment "$deployment" -o jsonpath='{.spec.template.spec.nodeName}')" = "$source" ]
    token="relocation-${RANDOM}-${RANDOM}"
    client exec before -- sh -ec 'echo "$1" >/data/relocation.txt; sync' sh "$token"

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
    local args=(relocate-ninep "$volume" --kubeconfig "$config" --source-node "$source" --target-node "$target")
    run "$driver" "${args[@]}"
    [ "$status" -ne 0 ]
    [[ "$output" == *"--confirm-source-fenced is required"* ]]
    [ "$(server get deployment "$deployment" -o jsonpath='{.spec.template.spec.nodeName}')" = "$source" ]

    client delete pod before --force --grace-period=0 --timeout=30s
    create_consumer after "$target"
    "$driver" "${args[@]}" --confirm-source-fenced
    server rollout status deployment/"$deployment" --timeout=180s
    [ "$(server get deployment "$deployment" -o jsonpath='{.spec.template.spec.nodeName}')" = "$target" ]
    client wait pod/after --for=condition=Ready --timeout=240s
    [ "$(client exec after -- cat /data/relocation.txt)" = "$token" ]
    client exec after -- awk -v ip="$ip" '$1 == ip && $2 == "/data" && $3 == "9p" {found=1} END {exit !found}' /proc/mounts
    [ "$(server get service "$service" -o jsonpath='{.spec.clusterIP}')" = "$ip" ]
    [ "$(kube get pv "$pv" -o jsonpath='{.metadata.uid}')" = "$uid" ]
}
