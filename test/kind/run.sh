#!/usr/bin/env bash
# deploy/kubernetes-ha on a kind cluster of this run's own: an installation with files is set up, imported
# and switched over, then the replicas are deleted, drained, stopped and rolled out while requests keep
# coming. It prints what a client saw each time.
#
# A random name, its own Docker network, image builder and kubeconfig, no host port chosen here (kind binds
# the API server to a loopback port). Everything it makes is removed however the script ends (a SIGKILL
# aside); the node image and the builder's image that are pulled stay in Docker's cache. Needs Linux with
# Docker (with buildx), kind and kubectl. The identity provider, the provider and PostgreSQL are
# stand-ins with made-up data; vibemon is built with the tag replicatest, which lets it call them.
set -Eeuo pipefail
# A red run says why: the line and the command that failed, also in a function or a substitution.
trap 'status=$?; echo "test/kind: RED: line $LINENO ended with status $status: $BASH_COMMAND" >&2' ERR

root=$(cd "$(dirname "$0")/../.." && pwd)
for tool in docker kind kubectl openssl; do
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
  trap - ERR
  set +e
  # What the cluster knows about a failed run, before it is gone.
  if [ "$status" -ne 0 ]; then
    k get pods -A -o wide
    k -n vibemon describe pods | tail -60
    k -n vibemon logs -l app.kubernetes.io/name=vibemon --tail=40 --prefix
    k -n vibemon logs -l app.kubernetes.io/name=vibemon --tail=20 --prefix --previous
  fi
  kind delete cluster --name "$name" --kubeconfig "$KUBECONFIG" || status=1
  if docker network inspect "$name" >/dev/null 2>&1; then
    docker network rm "$name" >/dev/null || status=1
  fi
  if docker container inspect "$name-files" >/dev/null 2>&1; then
    docker rm -v "$name-files" >/dev/null || status=1
  fi
  for image in "vibemon:$name" "standin:$name" "vibemon-release:$name" "standin-build:$name"; do
    if docker image inspect "$image" >/dev/null 2>&1; then
      docker image rm "$image" >/dev/null || status=1
    fi
  done
  if docker buildx inspect "$name" >/dev/null 2>&1; then
    docker buildx rm "$name" >/dev/null || status=1
  fi
  rm -rf -- "${work:?}"
  exit "$status"
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

say() { echo "test/kind: $*"; }
k() { kubectl --context "kind-$name" "$@"; }
now() { date +%s%3N; }

# eventually <seconds> <what> <command...>
eventually() {
  local end=$((SECONDS + $1)) what=$2
  shift 2
  until "$@"; do
    if ((SECONDS >= end)); then
      say "never: $what" >&2
      return 1
    fi
    sleep 1
  done
}

# --- images and cluster -------------------------------------------------------------------------------

# vibemon takes an identity provider only over https: an authority of this run's own, which both images trust.
mkdir "$work/tls"
openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj /CN=test-authority \
  -keyout "$work/tls/ca.key" -out "$work/tls/ca.crt" 2>/dev/null
openssl req -newkey rsa:2048 -nodes -subj /CN=oidc.standins.svc -keyout "$work/tls/tls.key" -out "$work/tls/tls.csr" 2>/dev/null
openssl x509 -req -days 2 -in "$work/tls/tls.csr" -CA "$work/tls/ca.crt" -CAkey "$work/tls/ca.key" -CAcreateserial \
  -extfile <(echo subjectAltName=DNS:oidc.standins.svc) -out "$work/tls/tls.crt" 2>/dev/null
chmod 644 "$work/tls/tls.key" # made for this run, and read by the images' user

# with_files <image> <new image> <file>=<path>...: the image with those files in it, without a build.
with_files() {
  local from=$1 to=$2 container pair
  shift 2
  container=$(docker create --name "$name-files" "$from")
  for pair in "$@"; do
    docker cp "${pair%%=*}" "$container:${pair#*=}"
  done
  docker commit "$container" "$to" >/dev/null
  docker rm -v "$container" >/dev/null # and the volume the image declares
}

docker buildx create --name "$name" >/dev/null
docker buildx build --builder "$name" --load -q -t "vibemon-release:$name" \
  -f "$root/docker/vibemon.Dockerfile" --build-arg GOTAGS=replicatest --build-arg "VERSION=$name" "$root"
