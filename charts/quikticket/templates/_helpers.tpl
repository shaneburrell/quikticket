{{/* naming */}}
{{- define "quikticket.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "quikticket.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default .Chart.Name .Values.nameOverride -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "quikticket.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "quikticket.labels" -}}
helm.sh/chart: {{ include "quikticket.chart" . }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: quikticket
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end -}}

{{/* component selector labels: pass (dict "root" $ "component" "api") */}}
{{- define "quikticket.selectorLabels" -}}
app.kubernetes.io/name: {{ include "quikticket.name" .root }}
app.kubernetes.io/instance: {{ .root.Release.Name }}
app.kubernetes.io/component: {{ .component }}
{{- end -}}

{{- define "quikticket.componentLabels" -}}
{{ include "quikticket.labels" .root }}
{{ include "quikticket.selectorLabels" . }}
{{- end -}}

{{- define "quikticket.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "quikticket.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{- define "quikticket.secretName" -}}
{{- if .Values.secret.existingSecret -}}
{{- .Values.secret.existingSecret -}}
{{- else -}}
{{- printf "%s-secrets" (include "quikticket.fullname" .) -}}
{{- end -}}
{{- end -}}

{{/* install is all | database | app. Argo uses the last two as the two-pass. */}}
{{- define "quikticket.wantApp" -}}
{{- $i := default "all" .Values.install -}}
{{- if or (eq $i "all") (eq $i "app") }}true{{- end -}}
{{- end -}}

{{- define "quikticket.wantDB" -}}
{{- $i := default "all" .Values.install -}}
{{- if or (eq $i "all") (eq $i "database") }}true{{- end -}}
{{- end -}}

{{/*
  Spread pods across nodes without making a one-node kind cluster unschedulable.
*/}}
{{- define "quikticket.scheduling" -}}
terminationGracePeriodSeconds: 30
topologySpreadConstraints:
  - maxSkew: 1
    topologyKey: kubernetes.io/hostname
    whenUnsatisfiable: ScheduleAnyway
    labelSelector:
      matchLabels:
        {{- include "quikticket.selectorLabels" (dict "root" .root "component" .component) | nindent 8 }}
{{- end -}}

{{/*
  QUIK_DATABASE_URL is the only DSN the binary reads. Worker and migrate always
  take the direct key (CNPG -rw): advisory locks are session-scoped and die on
  a transaction-mode pooler. The API takes that same direct key unless
  pooler.appUsesPool is set, because LISTEN shares the query pool. Do not
  enable appUsesPool until the process has a second DSN for LISTEN.
  role: direct (default) | pool.
*/}}
{{- define "quikticket.databaseEnv" -}}
{{- $key := "QUIK_DATABASE_URL" -}}
{{- if eq (.role | default "direct") "pool" -}}
{{- $key = "QUIK_DATABASE_POOL_URL" -}}
{{- end }}
- name: QUIK_DATABASE_URL
  valueFrom:
    secretKeyRef:
      name: {{ include "quikticket.secretName" .root }}
      key: {{ $key }}
{{- end -}}

{{/* Optional secret keys. Missing keys must not fail the render or the pod. */}}
{{- define "quikticket.optionalSecretEnv" -}}
{{- $name := include "quikticket.secretName" . -}}
{{- if .Values.secret.existingSecret }}
{{- range $key := list "QUIK_SMTP_HOST" "QUIK_SMTP_PORT" "QUIK_SMTP_USERNAME" "QUIK_SMTP_PASSWORD" "QUIK_SMTP_FROM" "QUIK_OIDC_CLIENT_SECRET" "QUIK_LLM_API_KEY" "QUIK_S3_ACCESS_KEY" "QUIK_S3_SECRET_KEY" "QUIK_EMAILIN_PASSWORD" }}
- name: {{ $key }}
  valueFrom:
    secretKeyRef:
      name: {{ $name }}
      key: {{ $key }}
      optional: true
{{- end }}
{{- else if .Values.secret.create }}
{{- range $key, $val := (.Values.secret.optional | default dict) }}
{{- if $val }}
- name: {{ $key }}
  valueFrom:
    secretKeyRef:
      name: {{ $name }}
      key: {{ $key }}
      optional: true
{{- end }}
{{- end }}
{{- end }}
{{- end -}}

{{- define "quikticket.imagePullSecrets" -}}
{{- with .Values.imagePullSecrets }}
imagePullSecrets:
{{- range . }}
  - name: {{ . }}
{{- end }}
{{- end }}
{{- end -}}

{{- define "quikticket.apiImage" -}}
{{- printf "%s:%s" .Values.image.repository (default .Chart.AppVersion .Values.image.tag) -}}
{{- end -}}

{{- define "quikticket.webImage" -}}
{{- printf "%s:%s" .Values.webImage.repository (default .Chart.AppVersion .Values.webImage.tag) -}}
{{- end -}}

{{/* Non-secret env shared by the regular ConfigMap and the migrate hook ConfigMap. */}}
{{- define "quikticket.configData" -}}
QUIK_ENV: {{ .Values.config.env | quote }}
QUIK_LOG_LEVEL: {{ .Values.config.logLevel | quote }}
QUIK_LOG_FORMAT: {{ .Values.config.logFormat | quote }}
QUIK_PUBLIC_URL: {{ .Values.config.publicUrl | quote }}
QUIK_ALLOWED_ORIGINS: {{ .Values.config.allowedOrigins | quote }}
QUIK_TRUSTED_PROXIES: {{ .Values.config.trustedProxies | quote }}
QUIK_MCP_ENABLED: {{ .Values.config.mcp.enabled | quote }}
QUIK_MCP_REQUIRE_TOKEN: {{ .Values.config.mcp.requireToken | quote }}
QUIK_WEBHOOK_ALLOW_PRIVATE: {{ .Values.config.webhookAllowPrivate | quote }}
QUIK_PASSWORD_RESET: {{ .Values.config.passwordReset | default false | quote }}
QUIK_OIDC_ENABLED: {{ .Values.config.oidcEnabled | default false | quote }}
QUIK_MFA_ENABLED: {{ .Values.config.mfaEnabled | default false | quote }}
QUIK_AVATARS: {{ .Values.config.avatars | default false | quote }}
QUIK_NOTIFY_PUSH: {{ .Values.config.notifyPush | default false | quote }}
QUIK_NOTIFY_SMS: {{ .Values.config.notifySms | default false | quote }}
QUIK_AUDIT_RETENTION_DAYS: {{ .Values.config.auditRetentionDays | quote }}
QUIK_AUTH_MAX_SESSIONS: {{ .Values.config.authMaxSessions | quote }}
QUIK_DB_MAX_CONNS: {{ .Values.config.dbMaxConns | quote }}
QUIK_RATE_RPS: {{ .Values.config.rate.rps | quote }}
QUIK_RATE_BURST: {{ .Values.config.rate.burst | quote }}
QUIK_RATE_IP_RPS: {{ .Values.config.rate.ipRps | quote }}
QUIK_RATE_IP_BURST: {{ .Values.config.rate.ipBurst | quote }}
QUIK_STORAGE_DRIVER: {{ .Values.config.storage.driver | quote }}
QUIK_STORAGE_DIR: {{ .Values.config.storage.dir | quote }}
{{- if .Values.config.storage.s3.bucket }}
QUIK_S3_BUCKET: {{ .Values.config.storage.s3.bucket | quote }}
QUIK_S3_REGION: {{ .Values.config.storage.s3.region | quote }}
{{- if .Values.config.storage.s3.endpoint }}
QUIK_S3_ENDPOINT: {{ .Values.config.storage.s3.endpoint | quote }}
{{- end }}
{{- end }}
QUIK_AUTO_MIGRATE: {{ .Values.config.autoMigrate | quote }}
{{- end -}}

{{/*
  Common app environment for api + worker (ConfigMap + Secret references).
  Pass (dict "root" $ "role" "direct"|"pool"). Nothing secret is inlined.
*/}}
{{- define "quikticket.appEnv" -}}
{{- $root := .root -}}
- name: QUIK_ENV
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" $root }}, key: QUIK_ENV}}
- name: QUIK_LOG_LEVEL
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" $root }}, key: QUIK_LOG_LEVEL}}
- name: QUIK_LOG_FORMAT
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" $root }}, key: QUIK_LOG_FORMAT}}
- name: QUIK_PUBLIC_URL
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" $root }}, key: QUIK_PUBLIC_URL}}
- name: QUIK_ALLOWED_ORIGINS
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" $root }}, key: QUIK_ALLOWED_ORIGINS}}
- name: QUIK_TRUSTED_PROXIES
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" $root }}, key: QUIK_TRUSTED_PROXIES}}
- name: QUIK_MCP_ENABLED
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" $root }}, key: QUIK_MCP_ENABLED}}
- name: QUIK_MCP_REQUIRE_TOKEN
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" $root }}, key: QUIK_MCP_REQUIRE_TOKEN}}
- name: QUIK_WEBHOOK_ALLOW_PRIVATE
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" $root }}, key: QUIK_WEBHOOK_ALLOW_PRIVATE}}
- name: QUIK_PASSWORD_RESET
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" $root }}, key: QUIK_PASSWORD_RESET}}
- name: QUIK_OIDC_ENABLED
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" $root }}, key: QUIK_OIDC_ENABLED}}
- name: QUIK_MFA_ENABLED
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" $root }}, key: QUIK_MFA_ENABLED}}
- name: QUIK_AVATARS
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" $root }}, key: QUIK_AVATARS}}
- name: QUIK_NOTIFY_PUSH
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" $root }}, key: QUIK_NOTIFY_PUSH}}
- name: QUIK_NOTIFY_SMS
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" $root }}, key: QUIK_NOTIFY_SMS}}
- name: QUIK_AUDIT_RETENTION_DAYS
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" $root }}, key: QUIK_AUDIT_RETENTION_DAYS}}
- name: QUIK_AUTH_MAX_SESSIONS
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" $root }}, key: QUIK_AUTH_MAX_SESSIONS}}
- name: QUIK_DB_MAX_CONNS
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" $root }}, key: QUIK_DB_MAX_CONNS}}
- name: QUIK_RATE_RPS
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" $root }}, key: QUIK_RATE_RPS}}
- name: QUIK_RATE_BURST
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" $root }}, key: QUIK_RATE_BURST}}
- name: QUIK_RATE_IP_RPS
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" $root }}, key: QUIK_RATE_IP_RPS}}
- name: QUIK_RATE_IP_BURST
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" $root }}, key: QUIK_RATE_IP_BURST}}
- name: QUIK_STORAGE_DRIVER
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" $root }}, key: QUIK_STORAGE_DRIVER}}
- name: QUIK_AUTO_MIGRATE
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" $root }}, key: QUIK_AUTO_MIGRATE}}
{{- if $root.Values.config.storage.s3.bucket }}
- name: QUIK_S3_BUCKET
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" $root }}, key: QUIK_S3_BUCKET}}
- name: QUIK_S3_REGION
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" $root }}, key: QUIK_S3_REGION}}
{{- if $root.Values.config.storage.s3.endpoint }}
- name: QUIK_S3_ENDPOINT
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" $root }}, key: QUIK_S3_ENDPOINT}}
{{- end }}
{{- end }}
{{ include "quikticket.databaseEnv" (dict "root" $root "role" (.role | default "direct")) }}
- name: QUIK_SESSION_SECRET
  valueFrom: {secretKeyRef: {name: {{ include "quikticket.secretName" $root }}, key: QUIK_SESSION_SECRET}}
{{ include "quikticket.optionalSecretEnv" $root }}
{{- end -}}
