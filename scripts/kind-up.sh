#!/usr/bin/env bash
# kind-up.sh — full local Kubernetes validation for the quikticket chart.
#
# Brings up: kind cluster (ships Traefik = the ingress class) → CNPG operator
# → images loaded from local docker → helm release with a real CloudNativePG
# cluster → seeded demo data → smoke.sh through port-forwards.
#
# Prereqs on PATH: docker (via sg docker on this box), kind, kubectl, helm.
set -euo pipefail
cd "$(dirname "$0")/.."
export PATH="$HOME/.local/bin:$PATH"

CLUSTER=${CLUSTER:-quikticket}
NS=${NS:-qt-dev}
RELEASE=${RELEASE:-qt}
CNPG_VERSION=${CNPG_VERSION:-1.30.1}
# Port-forward ports for the smoke pass (API_PF_PORT/WEB_PF_PORT override).
# Resolved before the image build: the web image bakes WEB_PF_PORT into Kit's
# trusted origins, so a custom port must be known at build time.
API_PF_PORT=${API_PF_PORT:-18090}
WEB_PF_PORT=${WEB_PF_PORT:-13000}
CHART=charts/quikticket
DOSH() { sg docker -c "$1"; }
say() { echo "kind: $*"; }

find_app_secret() {
  # CNPG stores the initdb owner's password in <cluster>-<owner>; fall back to
  # scanning the cluster's secrets for a usable non-system user.
  if kubectl -n "$NS" get secret quikticket-pg-quikticket >/dev/null 2>&1; then
    echo quikticket-pg-quikticket
    return
  fi
  kubectl -n "$NS" get secret -l cnpg.io/cluster=quikticket-pg \
    -o jsonpath='{range .items[*]}{.metadata.name}={.data.username}{"\n"}{end}' |
    while IFS='=' read -r name user; do
      uname=$(printf '%s' "$user" | base64 -d 2>/dev/null || true)
      case "$uname" in
        postgres|replication|streaming_replica|"") ;;
        *) echo "$name"; break ;;
      esac
    done
}

common_helm_args() {
  cat <<EOF
-n $NS -f $CHART/values-ephemeral.yaml
--set image.repository=quikticket/api --set image.tag=kind
--set webImage.repository=quikticket/web --set webImage.tag=kind
--set config.publicUrl=http://qt.local --set config.allowedOrigins=http://qt.local
--set ingress.hosts[0].host=qt.local
EOF
}

# 1. cluster ------------------------------------------------------------------
# kind talks to the docker daemon directly — on this box that means sg docker.
if ! DOSH "kind get clusters" 2>/dev/null | grep -qx "$CLUSTER"; then
  say "creating kind cluster $CLUSTER"
  DOSH "kind create cluster --name $CLUSTER"
else
  say "cluster $CLUSTER already exists"
fi
kubectl cluster-info --context "kind-$CLUSTER" >/dev/null

# 2. images -------------------------------------------------------------------
say "building images (layer cache makes unchanged rebuilds cheap)"
DOSH "docker build -q -t quikticket/api:kind ."
# adapter-node assumes https for its origin check; bake the plain-HTTP test
# origins so Kit's CSRF gate accepts form POSTs over the port-forward (and
# via the qt.local Traefik host). TLS deployments leave this empty.
# Baked trusted origins: compose origin (qt.local), kind-up's own web PF port,
# plus 13100 — the port scripts/README use for ephemeral-namespace smoke. Kit
# bakes kit.csrf.trustedOrigins at BUILD time, so any plain-HTTP origin that
# posts a form must be in this list. Keep in sync with smoke docs (README).
DOSH "docker build -q -t quikticket/web:kind --build-arg PUBLIC_WEB_TRUSTED_ORIGINS=http://localhost:3000,http://qt.local,http://localhost:${WEB_PF_PORT},http://localhost:13100 ./web"
DOSH "kind load docker-image quikticket/api:kind quikticket/web:kind --name $CLUSTER"

# 3. CloudNativePG operator -----------------------------------------------------
if ! kubectl get crd clusters.postgresql.cnpg.io >/dev/null 2>&1; then
  say "installing CloudNativePG operator ${CNPG_VERSION}"
  # --server-side is required: the CNPG CRDs exceed the 256 KB
  # last-applied-configuration annotation limit of client-side apply.
  # --force-conflicts claims ownership back from any earlier client-side pass.
  kubectl apply --server-side --force-conflicts -f "https://github.com/cloudnative-pg/cloudnative-pg/releases/download/v${CNPG_VERSION}/cnpg-${CNPG_VERSION}.yaml"
  kubectl -n cnpg-system wait --for=condition=available deploy cnpg-controller-manager --timeout=180s
else
  say "CloudNativePG operator already present"
fi

# The chart's Postgres references pgvector via the official extension
# catalog (migrations CREATE EXTENSION vector).
if ! kubectl get clusterimagecatalog postgresql-minimal-trixie >/dev/null 2>&1; then
  say "applying CNPG extension image catalog (postgresql-minimal-trixie)"
  kubectl apply --server-side -f https://raw.githubusercontent.com/cloudnative-pg/artifacts/refs/heads/main/image-catalogs-extensions/catalog-minimal-trixie.yaml
else
  say "image catalog already present"
fi

# 4. namespace, then cluster via a scale-zero first pass -------------------------
kubectl get ns "$NS" >/dev/null 2>&1 || kubectl create ns "$NS"

