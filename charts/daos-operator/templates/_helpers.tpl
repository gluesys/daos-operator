{{/*
SPDX-License-Identifier: Apache-2.0
Copyright 2026 Gluesys Co., Ltd.
*/}}
{{- define "daos-operator.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "daos-operator.fullname" -}}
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

{{- define "daos-operator.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
app.kubernetes.io/name: {{ include "daos-operator.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{- define "daos-operator.selectorLabels" -}}
app.kubernetes.io/name: {{ include "daos-operator.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
control-plane: controller-manager
{{- end -}}

{{- define "daos-operator.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "daos-operator.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{- define "daos-operator.image" -}}
{{- printf "%s:%s" .Values.image.repository (include "daos-operator.tag" (list .Values.image.tag .Chart.AppVersion "image.tag")) -}}
{{- end -}}

{{/*
An image tag that YAML or --set read as a number (an all-digit commit hash such as 17519342) would
render as "%!s(float64=1.7519342e+07)", and a leading zero would already be lost. Refuse it.
Usage: include "daos-operator.tag" (list .Values.image.tag .Chart.AppVersion "image.tag")
*/}}
{{- define "daos-operator.tag" -}}
{{- $tag := index . 0 | default (index . 1) -}}
{{- if or (kindIs "float64" $tag) (kindIs "int64" $tag) (kindIs "int" $tag) -}}
{{- fail (printf "%s=%v was read as a number; quote it in values (tag: \"...\") or use --set-string" (index . 2) $tag) -}}
{{- end -}}
{{- $tag -}}
{{- end -}}

{{/*
hostprep image the operator uses when DaosSystem.spec.images.hostPrep is empty:
hostprep.defaultImage, else daos-hostprep next to the operator image with the same tag
(ghcr.io/gluesys/daos-hostprep:<appVersion> for the public chart). The operator's own
built-in default is an internal registry, so a public install failed to pull it (#15).
*/}}
{{- define "daos-operator.hostprepImage" -}}
{{- if .Values.hostprep.defaultImage -}}
{{- .Values.hostprep.defaultImage -}}
{{- else -}}
{{- printf "%s/daos-hostprep:%s" (dir .Values.image.repository) (include "daos-operator.tag" (list .Values.image.tag .Chart.AppVersion "image.tag")) -}}
{{- end -}}
{{- end -}}

{{/*
Environment of the pods that run a DAOS client against the node agent (hostMounts, vLLM);
the argument is the entry's extraEnv. With spec.clientAgent.telemetry on, the agent tells its
clients to publish metrics in SysV shared memory and to leave the segments for it to remove. It
runs in the host's IPC namespace and these pods do not, so it can neither read nor remove them:
every daos or dfuse process would leave some behind until the pod's IPC namespace is full
(shmmni, 4096). 0 keeps the client from registering. A client never overrides a variable that is
already set. Left out when extraEnv names it: the entry's own value wins, with no duplicate.
*/}}
{{- define "daos-operator.clientMetricsEnv" -}}
{{- $set := false -}}
{{- range . }}{{ if eq (.name | toString) "D_CLIENT_METRICS_REGISTER" }}{{ $set = true }}{{ end }}{{ end -}}
{{- if not $set -}}
- {name: D_CLIENT_METRICS_REGISTER, value: "0"}
{{- end -}}
{{- end -}}
