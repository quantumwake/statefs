package directory_test

import (
	"os"
	"strings"
	"testing"
	"text/template"
)

// TestDirectoryStrategyRender renders the directory Deployment's strategy
// fragment. An empty value leaves the field off, which is the chart's
// render today. Recreate and RollingUpdate name the field. Any other
// value refuses to render.
func TestDirectoryStrategyRender(t *testing.T) {
	body, err := os.ReadFile("templates/directory.yaml")
	if err != nil {
		t.Fatal(err)
	}

	const start, end = "  replicas: {{ .Values.replicas }}\n", "  selector:\n"
	text := string(body)
	from := strings.Index(text, start)
	if from < 0 {
		t.Fatal("directory.yaml has no replicas line")
	}

	to := strings.Index(text[from+len(start):], end)
	if to < 0 {
		t.Fatal("directory.yaml has no selector after replicas")
	}

	to += from + len(start)

	fragment := string(body)[from : to+len(end)]
	render := func(strategy string) (string, error) {
		t.Helper()
		tpl, err := template.New("directory").Funcs(template.FuncMap{
			"fail": func(msg string) (string, error) { return "", errStrategy(msg) },
		}).Parse(fragment)
		if err != nil {
			return "", err
		}

		var b strings.Builder
		err = tpl.Execute(&b, map[string]any{"Values": map[string]any{"replicas": 2, "strategy": strategy}})
		return b.String(), err
	}

	got, err := render("")
	if err != nil {
		t.Fatal(err)
	}

	const today = "  replicas: 2\n  selector:\n"
	if got != today {
		t.Fatalf("default render:\n%q\nwant:\n%q", got, today)
	}

	for _, strategy := range []string{"Recreate", "RollingUpdate"} {
		got, err = render(strategy)
		if err != nil {
			t.Fatal(err)
		}

		want := "  replicas: 2\n  strategy:\n    type: " + strategy + "\n  selector:\n"
		if got != want {
			t.Fatalf("%s render:\n%q\nwant:\n%q", strategy, got, want)
		}
	}

	if _, err = render("recreate"); err == nil || !strings.Contains(err.Error(), "Recreate or RollingUpdate") {
		t.Fatalf("a bad strategy: %v", err)
	}

	values, err := os.ReadFile("values.yaml")
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(values), "strategy: \"\"") {
		t.Fatal("values.yaml does not default strategy to empty")
	}

	if !strings.Contains(string(values), "podAnnotations: {}") {
		t.Fatal("values.yaml does not default podAnnotations to empty")
	}

	if !strings.Contains(text, ".Values.podAnnotations") {
		t.Fatal("directory.yaml does not render podAnnotations")
	}
}

type errStrategy string

func (e errStrategy) Error() string { return string(e) }
