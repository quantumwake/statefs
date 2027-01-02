package group_test

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The disruption budgets of the group chart (OPS-11), from `helm template`.
// The template uses Helm's own functions (omit, mergeOverwrite, kindIs), so
// the test renders with helm and does not copy those functions. A budget
// must select exactly the member pods of its StatefulSet: a budget that
// selects nothing, or another group, fails.

// object is the part of a rendered object that the budget tests read.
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

// helmTemplate renders the chart in this directory as release with sets.
// Without helm, the test stops in CI and is skipped elsewhere.
func helmTemplate(t *testing.T, release string, sets ...string) ([]object, error) {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("helm is not on PATH: the Go job of CI installs it")
		}
		t.Skip("helm is not on PATH")
	}

	args := []string{"template", release, ".", "-n", "statefs"}
	for _, s := range sets {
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

func mustRender(t *testing.T, release string, sets ...string) []object {
	t.Helper()
	objects, err := helmTemplate(t, release, sets...)
	if err != nil {
		t.Fatalf("helm template %v: %v", sets, err)
	}

	return objects
}

func ofKind(objects []object, kind string) map[string]object {
	byName := map[string]object{}
	for _, o := range objects {
		if o.Kind == kind {
			byName[o.Metadata.Name] = o
		}
	}

	return byName
}

func names(byName map[string]object) []string {
	var out []string
	for n := range byName {
		out = append(out, n)
	}

	sort.Strings(out)
	return out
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

func TestPDBOneReleasePerGroupAsInProduction(t *testing.T) {
	// Production installs this chart four times, one release per group.
	for _, group := range []string{"group-a", "group-b", "group-c", "group-d"} {
		t.Run(group, func(t *testing.T) {
			objects := mustRender(t, group, "clusterToken=t")
			budgets := ofKind(objects, "PodDisruptionBudget")
			if got := names(budgets); !reflect.DeepEqual(got, []string{group}) {
				t.Fatalf("budgets %v, want [%s]", got, group)
			}
			if budgets[group].Spec.MaxUnavailable != 1 {
				t.Fatalf("maxUnavailable %v, want 1", budgets[group].Spec.MaxUnavailable)
			}
			if why := selectsPods(budgets[group], ofKind(objects, "StatefulSet")[group]); why != "" {
				t.Fatal(why)
			}
		})
	}
}

func TestPDBEachGroupOfAListHasItsOwnBudget(t *testing.T) {
	groups := []string{"group-a", "group-b", "group-c", "group-d"}
	sets := []string{"clusterToken=t", "groups[2].disruptionBudget.maxUnavailable=2"}
	for i, g := range groups {
		sets = append(sets, "groups["+strconv.Itoa(i)+"].name="+g)
	}

	objects := mustRender(t, "statefs", sets...)
	budgets := ofKind(objects, "PodDisruptionBudget")
	statefulSets := ofKind(objects, "StatefulSet")
	if got := names(budgets); !reflect.DeepEqual(got, groups) {
		t.Fatalf("budgets %v, want %v", got, groups)
	}

	for _, g := range groups {
		if why := selectsPods(budgets[g], statefulSets[g]); why != "" {
			t.Fatal(why)
		}
		want := 1
		if g == "group-c" {
			want = 2
		}
		if budgets[g].Spec.MaxUnavailable != want {
			t.Fatalf("%s: maxUnavailable %v, want %d", g, budgets[g].Spec.MaxUnavailable, want)
		}
	}
}

func TestPDBNoValueIsOne(t *testing.T) {
	for _, unset := range []string{"disruptionBudget=null", "disruptionBudget.maxUnavailable=null"} {
		budgets := ofKind(mustRender(t, "statefs", "clusterToken=t", unset), "PodDisruptionBudget")
		if len(budgets) != 1 || budgets["statefs"].Spec.MaxUnavailable != 1 {
			t.Fatalf("with %s: budgets %v, want one with maxUnavailable 1", unset, budgets)
		}
	}
}

func TestPDBZeroRendersNoBudget(t *testing.T) {
	objects := mustRender(t, "statefs", "clusterToken=t", "groups[0].name=group-a", "groups[1].name=group-b",
		"groups[1].disruptionBudget.maxUnavailable=0")
	if got := names(ofKind(objects, "PodDisruptionBudget")); !reflect.DeepEqual(got, []string{"group-a"}) {
		t.Fatalf("budgets %v, want [group-a]", got)
	}

	objects = mustRender(t, "statefs", "clusterToken=t", "disruptionBudget.maxUnavailable=0")
	if got := ofKind(objects, "PodDisruptionBudget"); len(got) != 0 {
		t.Fatalf("budgets %v, want none", names(got))
	}
}

func TestPDBValueThatIsNotAWholeNumberFailsTheRender(t *testing.T) {
	for _, bad := range []string{"-1", "1.5", "one", "true", "--set-json=disruptionBudget.maxUnavailable=1.5"} {
		_, err := helmTemplate(t, "statefs", "clusterToken=t", valueSet(bad))
		if err == nil {
			t.Fatalf("maxUnavailable=%s rendered", bad)
		}
		if !strings.Contains(err.Error(), "disruptionBudget.maxUnavailable") {
			t.Fatalf("maxUnavailable=%s: %v", bad, err)
		}
	}
}

// TestPDBSelectorCheckFindsAWrongSelector proves that selectsPods fails
// for a budget that selects other pods, or no pods.
func TestPDBSelectorCheckFindsAWrongSelector(t *testing.T) {
	objects := mustRender(t, "group-a", "clusterToken=t")
	budget := ofKind(objects, "PodDisruptionBudget")["group-a"]
	set := ofKind(objects, "StatefulSet")["group-a"]

	other := budget
	other.Spec.Selector.MatchLabels = map[string]string{"app": "group-b"}
	none := budget
	none.Spec.Selector.MatchLabels = nil
	podsDiffer := set
	podsDiffer.Spec.Template.Metadata.Labels = map[string]string{"app": "another"}
	withMin := budget
	withMin.Spec.MinAvailable = 1

	for name, c := range map[string][2]object{
		"another group": {other, set}, "no selector": {none, set},
		"pods with other labels": {budget, podsDiffer}, "minAvailable": {withMin, set},
	} {
		if selectsPods(c[0], c[1]) == "" {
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
