{{/*
portSuffix: ":<port>" when ingress.port is set (a local kind demo on a
non-default port), else "". Appended to every public URL the directory
hands out, so callers outside the cluster reach this ingress and no other.
*/}}
{{- define "statefs-directory.portSuffix" -}}
{{- with .Values.ingress.port }}:{{ . }}{{ end -}}
{{- end -}}

{{/*
fullname: the name every object of this chart is called after: the release
name, unless fullnameOverride says otherwise. A standalone install
(`helm install directory ...`) leaves it empty and gets "directory"; the
umbrella chart (deploy/charts/statefs) sets it, because a subchart shares
its parent's release name.
*/}}
{{- define "statefs-directory.fullname" -}}
{{- .Values.fullnameOverride | default .Release.Name -}}
{{- end -}}

{{/*
secretName: the one Secret the cluster's secrets are read from, or "" for
none (the default: each secret comes from its own setting, as before).
secrets.existingSecret wins (a Secret someone else manages); otherwise
secrets.name when secrets.create is on (the chart makes it, see
secrets.yaml). A per-key secretName (auth.secretName, vault.secretName,
consoleCredential.secretName) still wins over it for that key.
*/}}
{{- define "statefs-directory.secretName" -}}
{{- $s := .Values.secrets | default dict -}}
{{- if $s.existingSecret -}}
{{- $s.existingSecret -}}
{{- else if $s.create -}}
{{- $s.name | default "statefs-secrets" -}}
{{- end -}}
{{- end -}}

{{/*
consoleBasicAuthSecret: the Secret the operator console's Ingress checks
basic auth against: ingress.consoleBasicAuthSecret when set (made outside
the chart), else the chart's own when ingress.consoleBasicAuth.create is
on, else "" (no basic auth).
*/}}
{{- define "statefs-directory.consoleBasicAuthSecret" -}}
{{- if .Values.ingress.consoleBasicAuthSecret -}}
{{- .Values.ingress.consoleBasicAuthSecret -}}
{{- else if (.Values.ingress.consoleBasicAuth | default dict).create -}}
{{- printf "%s-console-basic-auth" (include "statefs-directory.fullname" .) -}}
{{- end -}}
{{- end -}}

{{/*
secretRef: an env var's valueFrom for one key of a Secret.
Call with (list <secret name> <key>).
*/}}
{{- define "statefs-directory.secretRef" -}}
valueFrom:
  secretKeyRef:
    name: {{ index . 0 }}
    key: {{ index . 1 }}
    optional: false
{{- end -}}