docker buildx build --builder "$name" --load -q -t "standin-build:$name" -f "$root/test/kind/Dockerfile" "$root"
authority="$work/tls/ca.crt=/etc/ssl/certs/ca-certificates.crt"
with_files "vibemon-release:$name" "vibemon:$name" "$authority"
with_files "standin-build:$name" "standin:$name" "$authority" "$work/tls/tls.crt=/tls.crt" "$work/tls/tls.key=/tls.key"

# Two workers: the replicas spread over nodes, and one can be drained or stopped. Everything that is not
# vibemon stays on the control plane, so that only vibemon is disturbed.
cat >"$work/cluster.yaml" <<'EOF'
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane
  - role: worker
  - role: worker
EOF
kind create cluster --name "$name" --config "$work/cluster.yaml" --kubeconfig "$KUBECONFIG" --wait 3m
kind load docker-image --name "$name" "vibemon:$name" "standin:$name"

for namespace in vibemon standins traefik monitoring; do
  k create namespace "$namespace"
done

# --- stand-ins ----------------------------------------------------------------------------------------

issuer=https://oidc.standins.svc:8443
provider=http://provider.standins.svc:8080
public=http://vibemon.vibemon.svc:6661
database="postgres://vibemon:made-up@postgres.standins.svc:5432/vibemon?sslmode=disable"
# The variable a build with the tag replicatest reads the provider's address from.
provider_variable=VIBEMON_TEST_PROVIDER

on_control_plane='"nodeSelector":{"node-role.kubernetes.io/control-plane":""},"tolerations":[{"operator":"Exists","effect":"NoSchedule"}]'

# standing <namespace> <name> <port> <image> <container fields as JSON>
standing() {
  k -n "$1" apply -f - <<EOF
{"apiVersion":"v1","kind":"List","items":[
 {"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"$2"},"spec":{"replicas":1,"selector":{"matchLabels":{"app":"$2"}},
  "template":{"metadata":{"labels":{"app":"$2"}},"spec":{$on_control_plane,
   "containers":[{"name":"$2","image":"$4",$5}]}}}},
 {"apiVersion":"v1","kind":"Service","metadata":{"name":"$2"},"spec":{"selector":{"app":"$2"},"ports":[{"port":$3}]}}]}
EOF
}

standing standins postgres 5432 postgres:18 '"env":[{"name":"POSTGRES_USER","value":"vibemon"},{"name":"POSTGRES_PASSWORD","value":"made-up"}],"readinessProbe":{"exec":{"command":["pg_isready","-h","127.0.0.1","-U","vibemon"]}}'
standing standins oidc 8443 "standin:$name" "\"args\":[\"oidc\",\"-listen\",\":8443\",\"-issuer\",\"$issuer\"],\"readinessProbe\":{\"tcpSocket\":{\"port\":8443}}"
standing standins provider 8080 "standin:$name" '"args":["provider"]'
# It only has to run: metrics are read by exec into it.
standing monitoring probe 8080 "standin:$name" '"args":["provider"]'
for one in standins/postgres standins/oidc standins/provider monitoring/probe; do
  k -n "${one%/*}" rollout status "deployment/${one#*/}" --timeout=5m
done

# --- the installation with files ----------------------------------------------------------------------

session_key=$(openssl rand -base64 32)
seal_key=$(openssl rand -base64 32)

