#!/usr/bin/env bash
# deploy/kubernetes-ha on a kind cluster of this run's own: a random name, its own Docker network and kubeconfig, no
# host port chosen here. Everything it makes is removed however the script ends (a SIGKILL aside); the node image that
# kind pulls stays in Docker's cache. Needs Linux with Docker, kind and kubectl.
#
# As yet it checks what needs no running program: the manifests against the API server of the cluster. The scenarios
# (delete, drain and stop a node, a rollout under load and one with a missing sealing key) need shared mode.
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
for tool in docker kind kubectl; do
  command -v "$tool" >/dev/null || { echo "test/kind: $tool is not installed" >&2; exit 2; }
done

name="vibemon-test-$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')"
work=$(mktemp -d)
# Set before the first kubectl: no command of this script can reach another cluster.
export KUBECONFIG="$work/kubeconfig"
# kind's default network is shared by all its clusters and stays; one of our own can be removed.
export KIND_EXPERIMENTAL_DOCKER_NETWORK="$name"

cleanup() {
  status=$?
  trap '' INT TERM HUP
  set +e
  kind delete cluster --name "$name" --kubeconfig "$KUBECONFIG" || status=1
  if docker network inspect "$name" >/dev/null 2>&1; then
    docker network rm "$name" >/dev/null || status=1
  fi
  rm -rf -- "${work:?}"
  exit "$status"
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

# Two workers: the replicas spread over nodes, and one can be drained.
cat >"$work/cluster.yaml" <<'EOF'
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane
  - role: worker
  - role: worker
EOF
kind create cluster --name "$name" --config "$work/cluster.yaml" --kubeconfig "$KUBECONFIG" --wait 3m

k() { kubectl --context "kind-$name" "$@"; }
k create namespace vibemon
# The API server's own validation and defaults: nothing is started.
k apply --dry-run=server -k "$root/deploy/kubernetes-ha"
k apply --dry-run=server -f "$root/deploy/kubernetes-ha/secret.example.yaml" -f "$root/deploy/kubernetes-ha/import-job.yaml"

echo "test/kind: the API server accepts the manifests"
echo "test/kind: NOT run: anything that needs the program (scenarios with shared mode)"
