{{- define "type_members" -}}
{{- $field := . -}}
{{- if eq $field.Name "metadata" -}}
Refer to Kubernetes API documentation for fields of `metadata`.
{{- else -}}
{{ markdownRenderFieldDoc $field.Doc }}
{{- end -}}
{{- end -}}

{{- /*
  field_default: the Default column. A field is required unless it carries
  an optional marker (controller-gen's own rule, given that every optional
  field in api/ carries one; metadata is required by the apiserver). A
  required field has no default by definition, so the cell says so rather
  than staying blank.
*/ -}}
{{- define "field_default" -}}
{{- $m := .Markers -}}
{{- $required := true -}}
{{- if or (index $m "optional") (index $m "k8s:optional") (index $m "kubebuilder:validation:Optional") }}{{ $required = false }}{{ end -}}
{{- if or (index $m "required") (index $m "k8s:required") (index $m "kubebuilder:validation:Required") (eq .Name "metadata") }}{{ $required = true }}{{ end -}}
{{- if .Default }}{{ markdownRenderDefault .Default }}{{ else if $required }}required{{ else }}none{{ end -}}
{{- end -}}

{{- /*
  field_validation: the Validation column. The processor's own entries
  (Minimum, MaxLength, Enum, ...) minus the Optional/Required pseudo-entries,
  followed by the message of each CEL rule on the field.
*/ -}}
{{- define "field_validation" -}}
{{- $n := 0 -}}
{{- range .Validation -}}
{{- if and (ne . "Optional: {}") (ne . "Required: {}") -}}
{{- if $n }}<br />{{ end }}{{ markdownRenderFieldDoc . }}{{ $n = 1 -}}
{{- end -}}
{{- end -}}
{{- range index .Markers "kubebuilder:validation:XValidation" -}}
{{- if $n }}<br />{{ end }}{{ markdownRenderFieldDoc .Message }}{{ $n = 1 -}}
{{- end -}}
{{- if not $n }}none{{ end -}}
{{- end -}}
