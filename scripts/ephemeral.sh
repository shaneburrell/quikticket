#!/usr/bin/env bash
# ephemeral.sh — per-PR namespace lifecycle on a cluster with the chart.
#
#   scripts/ephemeral.sh create <pr-number>   # qt-pr-<n> with its own CNPG DB + seed
#   scripts/ephemeral.sh destroy <pr-number>  # immediate teardown (TTL does this late)
#
# Namespace is stamped qt.io/expire-at (now + TTL_HOURS, default 72); the
# in-namespace TTL CronJob (ephemeral.ttl) self-destructs at the deadline,
# which is how a forgotten PR disappears even if nobody calls destroy.
#
# Manual. GitHub Actions does not call this script: CI has no cluster
# credentials. An operator with kubectl + helm runs create/destroy.
set -euo pipefail
cd "$(dirname "$0")/.."
export PATH="$HOME/.local/bin:$PATH"

CMD=${1:?usage: ephemeral.sh create|destroy <pr-number>}
PR=${2:?usage: ephemeral.sh create|destroy <pr-number>}
NS="qt-pr-${PR}"
RELEASE="pr${PR}"
TTL_HOURS=${TTL_HOURS:-72}
BASE_HOST=${BASE_HOST:-ephemeral.quikticket.example.com}
HOST="qt-pr-${PR}.${BASE_HOST}"
IMAGE_REPO=${IMAGE_REPO:-quikticket/api}   # CI overrides repo+tag with registry images
IMAGE_TAG=${IMAGE_TAG:-kind}
CHART=charts/quikticket

say() { echo "ephemeral: $*"; }

destroy() {
  say "deleting namespace $NS (helm release, CNPG cluster, PVCs all cascade)"
  kubectl delete ns "$NS" --ignore-not-found --wait=false
  say "destroy: requested for $NS"
}

