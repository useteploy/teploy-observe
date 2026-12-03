#!/usr/bin/env bash
# Exercise the released 0.2.2 -> 0.2.3 application upgrade with populated PVCs.
set -euo pipefail

repo=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
chart=packaging/helm/observe
# The v0.2.2 Git tag predates the post-release chart bump. Use the exact
# commit that set both the 0.2.2 appVersion and the Nucleus v1.3.0 default.
source_chart=db7db6d3e86d3272b67808995220c04d7c1b5afd
work=$(mktemp -d)
cluster=observe-upgrade-$(openssl rand -hex 5)
export KUBECONFIG="$work/kubeconfig"
forward_pid=
observe=obs-observe
nucleus=obs-observe-nucleus

stop_forward() {
  if [[ -n "$forward_pid" ]]; then
    kill "$forward_pid" 2>/dev/null || true
    wait "$forward_pid" 2>/dev/null || true
    forward_pid=
  fi
}

cleanup() {
  status=$?
  stop_forward
  if [[ "$status" != 0 && -s "$KUBECONFIG" ]]; then
    cat "$work/port-forward.log" 2>/dev/null || true
    kubectl --request-timeout=10s get pods,pvc,events -o wide || true
    for sts in "$observe" "$nucleus"; do
      kubectl --request-timeout=10s logs "statefulset/$sts" --tail=100 || true
    done
  fi
  kind delete cluster --name "$cluster" --kubeconfig "$KUBECONFIG" || true
  rm -rf "$work"
  exit "$status"
}
trap cleanup EXIT

git -C "$repo" archive "$source_chart" "$chart" | tar -x -C "$work"
# Chart 0.2.2 replaces the image CMD and its network bind address. Apply the
# missing bind flag to the extracted baseline so it can start on kind.
awk '
  { print }
  $0 == "            - start" {
    print "            - --host"
    print "            - \"0.0.0.0\""
  }
' "$work/$chart/templates/nucleus.yaml" > "$work/nucleus.yaml"
mv "$work/nucleus.yaml" "$work/$chart/templates/nucleus.yaml"
kind create cluster --name "$cluster" --image kindest/node:v1.30.8 \
  --kubeconfig "$KUBECONFIG" --wait 120s

password=$(openssl rand -hex 24)
kubectl create secret generic observe-rehearsal-secrets \
  --from-literal=OBSERVE_JWT_SECRET="$(openssl rand -hex 32)" \
  --from-literal=OBSERVE_SESSION_SALT="$(openssl rand -hex 32)" \
  --from-literal=OBSERVE_ADMIN_PASSWORD="$password"

start_forward() {
  kubectl port-forward --address 127.0.0.1 "pod/$observe-0" :3000 >"$work/port-forward.log" 2>&1 &
  forward_pid=$!
  local port
  for ((attempt = 0; attempt < 60; attempt++)); do
    port=$(sed -n 's/^Forwarding from 127\.0\.0\.1:\([0-9]*\) -> 3000$/\1/p' "$work/port-forward.log")
    if [[ -n "$port" ]]; then
      url="http://127.0.0.1:$port"
      if curl --max-time 3 -fsS "$url/healthz" >/dev/null 2>&1; then
        return 0
      fi
    fi
    kill -0 "$forward_pid" || break
    sleep 1
  done
  echo "Observe health check failed" >&2
  return 1
}

check_pod_image() {
  local pod=$1 expected=$2 actual
  actual=$(kubectl get pod "$pod" -o jsonpath='{.spec.containers[0].image}')
  if [[ "$actual" != "$expected" ]]; then
    echo "$pod uses $actual, expected $expected" >&2
    return 1
  fi
}

pvc_uids() {
  kubectl get pvc "data-$observe-0" "data-$nucleus-0" -o json \
    | jq -cer '[.items[] | select(.status.phase == "Bound") | .metadata.uid] | sort
        | if length == 2 then . else error("expected two bound PVCs") end'
}

write_event() {
  local marker=$1
  jq -nc --arg marker "$marker" \
    '{site_id:"default",event_type:$marker,url:("https://rehearsal.invalid/" + $marker)}' \
    | curl --max-time 10 -fsS -H 'Content-Type: application/json' \
        -H "X-API-Key: $ingest_key" -A "Observe Helm rehearsal" \
        --data-binary @- "$url/api/v1/events" | jq -e '.ok == true' >/dev/null
}

wait_for_event() {
  local marker=$1 query
  query=$(jq -nc --arg marker "$marker" \
    '{sql:("SELECT event_type, url FROM events WHERE site_id = \u0027default\u0027 AND event_type = \u0027" + $marker + "\u0027 LIMIT 1")}')
  for ((attempt = 0; attempt < 30; attempt++)); do
    if curl --max-time 5 -fsS -H "Authorization: Bearer $token" \
      -H 'Content-Type: application/json' --data "$query" "$url/api/v1/query" \
      | jq -e --arg marker "$marker" \
          'any(.rows[]?; .event_type == $marker and .url == ("https://rehearsal.invalid/" + $marker))' >/dev/null; then
      return 0
    fi
    sleep 2
  done
  echo "Observe query did not return the persisted event $marker" >&2
  return 1
}

helm install obs "$work/$chart" --set secrets.existingSecret=observe-rehearsal-secrets \
  --set nucleus.podSecurityContext.fsGroup=10001 --wait --timeout 5m
check_pod_image "$observe-0" ghcr.io/useteploy/teploy-observe:0.2.2
check_pod_image "$nucleus-0" ghcr.io/neutron-build/nucleus:v1.3.0
before_pvcs=$(pvc_uids)
before_pod=$(kubectl get pod "$observe-0" -o jsonpath='{.metadata.uid}')
start_forward

token=$(jq -nc --arg password "$password" '{username:"admin",password:$password}' \
  | curl --max-time 10 -fsS -H 'Content-Type: application/json' \
      --data-binary @- "$url/api/v1/auth/login" | jq -er '.token | select(length > 0)')
ingest_key=$(curl --max-time 10 -fsS -H "Authorization: Bearer $token" \
  -H 'Content-Type: application/json' --data '{"label":"upgrade rehearsal"}' \
  "$url/api/v1/sites/default/keys" | jq -er '.key | select(length > 0)')
write_event rehearsal_before_upgrade
wait_for_event rehearsal_before_upgrade
stop_forward

helm upgrade obs "$repo/$chart" --set secrets.existingSecret=observe-rehearsal-secrets --wait --timeout 5m
kubectl rollout status "statefulset/$observe" --timeout=5m
kubectl rollout status "statefulset/$nucleus" --timeout=5m
check_pod_image "$observe-0" ghcr.io/useteploy/teploy-observe:0.2.3
check_pod_image "$nucleus-0" ghcr.io/neutron-build/nucleus:v1.3.0
[[ "$before_pvcs" == "$(pvc_uids)" ]] || { echo "PVCs changed" >&2; exit 1; }
[[ "$before_pod" != "$(kubectl get pod "$observe-0" -o jsonpath='{.metadata.uid}')" ]] \
  || { echo "Observe pod did not roll" >&2; exit 1; }

start_forward
wait_for_event rehearsal_before_upgrade
write_event rehearsal_after_upgrade
wait_for_event rehearsal_after_upgrade
echo "Observe 0.2.2 -> 0.2.3 on Nucleus v1.3.0 preserved both PVCs, the admin token and the pre-upgrade event. Post-upgrade ingest passed."