# secret [VIBEMON_SEAL_KEYS]: the environment of serve; with sealing keys it runs as replicas.
secret() {
  local seal=()
  if [ $# -gt 0 ]; then seal=("--from-literal=VIBEMON_SEAL_KEYS=$1"); fi
  k -n vibemon create secret generic vibemon-env --dry-run=client -o yaml \
    "--from-literal=VIBEMON_PUBLIC_URL=$public" "--from-literal=VIBEMON_INSECURE_COOKIE=true" \
    "--from-literal=VIBEMON_OIDC_ISSUER=$issuer" --from-literal=VIBEMON_OIDC_CLIENT_ID=vibemon \
    --from-literal=VIBEMON_OIDC_CLIENT_SECRET=made-up "--from-literal=VIBEMON_SESSION_KEY=$session_key" \
    --from-literal=VIBEMON_ADMIN_EMAILS=ada@example.com "--from-literal=DATABASE_URL=$database" \
    "--from-literal=$provider_variable=$provider" "${seal[@]}" | k -n vibemon apply -f -
}

# The manifests as they are in the repository, with the image of this run.
mkdir "$work/manifests"
cp -R "$root/deploy/kubernetes" "$root/deploy/kubernetes-ha" "$work/manifests/"
for directory in kubernetes kubernetes-ha; do
  cat >>"$work/manifests/$directory/kustomization.yaml" <<EOF
images:
  - name: ghcr.io/mxcd/vibemon
    newName: vibemon
    newTag: $name
EOF
done

secret
k apply -k "$work/manifests/kubernetes"
k -n vibemon rollout status deployment/vibemon --timeout=5m

# in_traefik <pod> <args...>: a pod of the client's side; the policy admits the public port from there.
in_traefik() {
  local pod=$1
  shift
  k -n traefik run "$pod" --image="standin:$name" --restart=Never \
    --overrides="{\"spec\":{$on_control_plane}}" -- "$@" >/dev/null
}

in_traefik setup key -server "$public" -provider "$provider"
eventually 120 "the accounts and the key are made" \
  sh -c "kubectl --context kind-$name -n traefik get pod setup -o jsonpath='{.status.phase}' | grep -qE 'Succeeded|Failed'"
key=$(k -n traefik logs setup | tail -1)
case $key in
  "" | *" "*) say "no API key: $(k -n traefik logs setup)" >&2; exit 1 ;;
esac
start_load() { in_traefik load load -server "$public" -key "$key"; }
load_address() { k -n traefik get pod load -o jsonpath='{.status.podIP}'; }
start_load

requests() { k -n traefik logs load | grep '^request '; }
answered_now() { requests | tail -1 | awk '{exit !($4 == 200)}'; }
eventually 60 "a request is answered" answered_now
# A planned stop also has to keep the requests that wait for their first byte: without them in the load the
# run would not say so.
slow_answered() { requests | awk '$4 == 200 && $3 >= 2000 {found = 1} END {exit !found}'; }
eventually 60 "a request to the slow provider is answered" slow_answered

# report <what> <from in ms> [planned]: of the requests begun since then. With "planned" it fails unless
# there were requests and every one was answered with 200.
report() {
  requests | awk -v what="$1" -v from="$2" -v planned="${3:-}" -v until="$(now)" '
    $2 >= from {
      n++
      if ($4 != 200) {
        failed++; status[$4]++
        if ($2 - from > latest) latest = $2 - from
        line = $0; sub(/^request [0-9]+ [0-9]+ [0-9]+ ?/, "", line)
        if ($4 == 503) {
          text = match($0, /"message":"[^"]*"/) ? substr($0, RSTART + 11, RLENGTH - 12) : "no message"
          unavailable++; texts[text]++
        }
        if (failed <= 3) why = why "\ntest/kind:   " (($2 - from) / 1000) " s in: " $4 " " line
      }
      if ($3 > slowest) slowest = $3
      if ($4 == 200) { done = $2 + $3; if (done - (last ? last : from) > gap) gap = done - (last ? last : from); last = done }
    }
    END {
      if (!last) gap = until - from
      others = ""; for (s in status) others = others " " status[s] "x" s
      said = ""; for (t in texts) said = said " " texts[t] "x \"" t "\""
      printf "test/kind: RESULT %s: %d requests, %d not answered with 200 (%s ), %d of them 503 (%s ), longest without an answer %.1f s, slowest request %.1f s\n",
        what, n, failed, others, unavailable, said, gap / 1000, slowest / 1000
      if (failed) printf "test/kind:   the last of these began %.1f s in\n", latest / 1000
      if (why != "") print substr(why, 2)
      if (planned && (failed || !n)) exit 1
    }'
}

# A planned stop loses nothing. The run goes on after a failure, so that one run shows them all.
red=0
planned() {
  if ! report "$1" "$2" planned; then
    say "RED: $1: not every request was answered with 200" >&2
    red=1
  fi
}

# --- the import ---------------------------------------------------------------------------------------

