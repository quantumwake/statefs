package directory_test

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The disruption budget of the directory pods (OPS-11), from `helm
// template`. The template uses Helm's own functions (kindIs, include), so the
// test renders with helm and does not copy those functions. The budget must
// select exactly the pods of the directory Deployment, and no other
// Deployment of the chart (the query service, the consoles) has one.

// secrets are the values with which the chart renders alone.
var secrets = []string{"secrets.create=true", "ingress.consoleBasicAuth.create=true"}

type object struct {
	Kind     string
	Metadata struct{ Name string }
	Spec     struct {
		MaxUnavailable any `yaml:"maxUnavailable"`
		MinAvailable   any `yaml:"minAvailable"`
		Selector       struct {
			MatchLabels map[string]string `yaml:"matchLabels"`
		}
		Template struct {
			Metadata struct{ Labels map[string]string }
		}
	}
}

// helmTemplate renders the chart in this directory as release "d" with
// secrets and sets. Without helm, the test stops in CI and is skipped
// elsewhere.
func helmTemplate(t *testing.T, sets ...string) ([]object, error) {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("helm is not on PATH: the Go job of CI installs it")
		}
		t.Skip("helm is not on PATH")
	}

	args := []string{"template", "d", ".", "-n", "statefs"}
	for _, s := range append(append([]string{}, secrets...), sets...) {
		// A set that starts with "--" is a flag, for example --set-json: a
		// plain --set reads 1.5 as a string, --set-json as a number.
		if strings.HasPrefix(s, "--") {
			args = append(args, s)
			continue
		}
		args = append(args, "--set", s)
	}

	var out, stderr bytes.Buffer
	cmd := exec.Command("helm", args...)
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		return nil, errors.New(stderr.String())
	}

	var objects []object
	dec := yaml.NewDecoder(&out)
	for {
		var o object
		err := dec.Decode(&o)
		if errors.Is(err, io.EOF) {
			return objects, nil
		}
		if err != nil {
			t.Fatal(err)
		}
		if o.Kind != "" {
			objects = append(objects, o)
		}
	}
}

func budgetsAndDeployments(t *testing.T, sets ...string) (budgets []object, deployments map[string]object) {
	t.Helper()
	objects, err := helmTemplate(t, sets...)
	if err != nil {
		t.Fatalf("helm template %v: %v", sets, err)
	}

	deployments = map[string]object{}
	for _, o := range objects {
		switch o.Kind {
		case "PodDisruptionBudget":
			budgets = append(budgets, o)
		case "Deployment":
			deployments[o.Metadata.Name] = o
		}
	}

	return budgets, deployments
}

// selectsPods returns why budget does not select exactly the pods of
// workload, or "" when it does.
func selectsPods(budget, workload object) string {
	if len(budget.Spec.Selector.MatchLabels) == 0 {
		return "the budget " + budget.Metadata.Name + " has no selector"
	}
	if !reflect.DeepEqual(budget.Spec.Selector, workload.Spec.Selector) {
		return "the budget " + budget.Metadata.Name + " and " + workload.Metadata.Name + " select different pods"
	}
	for k, v := range budget.Spec.Selector.MatchLabels {
		if workload.Spec.Template.Metadata.Labels[k] != v {
			return "the budget " + budget.Metadata.Name + " misses the pods of " + workload.Metadata.Name
		}
	}
	if budget.Spec.MinAvailable != nil {
		return "the budget " + budget.Metadata.Name + " sets minAvailable"
	}

	return ""
}

func TestPDBTheDirectoryHasOneBudget(t *testing.T) {
	budgets, deployments := budgetsAndDeployments(t)
	if len(budgets) != 1 || budgets[0].Metadata.Name != "d" {
		t.Fatalf("budgets %v, want one named d", budgets)
	}
	if budgets[0].Spec.MaxUnavailable != 1 {
		t.Fatalf("maxUnavailable %v, want 1", budgets[0].Spec.MaxUnavailable)
	}
	if why := selectsPods(budgets[0], deployments["d"]); why != "" {
		t.Fatal(why)
	}

	// The budget must not also hold the pods of another Deployment.
	for name, other := range deployments {
		if name != "d" && selectsPods(budgets[0], other) == "" {
			t.Fatalf("the budget also selects the pods of %s", name)
		}
	}
}

func TestPDBDirectoryValues(t *testing.T) {
	for _, unset := range []string{"disruptionBudget=null", "disruptionBudget.maxUnavailable=null"} {
		budgets, _ := budgetsAndDeployments(t, unset)
		if len(budgets) != 1 || budgets[0].Spec.MaxUnavailable != 1 {
			t.Fatalf("with %s: budgets %v, want one with maxUnavailable 1", unset, budgets)
		}
	}

	budgets, _ := budgetsAndDeployments(t, "disruptionBudget.maxUnavailable=2")
	if len(budgets) != 1 || budgets[0].Spec.MaxUnavailable != 2 {
		t.Fatalf("with 2: budgets %v", budgets)
	}

	if budgets, _ := budgetsAndDeployments(t, "disruptionBudget.maxUnavailable=0"); len(budgets) != 0 {
		t.Fatalf("with 0: budgets %v, want none", budgets)
	}

	for _, bad := range []string{"-1", "1.5", "one", "true", "--set-json=disruptionBudget.maxUnavailable=1.5"} {
		_, err := helmTemplate(t, valueSet(bad))
		if err == nil {
			t.Fatalf("maxUnavailable=%s rendered", bad)
		}
		if !strings.Contains(err.Error(), "disruptionBudget.maxUnavailable") {
			t.Fatalf("maxUnavailable=%s: %v", bad, err)
		}
	}
}

// TestPDBDirectorySelectorCheckFindsAWrongSelector proves that selectsPods
// fails for a budget that selects other pods, or no pods.
func TestPDBDirectorySelectorCheckFindsAWrongSelector(t *testing.T) {
	budgets, deployments := budgetsAndDeployments(t)
	budget, directory := budgets[0], deployments["d"]

	other := budget
	other.Spec.Selector.MatchLabels = map[string]string{"app": "d-query"}
	none := budget
	none.Spec.Selector.MatchLabels = nil
	withMin := budget
	withMin.Spec.MinAvailable = 1

	for name, b := range map[string]object{"the query pods": other, "no selector": none, "minAvailable": withMin} {
		if selectsPods(b, directory) == "" {
			t.Fatalf("%s: the check passed", name)
		}
	}
}

// valueSet gives the set for a bad value: a flag as it is, else a --set.
func valueSet(bad string) string {
	if strings.HasPrefix(bad, "--") {
		return bad
	}

	return "disruptionBudget.maxUnavailable=" + bad
}
