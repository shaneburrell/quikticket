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
{{- else if .Values.secret.create -}}
{{- printf "%s-secrets" (include "quikticket.fullname" .) -}}
{{- else -}}
{{- required "set secret.existingSecret (external-secrets output) or secret.create" .Values.secret.existingSecret -}}
{{- end -}}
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

{{/*
  Common app environment for api + worker (ConfigMap + Secret references).
  Nothing secret is inlined anywhere — the Secret lives on its own.
*/}}
{{- define "quikticket.appEnv" -}}
- name: QUIK_ENV
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" . }}, key: QUIK_ENV}}
- name: QUIK_LOG_LEVEL
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" . }}, key: QUIK_LOG_LEVEL}}
- name: QUIK_LOG_FORMAT
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" . }}, key: QUIK_LOG_FORMAT}}
- name: QUIK_PUBLIC_URL
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" . }}, key: QUIK_PUBLIC_URL}}
- name: QUIK_ALLOWED_ORIGINS
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" . }}, key: QUIK_ALLOWED_ORIGINS}}
- name: QUIK_MCP_ENABLED
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" . }}, key: QUIK_MCP_ENABLED}}
- name: QUIK_MCP_REQUIRE_TOKEN
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" . }}, key: QUIK_MCP_REQUIRE_TOKEN}}
- name: QUIK_WEBHOOK_ALLOW_PRIVATE
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" . }}, key: QUIK_WEBHOOK_ALLOW_PRIVATE}}
- name: QUIK_PASSWORD_RESET
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" . }}, key: QUIK_PASSWORD_RESET}}
- name: QUIK_OIDC_ENABLED
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" . }}, key: QUIK_OIDC_ENABLED}}
- name: QUIK_MFA_ENABLED
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" . }}, key: QUIK_MFA_ENABLED}}
- name: QUIK_AVATARS
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" . }}, key: QUIK_AVATARS}}
- name: QUIK_NOTIFY_PUSH
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" . }}, key: QUIK_NOTIFY_PUSH}}
- name: QUIK_NOTIFY_SMS
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" . }}, key: QUIK_NOTIFY_SMS}}
- name: QUIK_AUDIT_RETENTION_DAYS
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" . }}, key: QUIK_AUDIT_RETENTION_DAYS}}
- name: QUIK_AUTH_MAX_SESSIONS
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" . }}, key: QUIK_AUTH_MAX_SESSIONS}}
- name: QUIK_DB_MAX_CONNS
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" . }}, key: QUIK_DB_MAX_CONNS}}
- name: QUIK_RATE_RPS
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" . }}, key: QUIK_RATE_RPS}}
- name: QUIK_RATE_BURST
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" . }}, key: QUIK_RATE_BURST}}
- name: QUIK_RATE_IP_RPS
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" . }}, key: QUIK_RATE_IP_RPS}}
- name: QUIK_RATE_IP_BURST
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" . }}, key: QUIK_RATE_IP_BURST}}
- name: QUIK_STORAGE_DRIVER
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" . }}, key: QUIK_STORAGE_DRIVER}}
- name: QUIK_AUTO_MIGRATE
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" . }}, key: QUIK_AUTO_MIGRATE}}
{{- if .Values.config.storage.s3.bucket }}
- name: QUIK_S3_BUCKET
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" . }}, key: QUIK_S3_BUCKET}}
- name: QUIK_S3_REGION
  valueFrom: {configMapKeyRef: {name: {{ include "quikticket.fullname" . }}, key: QUIK_S3_REGION}}
{{- end }}
- name: QUIK_DATABASE_URL
  valueFrom: {secretKeyRef: {name: {{ include "quikticket.secretName" . }}, key: QUIK_DATABASE_URL}}
- name: QUIK_SESSION_SECRET
  valueFrom: {secretKeyRef: {name: {{ include "quikticket.secretName" . }}, key: QUIK_SESSION_SECRET}}
{{- end -}}