create() {
  kubectl create ns "$NS" --dry-run=client -o yaml | kubectl apply -f -
  kubectl annotate ns "$NS" --overwrite \
    "qt.io/expire-at=$(date -u -d "+${TTL_HOURS} hours" +%Y-%m-%dT%H:%M:%SZ)" \
    "qt.io/pr=${PR}"

  # Pass 1: only the CNPG cluster (app scaled to zero until the DSN is real).
  helm upgrade --install "$RELEASE" "$CHART" -n "$NS" \
    -f "$CHART/values-ephemeral.yaml" \
    --set image.repository="$IMAGE_REPO" --set image.tag="$IMAGE_TAG" \
    --set webImage.repository=quikticket/web --set webImage.tag="$IMAGE_TAG" \
    --set config.publicUrl="http://${HOST}" --set config.allowedOrigins="http://${HOST}" \
    --set ingress.hosts[0].host="$HOST" \
    --set api.replicas=0 --set worker.replicas=0 --set web.replicas=0 \
    --set migrations.enabled=false \
    --set secret.create=true --set secret.databaseUrl='postgres://none:none@none/none' \
    --set secret.sessionSecret=bootstrap-not-used \
    --wait --timeout 10m
  kubectl -n "$NS" wait --for=condition=Ready cluster/quikticket-pg --timeout=300s

  local secret
  if kubectl -n "$NS" get secret quikticket-pg-quikticket >/dev/null 2>&1; then
    secret=quikticket-pg-quikticket
  else
    secret=$(kubectl -n "$NS" get secret -l cnpg.io/cluster=quikticket-pg \
      -o jsonpath='{range .items[*]}{.metadata.name}={.data.username}{"\n"}{end}' |
      while IFS='=' read -r name user; do
        u=$(printf '%s' "$user" | base64 -d 2>/dev/null || true)
        case "$u" in postgres|replication|streaming_replica|"") ;; *) echo "$name"; break ;; esac
      done)
  fi
  [ -n "$secret" ] || { echo "ephemeral: no CNPG app secret in $NS" >&2; exit 1; }
  local db_user db_pass
  db_user=$(kubectl -n "$NS" get secret "$secret" -o jsonpath='{.data.username}' | base64 -d)
  db_pass=$(kubectl -n "$NS" get secret "$secret" -o jsonpath='{.data.password}' | base64 -d)
  # require encrypts. Prod DSNs use verify-full plus the CNPG CA (docs/DEPLOY_K8S.md).
  local dsn="postgres://${db_user}:${db_pass}@quikticket-pg-rw.${NS}.svc.cluster.local:5432/quikticket?sslmode=require"
  local session; session=$(openssl rand -hex 32)

  # Pass 2: the app, on its own database.
  helm upgrade --install "$RELEASE" "$CHART" -n "$NS" \
    -f "$CHART/values-ephemeral.yaml" \
    --set image.repository="$IMAGE_REPO" --set image.tag="$IMAGE_TAG" \
    --set webImage.repository=quikticket/web --set webImage.tag="$IMAGE_TAG" \
    --set config.publicUrl="http://${HOST}" --set config.allowedOrigins="http://${HOST}" \
    --set ingress.hosts[0].host="$HOST" \
    --set secret.create=true --set secret.databaseUrl="$dsn" \
    --set secret.sessionSecret="$session" \
    --set migrations.enabled=true \
    --wait --timeout 15m

  # Re-running create (or local demos reusing one tag) loads new image bytes
  # under an identical pod template; force existing pods onto them.
  say "rolling deployments onto the current images"
  kubectl -n "$NS" rollout restart deploy -l app.kubernetes.io/part-of=quikticket >/dev/null
  kubectl -n "$NS" rollout status deploy -l app.kubernetes.io/part-of=quikticket --timeout=5m >/dev/null

  say "seeding demo data (one-shot Job; distroless image, no shell for env tricks)"
  # Seed as the CNPG superuser so seeding is independent of RLS semantics;
  # falls back to the app DSN (0014 policies let an unbound owner write).
  local seed_url="$dsn"
  if kubectl -n "$NS" get secret quikticket-pg-superuser >/dev/null 2>&1; then
    local su_user su_pass
    su_user=$(kubectl -n "$NS" get secret quikticket-pg-superuser -o jsonpath='{.data.username}' | base64 -d)
    su_pass=$(kubectl -n "$NS" get secret quikticket-pg-superuser -o jsonpath='{.data.password}' | base64 -d)
    seed_url="postgres://${su_user}:${su_pass}@quikticket-pg-rw.${NS}.svc.cluster.local:5432/quikticket?sslmode=require"
  fi
  kubectl -n "$NS" delete job qt-seed --ignore-not-found >/dev/null
  kubectl apply -f - <<EOF
apiVersion: batch/v1
kind: Job
metadata:
  name: qt-seed
  namespace: $NS
  labels:
    app.kubernetes.io/part-of: quikticket
    app.kubernetes.io/component: seed
spec:
  backoffLimit: 1
  ttlSecondsAfterFinished: 120
  template:
    metadata:
      labels:
        app.kubernetes.io/part-of: quikticket
        app.kubernetes.io/component: seed
    spec:
      restartPolicy: Never
      securityContext: {runAsNonRoot: true, runAsUser: 65532}
      containers:
        - name: seed
          image: ${IMAGE_REPO}:${IMAGE_TAG}
          command: ["/usr/local/bin/quikticket", "seed"]
          env:
            - {name: QUIK_DATABASE_URL, value: "$seed_url"}
            - {name: QUIK_ENV, value: "development"}
            - {name: QUIK_SESSION_SECRET, value: "seed-oneshot-not-a-session"}
          securityContext: {allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: {drop: ["ALL"]}}
          volumeMounts: [{name: tmp, mountPath: /tmp}]
      volumes: [{name: tmp, emptyDir: {}}]
EOF
  kubectl -n "$NS" wait --for=condition=complete job/qt-seed --timeout=300s
  say "created $NS — host $HOST, TTL ${TTL_HOURS}h (annotation + in-cluster CronJob enforce it)"
}

case "$CMD" in
  create) create ;;
  destroy) destroy ;;
  *) echo "usage: $0 create|destroy <pr-number>" >&2; exit 2 ;;
esac
