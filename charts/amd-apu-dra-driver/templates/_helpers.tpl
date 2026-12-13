{{- define "amd-apu-dra-driver.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "amd-apu-dra-driver.fullname" -}}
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

{{- define "amd-apu-dra-driver.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
app.kubernetes.io/name: {{ include "amd-apu-dra-driver.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{- define "amd-apu-dra-driver.selectorLabels" -}}
app.kubernetes.io/name: {{ include "amd-apu-dra-driver.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "amd-apu-dra-driver.image" -}}
{{- $tag := default (printf "v%s" .Chart.AppVersion) .Values.image.tag -}}
{{- if .Values.image.digest -}}
{{- printf "%s:%s@%s" .Values.image.repository $tag .Values.image.digest -}}
{{- else -}}
{{- printf "%s:%s" .Values.image.repository $tag -}}
{{- end -}}
{{- end -}}

{{- define "amd-apu-dra-driver.webhookSecretName" -}}
{{- if .Values.controller.webhook.tlsSecretName -}}
{{- .Values.controller.webhook.tlsSecretName -}}
{{- else -}}
{{- printf "%s-webhook-tls" (include "amd-apu-dra-driver.fullname" .) -}}
{{- end -}}
{{- end -}}

{{- define "amd-apu-dra-driver.webhookIssuerName" -}}
{{- if .Values.controller.webhook.certManager.issuerName -}}
{{- .Values.controller.webhook.certManager.issuerName -}}
{{- else -}}
{{- printf "%s-selfsigned-issuer" (include "amd-apu-dra-driver.fullname" .) -}}
{{- end -}}
{{- end -}}
