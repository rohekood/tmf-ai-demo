{{- define "service-activation.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "service-activation.fullname" -}}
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

{{- define "service-activation.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{ include "service-activation.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{- define "service-activation.selectorLabels" -}}
app.kubernetes.io/name: {{ include "service-activation.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/* The ConfigMap holding the NMS templates: the one rendered from env.nms.templates, else the named one. */}}
{{- define "service-activation.nmsTemplatesConfigMap" -}}
{{- if .Values.env.nms.templates -}}
{{- printf "%s-nms-templates" (include "service-activation.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- required "env.nms.templates or env.nms.templatesConfigMap is required with env.nms.url" .Values.env.nms.templatesConfigMap -}}
{{- end -}}
{{- end }}

{{/*
The mock NMS configures nothing on a real network: the service refuses it with APP_ENV=production or
prod (as resource-allocation refuses its stand-in inventory), so the chart refuses to render it
there unless env.mockNms.allow is "true", and refuses the failure hooks in production always.
*/}}
{{- define "service-activation.checkMock" -}}
{{- if has (lower (trim (default "" .Values.env.appEnv))) (list "production" "prod") }}
{{- if not .Values.env.nms.url }}
{{- if ne (toString .Values.env.mockNms.allow) "true" }}
{{- fail "env.appEnv=production with no env.nms.url runs the mock NMS, which configures nothing on a real network and which the service refuses: set env.nms.url (and its templates), or env.mockNms.allow=\"true\" to run the mock knowingly" }}
{{- end }}
{{- end }}
{{- if or .Values.env.mockNms.failApply .Values.env.mockNms.failTest .Values.env.mockNms.failRollback }}
{{- fail "env.mockNms.failApply, failTest and failRollback are test hooks, refused by the service with env.appEnv=production" }}
{{- end }}
{{- end }}
{{- end }}
