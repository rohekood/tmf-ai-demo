{{- define "customer-engagement.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "customer-engagement.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{- define "customer-engagement.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{ include "customer-engagement.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{- define "customer-engagement.selectorLabels" -}}
app.kubernetes.io/name: {{ include "customer-engagement.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Notification channel env. Empty or "log" renders NOTIFICATION_CHANNEL=log only; "smtp" needs
smtp.addr and smtp.from, and the password is read only through a secretKeyRef.
*/}}
{{- define "customer-engagement.notificationEnv" -}}
{{- $ch := default "log" .Values.notificationChannel -}}
{{- if not (has $ch (list "log" "smtp")) -}}
{{- fail (printf "notificationChannel must be \"log\" or \"smtp\", got %q" $ch) -}}
{{- end -}}
- name: NOTIFICATION_CHANNEL
  value: {{ $ch | quote }}
{{- if eq $ch "smtp" }}
{{- if or (not .Values.smtp.addr) (not .Values.smtp.from) }}
{{- fail "notificationChannel=smtp needs smtp.addr (host:port) and smtp.from (sender e-mail address)" }}
{{- end }}
- name: SMTP_ADDR
  value: {{ .Values.smtp.addr | quote }}
- name: SMTP_FROM
  value: {{ .Values.smtp.from | quote }}
{{- with .Values.smtp.username }}
- name: SMTP_USERNAME
  value: {{ . | quote }}
{{- end }}
{{- with .Values.smtp.tls }}
- name: SMTP_TLS
  value: {{ . | quote }}
{{- end }}
{{- if .Values.smtp.passwordSecret.name }}
{{- if not .Values.smtp.passwordSecret.key }}
{{- fail "smtp.passwordSecret.key is required with smtp.passwordSecret.name" }}
{{- end }}
- name: SMTP_PASSWORD
  valueFrom:
    secretKeyRef:
      name: {{ .Values.smtp.passwordSecret.name }}
      key: {{ .Values.smtp.passwordSecret.key }}
{{- end }}
{{- end }}
{{- end -}}
