#!/usr/bin/env bash
# Table test for charts/nfs-quota-agent/values.schema.json (#304): which values
# `helm template` / `helm lint` accept, and that a rejection names the key, its
# first error line being at the key or at a section holding it. A rejection must come from the schema, so a template error
# does not count. Also what config.metricsAddr renders, and what it refuses.
# Needs helm; no cluster.
set -uo pipefail

CHART="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)/charts/nfs-quota-agent"
WORKDIR="$(mktemp -d)"
trap 'rm -rf "$WORKDIR"' EXIT

PASS=0
FAIL=0
failed() { echo "FAIL: $1"; FAIL=$((FAIL + 1)); }

# ok <helm template args...>
ok() {
  if out="$(helm template t "$CHART" "$@" 2>&1)"; then
    PASS=$((PASS + 1))
  else
    failed "rejected, want accepted: $* -- $out"
  fi
}

# bad <key> <helm template args...>
bad() {
  local key="$1" first
  shift
  if out="$(helm template t "$CHART" "$@" 2>&1)"; then
    failed "accepted, want rejected on $key: $*"
  elif ! echo "$out" | grep -q "values don't meet the specifications" ||
    ! echo "$out" | grep -qE "${key//./[./]}"; then
    failed "rejection does not name $key: $* -- $out"
  elif first="$(echo "$out" | grep -m1 -- '- at ' | cut -d"'" -f2)" &&
    { [ -z "$first" ] || [[ "/${key//.//}/" != "$first"/* ]]; }; then
    failed "first error line is at '$first', not on the way to $key: $* -- $out"
  else
    PASS=$((PASS + 1))
  fi
}

# hint <text> <helm template args...>: the rejection says what is wanted.
hint() {
  local want="$1"
  shift
  if out="$(helm template t "$CHART" "$@" 2>&1)"; then
    failed "accepted, want rejected: $*"
  elif echo "$out" | grep -qF -- "$want"; then
    PASS=$((PASS + 1))
  else
    failed "rejection does not say '$want': $* -- $out"
  fi
}

# refuses <key> <helm template args...>: the template stops the render and names
# both config.metricsAddr and <key>.
refuses() {
  local key="$1"
  shift
  if out="$(helm template t "$CHART" "$@" 2>&1)"; then
    failed "rendered, want refused for $key: $*"
  elif echo "$out" | grep -qF config.metricsAddr && echo "$out" | grep -qF "$key"; then
    PASS=$((PASS + 1))
  else
    failed "refusal does not name config.metricsAddr and $key: $* -- $out"
  fi
}

# daemonset <on|off> <addr> <helm template args...>: the agent is given
# --metrics-addr=<addr>; the metrics port and the three probes render when on.
daemonset() {
  local state="$1" addr="$2" wantPort=0 wantProbes=0 port probes
  shift 2
  [ "$state" = on ] && wantPort=1 wantProbes=3
  if ! out="$(helm template t "$CHART" --show-only templates/daemonset.yaml "$@" 2>&1)"; then
    failed "rejected, want rendered: $* -- $out"
    return
  fi
  port="$(echo "$out" | grep -cE '^ +- name: metrics$')"
  probes="$(echo "$out" | grep -cE '^ +(startup|liveness|readiness)Probe:$')"
  if echo "$out" | grep -qxF -- "            - --metrics-addr=$addr" &&
    [ "$port" -eq "$wantPort" ] && [ "$probes" -eq "$wantProbes" ]; then
    PASS=$((PASS + 1))
  else
    failed "metrics $state, want --metrics-addr=$addr: $* -- port=$port probes=$probes $(echo "$out" | grep -e --metrics-addr)"
  fi
}

UI=(--set webUI.enabled=true)
AU=(--set audit.enabled=true)
CL=(--set cleanup.enabled=true)
HI=(--set history.enabled=true)
SM=(--set metrics.serviceMonitor.enabled=true)
PR=(--set metrics.prometheusRule.enabled=true)
NP=(--set networkPolicy.enabled=true)

# --- the issue's examples; unknown keys stay allowed
bad config.syncInterval --set config.syncInterval=abc
bad nfsExport.hostPath --set nfsExport.hostPath=data
ok --set config.syncIntervall=abc --set nfsExprot.hostPath=data --set extra=1
ok

# --- durations
for d in 30s 1.5m 1m30s 500ms 1h 2us 3ns 1.h .5s +30s 0h1s '4µs' '30s '; do
  ok --set-string "config.syncInterval=$d"
done
for d in abc 30 0 0s -30s ' 30s' 1d 1H .s ''; do
  bad config.syncInterval --set-string "config.syncInterval=$d"
done
bad config.syncInterval --set config.syncInterval=30
bad config.syncInterval --set config.syncInterval=0
for k in cleanup.interval history.interval; do
  en=("${CL[@]}")
  [ "$k" = history.interval ] && en=("${HI[@]}")
  ok "${en[@]}" --set "$k=1.5h"
  bad "$k" "${en[@]}" --set "$k=abc"
  bad "$k" "${en[@]}" --set "$k=0s"
  bad "$k" "${en[@]}" --set "$k=0"
  ok --set "$k=abc" # feature off: the flag is not rendered
done
for k in cleanup.gracePeriod history.retention; do
  en=("${CL[@]}")
  [ "$k" = history.retention ] && en=("${HI[@]}")
  ok "${en[@]}" --set "$k=0"
  ok "${en[@]}" --set "$k=0s"
  ok "${en[@]}" --set "$k=1m30s"
  bad "$k" "${en[@]}" --set "$k=1d"
  # The agent takes a negative duration (values.yaml says what it does).
  ok "${en[@]}" --set "$k=-1h"
  ok "${en[@]}" --set-string "$k=-1h30m"
  ok "${en[@]}" --set "$k=-.5s"
  bad "$k" "${en[@]}" --set "$k=-1d"
  bad "$k" "${en[@]}" --set "$k=-30"
  bad "$k" "${en[@]}" --set "$k=30"
  ok --set "$k=1d"
done

# --- paths
ok --set nfsExport.hostPath=/srv/nfs
ok --set nfsExport.hostPath=/
bad nfsExport.hostPath --set nfsExport.hostPath=
bad nfsExport.hostPath --set nfsExport.hostPath=5
ok --set state.hostPath=/x
bad state.hostPath --set state.hostPath=rel
bad state.hostPath --set state.hostPath=
ok "${AU[@]}" --set audit.hostPath=/x
bad audit.hostPath "${AU[@]}" --set audit.hostPath=logs
ok --set audit.hostPath=logs
# mountPath: the kubelet makes a relative one absolute, so only empty and
# non-strings are broken.
ok --set config.nfsBasePath=export
bad config.nfsBasePath --set config.nfsBasePath=
bad config.nfsBasePath --set config.nfsBasePath=5
ok --set state.path=var/lib/x
bad state.path --set state.path=
bad state.path --set state.path=5
# agent-side only
ok --set config.nfsServerPath=
ok --set config.nfsServerPath=data
ok "${AU[@]}" --set audit.logPath=var/log/nfs-quota-agent/a.log
bad audit.logPath "${AU[@]}" --set audit.logPath=
ok --set audit.logPath=
ok "${HI[@]}" --set history.path=var/lib/nfs-quota-agent/h.json
bad history.path "${HI[@]}" --set history.path=
ok --set history.path=

# --- image
ok --set-string image.tag=306
ok --set image.tag=0
ok --set image.tag=false
ok --set image.tag=
bad image.tag --set image.tag=306
bad image.tag --set image.tag=true
ok --set image.tag=306 --set "image.digest=sha256:$(printf 'a%.0s' {1..64})"
ok --set image.repository=registry.internal.example/nfs-quota-agent
bad image.repository --set image.repository=
bad image.repository --set image.repository=5
for p in Always Never IfNotPresent ''; do ok --set "image.pullPolicy=$p"; done
bad image.pullPolicy --set image.pullPolicy=always

# --- listen addresses
for a in ':9090' '0.0.0.0:9100' '[::]:9090' 'localhost:65535'; do
  ok --set-string "config.metricsAddr=$a"
done
ok --set config.metricsAddr=
ok --set config.metricsAddr=false
ok --set config.metricsAddr=0
for a in 9090 ':0' ':65536' ':http' 'localhost' ':'; do
  bad config.metricsAddr --set-string "config.metricsAddr=$a"
done
bad config.metricsAddr --set config.metricsAddr=9090
ok "${UI[@]}" --set webUI.addr=127.0.0.1:8081
bad webUI.addr "${UI[@]}" --set webUI.addr=
bad webUI.addr "${UI[@]}" --set-string webUI.addr=8080
ok --set webUI.addr=8080

# --- an empty config.metricsAddr reaches the agent: without the flag it listens
# on its default, :9090.
daemonset on :9090
daemonset on 0.0.0.0:9100 --set config.metricsAddr=0.0.0.0:9100
for v in '' false 0 null; do
  daemonset off '' --set "config.metricsAddr=$v"
done
daemonset off '' --set-json 'config.metricsAddr=""'

# Objects that only scrape or alert on the endpoint cannot work without it. The
# Service and the NetworkPolicy stay: the Service is on by default.
refuses metrics.serviceMonitor.enabled --set config.metricsAddr= "${SM[@]}"
refuses metrics.prometheusRule.enabled --set config.metricsAddr= "${PR[@]}"
refuses metrics.serviceMonitor.enabled --set config.metricsAddr=false "${SM[@]}"
refuses metrics.prometheusRule.enabled --set config.metricsAddr=0 "${PR[@]}"
ok --set config.metricsAddr= --set service.enabled=true "${NP[@]}"
ok --set config.metricsAddr= --set service.enabled=false "${UI[@]}" "${NP[@]}"

# --- switches: a string that reads as "off" turns the switch on
for k in config.processAllNFS hostPID webUI.enabled audit.enabled cleanup.enabled \
  history.enabled policy.enabled quotaPolicy.enabled events.enabled service.enabled \
  serviceAccount.create networkPolicy.enabled dashboard.enabled podDisruptionBudget.enabled \
  metrics.serviceMonitor.enabled metrics.prometheusRule.enabled; do
  bad "$k" --set-string "$k=false"
  ok --set "$k=true"
  ok --set "$k=false"
done
ok --set-string webUI.enabled=true
ok --set webUI.enabled=1
bad webUI.enabled --set-string webUI.enabled=off
bad cleanup.dryRun "${CL[@]}" --set-string cleanup.dryRun=false
ok --set-string cleanup.dryRun=false
bad quotaPolicy.singleWriter --set quotaPolicy.enabled=true --set-string quotaPolicy.singleWriter=false
ok --set-string quotaPolicy.singleWriter=false
bad networkPolicy.egress.enabled "${NP[@]}" --set-string networkPolicy.egress.enabled=false
ok --set-string networkPolicy.egress.enabled=false
for p in startup liveness readiness; do
  bad "probes.$p.enabled" --set-string "probes.$p.enabled=false"
  ok --set config.metricsAddr= --set-string "probes.$p.enabled=false"
done
bad metrics.serviceMonitor.honorLabels "${SM[@]}" --set-string metrics.serviceMonitor.honorLabels=false
ok "${SM[@]}" --set metrics.serviceMonitor.honorLabels=false
ok --set-string metrics.serviceMonitor.honorLabels=false

hint "at '/webUI/enabled': got string, want boolean" --set-string webUI.enabled=off
hint "at '/cleanup/dryRun': got string, want boolean" "${CL[@]}" --set-string cleanup.dryRun=false
hint "at '/image/tag': got number, want string" --set image.tag=306
hint "at '/image/tag': got boolean, want string" --set image.tag=true

# --- enumerations
for t in ClusterIP NodePort LoadBalancer ''; do ok --set "service.type=$t"; done
bad service.type --set service.type=ExternalName
bad service.type --set service.type=nodeport
ok --set service.enabled=false --set service.type=nodeport
ok --set updateStrategy.type=OnDelete
bad updateStrategy.type --set updateStrategy.type=Recreate

# --- numbers
ok --set kubeAPI.qps=5 --set kubeAPI.burst=10
ok --set kubeAPI.qps=0.5 --set-string kubeAPI.burst=10
ok --set-string kubeAPI.qps=1e3
for v in 0 -1 abc ''; do
  bad kubeAPI.qps --set-string "kubeAPI.qps=$v"
  bad kubeAPI.burst --set-string "kubeAPI.burst=$v"
done
bad kubeAPI.qps --set kubeAPI.qps=0
bad kubeAPI.qps --set kubeAPI.qps=true
bad kubeAPI.burst --set kubeAPI.burst=0
bad kubeAPI.burst --set-json kubeAPI.burst=1.5
for k in service.port service.uiPort; do
  ok "${UI[@]}" --set "$k=65535"
  ok "${UI[@]}" --set-string "$k=8000"
  bad "$k" "${UI[@]}" --set "$k=0"
  bad "$k" "${UI[@]}" --set "$k=65536"
  bad "$k" "${UI[@]}" --set-string "$k=http"
  bad "$k" "${UI[@]}" --set "$k="
  ok --set service.enabled=false --set "$k=0"
done
ok --set service.uiPort=0
ok "${UI[@]}" --set service.enabled=false --set service.uiPort=0
for k in initialDelaySeconds periodSeconds timeoutSeconds failureThreshold; do
  for p in startup liveness readiness; do
    ok --set "probes.$p.$k=0"
    bad "probes.$p.$k" --set "probes.$p.$k=-1"
    bad "probes.$p.$k" --set-string "probes.$p.$k=abc"
  done
done
ok --set-string probes.liveness.periodSeconds=30
ok --set config.metricsAddr= --set probes.liveness.periodSeconds=-1
ok --set probes.liveness.enabled=false --set probes.liveness.periodSeconds=-1
# syncStaleSeconds is validated by prometheusrule.yaml (helm-alerts-check).
ok "${PR[@]}" --set-string metrics.prometheusRule.syncStaleSeconds=600

# --- types, and the empty forms that render fine today
for k in nodeSelector affinity resources podAnnotations podLabels securityContext \
  podSecurityContext service.annotations serviceAccount.annotations; do
  bad "$k" --set "$k=abc"
done
for k in tolerations imagePullSecrets; do
  bad "$k" --set "$k=abc"
  ok --set "$k=null"
  ok --set-json "$k=[]"
  ok --set-json "$k={}"
  ok --set "$k="
done
for k in affinity resources podAnnotations podLabels securityContext podSecurityContext; do
  ok --set "$k=null"
  ok --set-json "$k={}"
  ok --set-json "$k=[]"
  ok --set "$k="
  bad "$k" --set "$k={}" # --set reads {} as the list [""]
done
# a map where a single value belongs
for k in image.tag image.digest nameOverride fullnameOverride config.nfsServerPath \
  config.provisionerName webUI.addr webUI.auth.existingSecret webUI.auth.secretKey \
  audit.logPath audit.hostPath cleanup.interval cleanup.gracePeriod cleanup.dryRun \
  ha.activeFile history.path history.interval history.retention quotaPolicy.singleWriter \
  service.type service.port service.uiPort serviceAccount.name hostPID webUI.enabled \
  probes.{startup,liveness,readiness}.{enabled,initialDelaySeconds,periodSeconds,timeoutSeconds,failureThreshold} \
  metrics.serviceMonitor.{interval,scrapeTimeout,honorLabels} metrics.prometheusRule.syncStaleSeconds \
  podDisruptionBudget.{minAvailable,maxUnavailable} networkPolicy.egress.enabled; do
  bad "$k" --set-json "$k={\"a\":1}"
done
for k in image config kubeAPI webUI webUI.auth audit cleanup state ha history policy quotaPolicy \
  events service nfsExport serviceAccount probes probes.startup probes.liveness probes.readiness \
  updateStrategy updateStrategy.rollingUpdate metrics metrics.serviceMonitor metrics.prometheusRule \
  dashboard podDisruptionBudget networkPolicy networkPolicy.ingress networkPolicy.egress \
  metrics.serviceMonitor.labels metrics.prometheusRule.labels dashboard.labels dashboard.annotations \
  networkPolicy.annotations networkPolicy.ingress.from networkPolicy.egress.apiServer; do
  bad "$k" --set "$k=abc"
done
bad tolerations --set-json 'tolerations={"a":1}'
# the bare types also hold while the conditional rules are off
bad image.tag --set-json 'image.tag={"a":1}' --set "image.digest=sha256:$(printf 'a%.0s' {1..64})"
for k in service.type service.port; do
  bad "$k" --set service.enabled=false --set-json "$k={\"a\":1}"
done
for k in probes.{startup,liveness,readiness}.{enabled,initialDelaySeconds,periodSeconds,timeoutSeconds,failureThreshold}; do
  bad "$k" --set config.metricsAddr= --set-json "$k={\"a\":1}"
done
bad webUI.addr "${UI[@]}" --set webUI.addr=8080
ok --set webUI.auth=
ok --set config.metricsAddr= --set probes=

# --- values the other chart checks, the CI job, the E2E scripts and the README render
ok --set quotaPolicy.enabled=true --set quotaPolicy.singleWriter=true
ok "${UI[@]}"
ok --set webUI.auth.existingSecret=ui-token
ok "${UI[@]}" --set webUI.auth.existingSecret=ui-token --set webUI.auth.secretKey=k1
ok "${UI[@]}" --set webUI.addr=:8080
ok "${PR[@]}" --set config.syncInterval=1h1m30s
ok "${PR[@]}" --set config.syncInterval=1h --set metrics.prometheusRule.syncStaleSeconds=600
ok "${PR[@]}" --set config.syncInterval=500ms --set metrics.prometheusRule.syncStaleSeconds=3000
ok "${PR[@]}" --set-json metrics.prometheusRule.syncStaleSeconds=1000000
ok "${SM[@]}" "${PR[@]}" --set podDisruptionBudget.enabled=true --set dashboard.enabled=true
E2E=(--set image.pullPolicy=Never --set config.nfsBasePath=/srv/nfs-export
  --set config.nfsServerPath=/srv/nfs-export --set nfsExport.hostPath=/srv/nfs-export
  --set config.processAllNFS=true --set events.enabled=true)
ok "${E2E[@]}" --set image.tag=e2e
ok "${E2E[@]}" --set "image.digest=sha256:$(printf '0%.0s' {1..64})" --set podAnnotations.e2e=upgraded
ok "${CL[@]}" --set cleanup.dryRun=false --set cleanup.interval=10s --set cleanup.gracePeriod=20s
ok --set config.nfsServerPath=/srv/nfs/k8s --set nfsExport.hostPath=/srv/nfs/k8s --set config.processAllNFS=true
ok --set config.provisionerName=nfs.csi.k8s.io
ok --set image.repository=example.test/agent --set image.tag=dev

# --- an upgrade with --reuse-values: keys newer charts added are absent
OLD=(--set webUI.auth=null --set kubeAPI.qps=null --set kubeAPI.burst=null
  --set metrics.serviceMonitor.honorLabels=null --set image.digest=null
  --set networkPolicy.ingress.from=null)
ok "${OLD[@]}"
ok "${OLD[@]}" "${UI[@]}" "${SM[@]}" "${PR[@]}" "${NP[@]}" "${CL[@]}" "${HI[@]}" "${AU[@]}"

# --- lint validates the same schema
if helm lint "$CHART" >/dev/null 2>&1; then PASS=$((PASS + 1)); else failed "helm lint, default values"; fi
if out="$(helm lint "$CHART" --set config.syncInterval=abc 2>&1)"; then
  failed "helm lint accepted config.syncInterval=abc"
elif echo "$out" | grep -qE 'config[./]syncInterval'; then
  PASS=$((PASS + 1))
else
  failed "helm lint does not name config.syncInterval: $out"
fi

echo "helm-schema-test: $PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ]