if ! kubectl -n "$NS" get cluster/quikticket-pg >/dev/null 2>&1; then
  say "first pass: render the CNPG cluster (app scaled to zero, no DSN yet)"
  helm upgrade --install "$RELEASE" "$CHART" $(common_helm_args) \
    --set api.replicas=0 --set worker.replicas=0 --set web.replicas=0 \
    --set migrations.enabled=false \
    --set secret.create=true --set secret.databaseUrl='postgres://none:none@none/none' \
    --set secret.sessionSecret=bootstrap-not-used \
    --wait --timeout 10m
fi
say "waiting for CNPG cluster Ready"
kubectl -n "$NS" wait --for=condition=Ready cluster/quikticket-pg --timeout=300s

APP_SECRET=$(find_app_secret)
[ -n "$APP_SECRET" ] || { echo "no CNPG app secret found" >&2; exit 1; }
DB_USER=$(kubectl -n "$NS" get secret "$APP_SECRET" -o jsonpath='{.data.username}' | base64 -d)
DB_PASS=$(kubectl -n "$NS" get secret "$APP_SECRET" -o jsonpath='{.data.password}' | base64 -d)
# require encrypts. Prod DSNs use verify-full plus the CNPG CA (docs/DEPLOY_K8S.md).
DSN="postgres://${DB_USER}:${DB_PASS}@quikticket-pg-rw.${NS}.svc.cluster.local:5432/quikticket?sslmode=require"
say "DSN resolved from secret ${APP_SECRET} (user ${DB_USER}) via quikticket-pg-rw"

# Keep a stable session secret across upgrades.
SESSION_SECRET=$(kubectl -n "$NS" get secret "${RELEASE}-quikticket-secrets" -o jsonpath='{.data.QUIK_SESSION_SECRET}' 2>/dev/null | base64 -d || true)
if [ -z "${SESSION_SECRET:-}" ] || [ "$SESSION_SECRET" = "bootstrap-not-used" ]; then
  # openssl rand avoids the tr|head SIGPIPE pipeline death under `set -e`
  SESSION_SECRET=$(openssl rand -hex 32)
fi

say "second pass: the real install (migrate hook + app)"
helm upgrade --install "$RELEASE" "$CHART" $(common_helm_args) \
  --set secret.create=true --set secret.databaseUrl="$DSN" \
  --set secret.sessionSecret="$SESSION_SECRET" \
  --set migrations.enabled=true \
  --wait --timeout 15m

# Local images keep one fixed tag (":kind"): kind load swaps the bytes under a
# still-identical pod template, so an upgrade alone never rolls existing pods
# onto the new binary. Force the roll before smoke.
say "rolling deployments onto the freshly loaded images"
kubectl -n "$NS" rollout restart deploy -l app.kubernetes.io/part-of=quikticket >/dev/null
kubectl -n "$NS" rollout status deploy -l app.kubernetes.io/part-of=quikticket --timeout=5m >/dev/null

# 5. seed + smoke ---------------------------------------------------------------
say "seeding demo tenant (idempotent)"
# Seeding as a one-shot Job (distroless image, no shell for env tricks):
# runs as the CNPG superuser so seeding is independent of RLS semantics;
# falls back to the app DSN (0014 policies let an unbound owner write).
SEED_URL="$DSN"
if kubectl -n "$NS" get secret quikticket-pg-superuser >/dev/null 2>&1; then
  su_user=$(kubectl -n "$NS" get secret quikticket-pg-superuser -o jsonpath='{.data.username}' | base64 -d)
  su_pass=$(kubectl -n "$NS" get secret quikticket-pg-superuser -o jsonpath='{.data.password}' | base64 -d)
  SEED_URL="postgres://${su_user}:${su_pass}@quikticket-pg-rw.${NS}.svc.cluster.local:5432/quikticket?sslmode=require"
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
          image: quikticket/api:kind
          command: ["/usr/local/bin/quikticket", "seed"]
          env:
            - {name: QUIK_DATABASE_URL, value: "$SEED_URL"}
            - {name: QUIK_ENV, value: "development"}
            - {name: QUIK_SESSION_SECRET, value: "seed-oneshot-not-a-session"}
          securityContext: {allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: {drop: ["ALL"]}}
          volumeMounts: [{name: tmp, mountPath: /tmp}]
      volumes: [{name: tmp, emptyDir: {}}]
EOF
kubectl -n "$NS" wait --for=condition=complete job/qt-seed --timeout=300s

say "port-forwards + smoke"
# Dedicated ports: compose's api/web already own 8090/3000 on this host, and
# a silently-failed bind would let smoke greenwash against compose instead.
kubectl -n "$NS" port-forward svc/"${RELEASE}-quikticket-api" "$API_PF_PORT:8080" >/tmp/kpf-api.log 2>&1 &
API_PF=$!
kubectl -n "$NS" port-forward svc/"${RELEASE}-quikticket-web" "$WEB_PF_PORT:3000" >/tmp/kpf-web.log 2>&1 &
WEB_PF=$!
trap 'kill $API_PF $WEB_PF 2>/dev/null || true' EXIT
for i in $(seq 30); do grep -q "Forwarding from" /tmp/kpf-api.log && grep -q "Forwarding from" /tmp/kpf-web.log && break; sleep 1; done
grep -q "Forwarding from" /tmp/kpf-api.log || { echo "api port-forward never bound:"; cat /tmp/kpf-api.log; exit 1; }
grep -q "Forwarding from" /tmp/kpf-web.log || { echo "web port-forward never bound:"; cat /tmp/kpf-web.log; exit 1; }
for i in $(seq 30); do curl -sf "localhost:$API_PF_PORT/readyz" >/dev/null && break; sleep 1; done
API=http://localhost:$API_PF_PORT WEB=http://localhost:$WEB_PF_PORT bash scripts/smoke.sh
say "kind-up: PASS — cluster $CLUSTER ns $NS, smoke green through port-forwards"
