{{- /*
  A copy of crd-ref-docs' embedded markdown type template with two changes
  to the field table, both in hack/crd-ref-docs-templates/type_members.tpl:

    - the Default column reads the marker value, or "required" for a field
      the apiserver refuses to fill in, or "none" -- never blank;
    - the Validation column drops the "Optional: {}" noise and gains the
      message of every CEL rule (+kubebuilder:validation:XValidation),
      which the upstream processor skips as "long and difficult to read"
      but which is where immutability and path rules live.

  Type-level CEL rules are listed under "_Validation:_" for the same
  reason. Everything else -- the heading levels, the "_Appears in:_" list,
  the "### Resource Types" list in gv_details.tpl -- is byte for byte the
  upstream shape, because hack/splitapidocs walks it.
*/ -}}
{{- define "type" -}}
{{- $type := . -}}
{{- if markdownShouldRenderType $type -}}

#### {{ $type.Name }}

{{ if $type.IsAlias }}_Underlying type:_ _{{ markdownRenderTypeLink $type.UnderlyingType  }}_{{ end }}

{{ $type.Doc }}

{{ $rules := index $type.Markers "kubebuilder:validation:XValidation" -}}
{{ if or $type.Validation $rules -}}
_Validation:_
{{- range $type.Validation }}
{{- if and (ne . "Optional: {}") (ne . "Required: {}") }}
- {{ . }}
{{- end }}
{{- end }}
{{- range $rules }}
- {{ markdownRenderFieldDoc .Message }}
{{- end }}
{{- end }}

{{ if $type.References -}}
_Appears in:_
{{- range $type.SortedReferences }}
- {{ markdownRenderTypeLink . }}
{{- end }}
{{- end }}

{{ if $type.Members -}}
| Field | Description | Default | Validation |
| --- | --- | --- | --- |
{{ if $type.GVK -}}
| `apiVersion` _string_ | `{{ $type.GVK.Group }}/{{ $type.GVK.Version }}` | required | fixed value |
| `kind` _string_ | `{{ $type.GVK.Kind }}` | required | fixed value |
{{ end -}}

{{ range $type.Members -}}
| `{{ .Name  }}` _{{ markdownRenderType .Type }}_ | {{ template "type_members" . }} | {{ template "field_default" . }} | {{ template "field_validation" . }} |
{{ end -}}

{{ end -}}

{{ if $type.EnumValues -}}
| Field | Description |
| --- | --- |
{{ range $type.EnumValues -}}
| `{{ .Name }}` | {{ markdownRenderFieldDoc .Doc }} |
{{ end -}}
{{ end -}}


{{- end -}}
{{- end -}}