from=$(now)
k -n vibemon scale deployment/vibemon --replicas 0
k -n vibemon wait --for=delete pod -l app.kubernetes.io/name=vibemon --timeout=5m
secret "one:$seal_key"
sed "s|ghcr.io/mxcd/vibemon:set-a-release|vibemon:$name|" "$work/manifests/kubernetes-ha/import-job.yaml" >"$work/import-job.yaml"
# The dry run first, as the Job's comment says.
sed 's|/data/codex\]|/data/codex, --check]|' "$work/import-job.yaml" >"$work/check-job.yaml"
for job in check-job import-job; do
  k -n vibemon apply -f "$work/$job.yaml"
  if ! k -n vibemon wait --for=condition=complete job/vibemon-import --timeout=5m; then
    k -n vibemon logs job/vibemon-import >&2
    say "RED: the job $job did not complete" >&2
    exit 1
  fi
  k -n vibemon logs job/vibemon-import
  k -n vibemon delete job vibemon-import
done
k apply -k "$work/manifests/kubernetes-ha"

# --- the replicas -------------------------------------------------------------------------------------

# The pods of the replicas that are not on their way out, as "name ip node".
replicas() {
  k -n vibemon get pods -l app.kubernetes.io/name=vibemon \
    -o go-template='{{range .items}}{{if not .metadata.deletionTimestamp}}{{.metadata.name}} {{.status.podIP}} {{.spec.nodeName}}{{"\n"}}{{end}}{{end}}'
}
metrics() { k -n monitoring exec deployment/probe -- /standin get "http://$1:6663/metrics" 2>/dev/null; }
# The replica that says it is active, as "name ip node".
active() {
  local pod ip node
  while read -r pod ip node; do
    if [ -n "$ip" ] && metrics "$ip" | grep -q '^vibemon_active 1$'; then
      echo "$pod $ip $node"
    fi
  done < <(replicas)
}
two_ready() { [ "$(k -n vibemon get deployment vibemon -o jsonpath='{.status.readyReplicas}')" = 2 ]; }
settled() { two_ready && [ "$(active | wc -l)" -eq 1 ] && answered_now; }
other_active() { local now_active; now_active=$(active); [ -n "$now_active" ] && [ "${now_active%% *}" != "$1" ]; }

eventually 300 "two replicas, one active, requests answered" settled
report "the switch from files to replicas (the server stopped)" "$from"
k -n vibemon get pods -o wide

# What the manifests and the alerts promise, once: the public and the peer port are closed to monitoring, and
# the active replica has the gauges the alerts read.
read -r pod ip node <<<"$(active)"
# A TCP dial, as the peer port does not speak HTTP: a request that fails there says nothing about the policy.
# The ops port first, which monitoring may reach: a dial that fails for another reason shows there.
dials() { k -n monitoring exec deployment/probe -- /standin dial "$ip:$1" >/dev/null 2>&1; }
if ! dials 6663; then
  say "RED: monitoring cannot reach the ops port, so the dials to the other ports would say nothing" >&2
  exit 1
fi
for port in 6661 6664; do
  if dials "$port"; then
    say "RED: the policy lets monitoring reach port $port" >&2
    exit 1
  fi
done
for gauge in vibemon_active vibemon_login_unstored vibemon_attempt_open_seconds; do
  if ! metrics "$ip" | grep -q "^$gauge "; then
    say "RED: the alerts read $gauge, which the active replica does not write" >&2
    exit 1
  fi
done

read -r pod ip node <<<"$(active)"
from=$(now)
k -n vibemon delete pod "$pod" --wait=false
eventually 300 "another replica is active" other_active "$pod"
eventually 300 "settled after the deletion" settled
sleep 5
planned "the active pod deleted" "$from"

read -r pod ip node <<<"$(active)"
from=$(now)
k drain "$node" --ignore-daemonsets --delete-emptydir-data --timeout=10m
eventually 300 "another replica is active" other_active "$pod"
eventually 300 "settled after the drain" settled
sleep 5
planned "the active node drained" "$from"
k uncordon "$node"
# The replacement had one node to go to, and nothing moves a pod back: a rollout spreads the two again.
from=$(now)
k -n vibemon rollout restart deployment/vibemon
k -n vibemon rollout status deployment/vibemon --timeout=10m
eventually 300 "settled after spreading again" settled
sleep 5
planned "a rollout that spreads the replicas again" "$from"
spread() { [ "$(replicas | awk '{print $3}' | sort -u | wc -l)" -eq 2 ]; }
if ! spread; then
  say "RED: the two replicas share a node after a rollout" >&2
  exit 1
