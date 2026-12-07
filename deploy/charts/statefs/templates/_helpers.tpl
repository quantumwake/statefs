{{/*
existing: the data of a Secret already in the cluster, or an empty dict
(first install, or `helm template`, which cannot read the cluster). Call
with (list $ <name>). The generated Secrets below keep every key this
returns, so an upgrade never rotates them.
*/}}
{{- define "statefs.existing" -}}
{{- $ctx := index . 0 -}}
{{- toJson ((lookup "v1" "Secret" $ctx.Release.Namespace (index . 1)).data | default dict) -}}
{{- end -}}
