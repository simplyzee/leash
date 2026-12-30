{{- define "leash.name" -}}
{{- .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "leash.fullname" -}}
{{- if contains .Chart.Name .Release.Name -}}
{{- .Release.Name | trunc 55 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 55 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "leash.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" }}
app.kubernetes.io/part-of: leash
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- with .Values.commonLabels }}
{{ toYaml . }}
{{- end }}
{{- end -}}

{{/* Controller */}}
{{- define "leash.controller.name" -}}{{ include "leash.fullname" . }}-controller-manager{{- end -}}
{{- define "leash.controller.selectorLabels" -}}
app.kubernetes.io/name: {{ include "leash.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: controller
{{- end -}}

{{/* Gateway. The operator selects gateway pods by the name label alone, so it
must be unique to this release. */}}
{{- define "leash.gateway.name" -}}{{ include "leash.fullname" . }}-gateway{{- end -}}
{{- define "leash.gateway.selectorLabels" -}}
app.kubernetes.io/name: {{ include "leash.gateway.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: gateway
{{- end -}}
{{/* Web UI */}}
{{- define "leash.webui.name" -}}{{ include "leash.fullname" . }}-webui{{- end -}}
{{- define "leash.webui.selectorLabels" -}}
app.kubernetes.io/name: {{ include "leash.webui.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: webui
{{- end -}}
{{- define "leash.gateway.secretName" -}}
{{- if .Values.gateway.credentials.existingSecret -}}
{{- .Values.gateway.credentials.existingSecret -}}
{{- else if .Values.gateway.credentials.values -}}
{{- include "leash.gateway.name" . }}-credentials
{{- end -}}
{{- end -}}

{{- define "leash.image" -}}
{{- printf "%s:%s" .Values.image.repository (default .Chart.AppVersion .Values.image.tag) -}}
{{- end -}}