fi

read -r pod ip node <<<"$(active)"
from=$(now)
docker kill "$node" >/dev/null # power off: nothing in it is told
# The node is found lost after about 40 s; its pods stay listed for minutes, so ask for the other only.
eventually 300 "another replica is active" other_active "$pod"
sleep 90
report "the active node stopped" "$from"
docker start "$node" >/dev/null
k wait --for=condition=Ready "node/$node" --timeout=5m
eventually 600 "settled after the node came back" settled

# A SYN to a node that is off is never answered, and the client's node keeps its conntrack entry for 120 s.
# A new connection from the same source port matches it and goes to the old pod's address, which the next
# rollout leaves without a pod. That loss belongs to the lost node, not to a rollout: a new load pod has
# another address, which no old entry can match.
old_address=$(load_address)
k -n traefik delete pod load
start_load
eventually 120 "the new load pod is answered" answered_now
if [ "$(load_address)" = "$old_address" ]; then
  say "RED: the new load pod has the address of the old one" >&2
  exit 1
fi

# Several in a row: one request that goes astray at a rollout is rare.
from=$(now)
for _ in 1 2 3 4 5 6 7 8 9 10; do
  k -n vibemon rollout restart deployment/vibemon
  k -n vibemon rollout status deployment/vibemon --timeout=10m
  eventually 300 "settled after the rollout" settled
done
sleep 5
planned "ten rollouts under load" "$from"

read -r pod ip node <<<"$(active)"
before=$(replicas | cut -d' ' -f1 | sort)
from=$(now)
secret "two:$(openssl rand -base64 32)"
k -n vibemon rollout restart deployment/vibemon
if k -n vibemon rollout status deployment/vibemon --timeout=90s; then
  say "RED: a rollout without the sealing key went through" >&2
  exit 1
fi
read -r still _ <<<"$(active)"
if [ "$still" != "$pod" ] || ! two_ready || [ "$(comm -12 <(echo "$before") <(replicas | cut -d' ' -f1 | sort) | wc -l)" -ne 2 ]; then
  say "RED: a rollout without the sealing key disturbed the working replicas" >&2
  k -n vibemon get pods -o wide >&2
  exit 1
fi
planned "a rollout with a missing sealing key, which stays stuck" "$from"
# Why the new replica is not ready, in its own words.
for new in $(comm -13 <(echo "$before") <(replicas | cut -d' ' -f1 | sort)); do
  k -n vibemon logs "$new" --tail=3 | cut -c1-300
done
from=$(now)
secret "one:$seal_key"
k -n vibemon rollout undo deployment/vibemon
k -n vibemon rollout status deployment/vibemon --timeout=10m
eventually 300 "settled after the way back" settled
sleep 5
planned "the way back from the stuck rollout" "$from"

# The provider counts every use of a login (a second call with one signs a person out) and every request
# it accepted by its id (a second time would be paid twice).
# Without a refresh in the run there was nothing to count, so the number of token calls is said beside them.
# Read before the report: every one of them is in it then.
answered=$(requests | awk '$4 == 200 {n++} END {print n + 0}')
answer=$(k -n monitoring exec deployment/probe -- /standin get "$provider/test/report")
faults=$(grep -o '"faults":[^]]*]*' <<<"$answer")
calls=$({ grep -o '"path":"/[a-z]*/token"' <<<"$answer" || true; } | wc -l) # none is a count too
accepted=$({ grep -o '"accepted":[0-9]*' <<<"$answer" || true; } | cut -d: -f2)
say "the provider over the whole run: ${accepted:-no} requests with an id accepted, $calls token calls, $faults"
# Fewer than the last load alone had answered: the ids do not arrive, and no second time would be seen.
if [ "${accepted:-0}" -eq 0 ] || [ "${accepted:-0}" -lt "$answered" ]; then
  say "RED: the provider counted ${accepted:-no} requests with an id, the load had $answered answered" >&2
  exit 1
fi
case $faults in
  '"faults":null'*) ;;
  *) say "RED: the provider got a login or a request twice: $faults" >&2; exit 1 ;;
esac
say "all scenarios ran"
if [ "$red" -ne 0 ]; then
  say "RED: a planned stop lost requests, see the RED lines above" >&2
  exit 1
fi
