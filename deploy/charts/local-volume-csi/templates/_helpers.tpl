{{/* Names and labels only. No resource logic belongs in this file. */}}

{{- define "local-volume-csi.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "local-volume-csi.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s" (include "local-volume-csi.name" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "local-volume-csi.labels" -}}
app.kubernetes.io/name: {{ include "local-volume-csi.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end -}}

{{- define "local-volume-csi.controllerSelectorLabels" -}}
app.kubernetes.io/name: {{ include "local-volume-csi.name" . }}
app.kubernetes.io/component: controller
{{- end -}}

{{- define "local-volume-csi.nodeSelectorLabels" -}}
app.kubernetes.io/name: {{ include "local-volume-csi.name" . }}
app.kubernetes.io/component: node
{{- end -}}
