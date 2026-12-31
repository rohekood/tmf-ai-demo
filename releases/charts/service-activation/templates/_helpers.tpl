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
