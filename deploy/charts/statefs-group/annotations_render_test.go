package group_test

import (
	"os"
	"reflect"
	"strings"
	"testing"
	"text/template"

	"gopkg.in/yaml.v3"
)

// TestMemberPodAnnotationsRender renders the metadata of the member pods. An
// empty value leaves the field off, which is the chart's render before the
// value came. A value that is set arrives as strings, also "false".
func TestMemberPodAnnotationsRender(t *testing.T) {
	body, err := os.ReadFile("templates/group.yaml")
	if err != nil {
		t.Fatal(err)
	}

	const start, end = "  template:\n    metadata:\n", "    spec:\n"
	text := string(body)
	from := strings.Index(text, start)
	if from < 0 {
		t.Fatal("group.yaml has no pod template")
	}

	to := strings.Index(text[from:], end)
	if to < 0 {
		t.Fatal("group.yaml has no spec after the pod metadata")
	}

	fragment := `{{- $v := .Values }}{{ $app := "group-a" }}` + text[from:from+to+len(end)]
	render := func(annotations any) string {
		t.Helper()
		tpl, err := template.New("group").Funcs(template.FuncMap{"toYaml": toYAML, "nindent": nindent}).Parse(fragment)
		if err != nil {
			t.Fatal(err)
		}

		var b strings.Builder
		if err := tpl.Execute(&b, map[string]any{"Values": map[string]any{"podAnnotations": annotations}}); err != nil {
			t.Fatal(err)
		}

		return b.String()
	}

	const before = "  template:\n    metadata:\n      labels:\n        app: group-a\n    spec:\n"
	for _, empty := range []any{nil, map[string]any{}} {
		if got := render(empty); got != before {
			t.Fatalf("with %v:\n%q\nwant:\n%q", empty, got, before)
		}
	}

	want := map[string]any{"cluster-autoscaler.kubernetes.io/safe-to-evict": "false", "example.com/note": "a: b"}
	var out struct {
		Template struct {
			Metadata struct {
				Labels, Annotations map[string]any
			}
		}
	}
	if err := yaml.Unmarshal([]byte(render(want)+"      x: y\n"), &out); err != nil {
		t.Fatal(err)
	}

	if !reflect.DeepEqual(out.Template.Metadata.Annotations, want) {
		t.Fatalf("annotations %#v, want %#v", out.Template.Metadata.Annotations, want)
	}

	if out.Template.Metadata.Labels["app"] != "group-a" {
		t.Fatalf("labels %v", out.Template.Metadata.Labels)
	}

	values, err := os.ReadFile("values.yaml")
	if err != nil {
		t.Fatal(err)
	}

	var defaults struct {
		PodAnnotations map[string]string `yaml:"podAnnotations"`
	}
	if err := yaml.Unmarshal(values, &defaults); err != nil {
		t.Fatal(err)
	}

	if defaults.PodAnnotations == nil || len(defaults.PodAnnotations) != 0 {
		t.Fatalf("values.yaml: podAnnotations is %v, want {}", defaults.PodAnnotations)
	}
}

// toYAML and nindent do what Helm's functions of these names do.
func toYAML(v any) (string, error) {
	out, err := yaml.Marshal(v)
	return strings.TrimSuffix(string(out), "\n"), err
}

func nindent(spaces int, text string) string {
	pad := strings.Repeat(" ", spaces)
	return "\n" + pad + strings.ReplaceAll(text, "\n", "\n"+pad)
}
