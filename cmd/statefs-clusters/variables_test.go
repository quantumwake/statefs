package main

// The guard against drift between deploy/terraform/<cloud>/variables.tf
// and the setup. It reads variables.tf with a small scan (not a full HCL
// parser): the variable blocks, their type, and their default. It fails
// when
//
//   - a variable, or an attribute of an object variable, has no question
//     in questions.go and no secret in secrets.go;
//   - a question or a secret names an input that variables.tf does not
//     have (for that cloud);
//   - a question's default differs from the default in variables.tf;
//   - a rendered tfvars file misses a variable that has an answer.

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// tfVar is one variable block, or one attribute of an object type.
type tfVar struct {
	Default    string // the default expression, as written
	HasDefault bool
	Attrs      map[string]tfVar // attributes of an object type
}

// scanVariables returns the variable blocks of a .tf file by name.
func scanVariables(src string) (map[string]tfVar, error) {
	out := map[string]tfVar{}
	items, err := topItems(src)
	if err != nil {
		return nil, err
	}
	for _, it := range items {
		f := strings.Fields(it.head)
		if len(f) != 2 || f[0] != "variable" || it.body == "" {
			continue
		}
		name, err := strconv.Unquote(f[1])
		if err != nil {
			return nil, fmt.Errorf("variable %s: %v", f[1], err)
		}
		attrs, err := topItems(it.body)
		if err != nil {
			return nil, fmt.Errorf("variable %s: %v", name, err)
		}
		v := tfVar{}
		for _, a := range attrs {
			switch a.head {
			case "default":
				v.Default, v.HasDefault = a.expr, true
			case "type":
				if v.Attrs, err = objectAttrs(a.expr); err != nil {
					return nil, fmt.Errorf("variable %s type: %v", name, err)
				}
			}
		}
		out[name] = v
	}
	return out, nil
}

// item is one top-level element of an HCL body: an attribute
// (head = expr) or a block (head { body }).
type item struct {
	head string
	expr string
	body string
}

// topItems splits a body into its top-level attributes and blocks. It
// skips comments, strings and heredocs, so a brace inside them does not
// count.
func topItems(src string) ([]item, error) {
	var items []item
	i := 0
	n := len(src)
	for i < n {
		// Skip blanks, separators and comments.
		switch {
		case src[i] == ' ' || src[i] == '\t' || src[i] == '\n' || src[i] == '\r' || src[i] == ',':
			i++
			continue
		case src[i] == '#' || strings.HasPrefix(src[i:], "//"):
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		case strings.HasPrefix(src[i:], "/*"):
			end := strings.Index(src[i+2:], "*/")
			if end < 0 {
				return nil, fmt.Errorf("open comment")
			}
			i += end + 4
			continue
		}
		// The head runs to "=" (an attribute) or "{" (a block).
		start := i
		for i < n && src[i] != '=' && src[i] != '{' && src[i] != '\n' {
			if src[i] == '"' {
				j, err := skipString(src, i)
				if err != nil {
					return nil, err
				}
				i = j
				continue
			}
			i++
		}
		if i >= n || src[i] == '\n' {
			return nil, fmt.Errorf("no = or { after %q", strings.TrimSpace(src[start:i]))
		}
		head := strings.TrimSpace(src[start:i])
		if src[i] == '{' {
			end, err := matchClose(src, i)
			if err != nil {
				return nil, err
			}
			items = append(items, item{head: head, body: src[i+1 : end]})
			i = end + 1
			continue
		}
		// An attribute: the expression runs to the end of the line at
		// depth 0 (brackets may span lines).
		i++
		es := i
		depth := 0
		for i < n {
			c := src[i]
			if c == '"' {
				j, err := skipString(src, i)
				if err != nil {
					return nil, err
				}
				i = j
				continue
			}
			if strings.HasPrefix(src[i:], "<<") {
				j, err := skipHeredoc(src, i)
				if err != nil {
					return nil, err
				}
				i = j
				continue
			}
			if c == '#' {
				for i < n && src[i] != '\n' {
					i++
				}
				continue
			}
			if strings.ContainsRune("([{", rune(c)) {
				depth++
			}
			if strings.ContainsRune(")]}", rune(c)) {
				depth--
			}
			if depth == 0 && (c == '\n' || c == ',') {
				break
			}
			if depth < 0 {
				return nil, fmt.Errorf("unbalanced %q", src[es:i])
			}
			i++
		}
		items = append(items, item{head: head, expr: strings.TrimSpace(src[es:i])})
	}
	return items, nil
}

// skipString returns the index after the string that starts at i.
func skipString(src string, i int) (int, error) {
	for j := i + 1; j < len(src); j++ {
		switch src[j] {
		case '\\':
			j++
		case '"':
			return j + 1, nil
		case '\n':
			return 0, fmt.Errorf("string runs past the line: %q", src[i:j])
		}
	}
	return 0, fmt.Errorf("open string")
}

// skipHeredoc returns the index after the heredoc that starts at i.
func skipHeredoc(src string, i int) (int, error) {
	nl := strings.IndexByte(src[i:], '\n')
	if nl < 0 {
		return 0, fmt.Errorf("open heredoc")
	}
	marker := strings.TrimLeft(strings.TrimSpace(src[i+2:i+nl]), "-")
	j := i + nl + 1
	for j < len(src) {
		e := strings.IndexByte(src[j:], '\n')
		if e < 0 {
			e = len(src) - j
		}
		if strings.TrimSpace(src[j:j+e]) == marker {
			return j + e, nil
		}
		j += e + 1
	}
	return 0, fmt.Errorf("heredoc %s does not end", marker)
}

// matchClose returns the index of the bracket that closes src[i].
func matchClose(src string, i int) (int, error) {
	depth := 0
	for j := i; j < len(src); j++ {
		switch c := src[j]; {
		case c == '"':
			k, err := skipString(src, j)
			if err != nil {
				return 0, err
			}
			j = k - 1
		case strings.HasPrefix(src[j:], "<<") && j > 0 && (src[j-1] == ' ' || src[j-1] == '='):
			k, err := skipHeredoc(src, j)
			if err != nil {
				return 0, err
			}
			j = k - 1
		case c == '#':
			for j < len(src) && src[j] != '\n' {
				j++
			}
		case strings.ContainsRune("([{", rune(c)):
			depth++
		case strings.ContainsRune(")]}", rune(c)):
			depth--
			if depth == 0 {
				return j, nil
			}
		}
	}
	return 0, fmt.Errorf("no closing bracket")
}

// objectAttrs reads `object({ a = T, b = optional(T, default) })`. Any
// other type has no attributes (nil).
func objectAttrs(expr string) (map[string]tfVar, error) {
	expr = strings.TrimSpace(expr)
	if !strings.HasPrefix(expr, "object(") {
		return nil, nil
	}
	open := strings.IndexByte(expr, '{')
	end, err := matchClose(expr, open)
	if err != nil {
		return nil, err
	}
	items, err := topItems(expr[open+1 : end])
	if err != nil {
		return nil, err
	}
	out := map[string]tfVar{}
	for _, it := range items {
		t := strings.TrimSpace(it.expr)
		v := tfVar{}
		if strings.HasPrefix(t, "optional(") {
			close, err := matchClose(t, len("optional"))
			if err != nil {
				return nil, err
			}
			args := splitTop(t[len("optional("):close])
			t = args[0]
			if len(args) > 1 {
				v.Default, v.HasDefault = args[1], true
			} else {
				v.Default, v.HasDefault = "null", true
			}
		}
		if v.Attrs, err = objectAttrs(t); err != nil {
			return nil, err
		}
		out[it.head] = v
	}
	return out, nil
}

// splitTop splits s at the commas at bracket depth 0.
func splitTop(s string) []string {
	var out []string
	depth, start := 0, 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"':
			j, _ := skipString(s, i)
			i = j - 1
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, strings.TrimSpace(s[start:i]))
				start = i + 1
			}
		}
	}
	return append(out, strings.TrimSpace(s[start:]))
}

// flatVars lists each variable and object attribute by dotted path. An
// object variable is listed by its attributes only.
func flatVars(vars map[string]tfVar, prefix string, out map[string]tfVar) {
	for name, v := range vars {
		key := name
		if prefix != "" {
			key = prefix + "." + name
		}
		if v.Attrs != nil {
			flatVars(v.Attrs, key, out)
			continue
		}
		out[key] = v
	}
}

func readRootVars(t *testing.T, cloud string) map[string]tfVar {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(testRepo(t), "deploy", "terraform", cloud, "variables.tf"))
	if err != nil {
		t.Fatal(err)
	}
	vars, err := scanVariables(string(b))
	if err != nil {
		t.Fatalf("%s/variables.tf: %v", cloud, err)
	}
	if len(vars) < 20 {
		t.Fatalf("%s/variables.tf: only %d variables found: the scan is broken", cloud, len(vars))
	}
	flat := map[string]tfVar{}
	flatVars(vars, "", flat)
	return flat
}

// hclDefault turns a question's default into the HCL text variables.tf
// would have.
func hclDefault(v any) string {
	if l, ok := v.([]string); ok && len(l) == 0 {
		return "[]"
	}
	return hclLiteral(v)
}

func TestVariablesMatchQuestions(t *testing.T) {
	for _, cloud := range clouds {
		t.Run(cloud, func(t *testing.T) {
			vars := readRootVars(t, cloud)

			mapped := map[string]bool{}
			for _, q := range questions {
				if q.Setup || !q.forCloud(cloud) {
					continue
				}
				v, ok := vars[q.Key]
				if !ok {
					t.Errorf("question %q: %s/variables.tf has no such variable or attribute", q.Key, cloud)
					continue
				}
				if mapped[q.Key] {
					t.Errorf("question %q: twice for %s", q.Key, cloud)
				}
				mapped[q.Key] = true
				want := "null"
				if v.HasDefault {
					want = v.Default
				}
				if !v.HasDefault && !q.Required {
					t.Errorf("question %q: variables.tf has no default, so the question must be Required", q.Key)
					continue
				}
				if v.HasDefault && hclDefault(q.Default) != want {
					t.Errorf("question %q: default %s, variables.tf says %s", q.Key, hclDefault(q.Default), want)
				}
			}
			for _, s := range secretSpecs {
				if s.Var == "" || (s.Clouds != nil && !contains(s.Clouds, cloud)) {
					continue
				}
				if _, ok := vars[s.Var]; !ok {
					t.Errorf("secret %s: %s/variables.tf has no variable %q", s.Env, cloud, s.Var)
				}
				mapped[s.Var] = true
			}
			var unmapped []string
			for k := range vars {
				if !mapped[k] {
					unmapped = append(unmapped, k)
				}
			}
			sort.Strings(unmapped)
			if len(unmapped) > 0 {
				t.Errorf("%s/variables.tf has inputs with no question in questions.go and no secret in secrets.go: %s", cloud, strings.Join(unmapped, ", "))
			}
		})
	}
}

// Every Terraform input that has an answer appears in the rendered
// tfvars, when every condition is on.
func TestTemplatesWriteEveryAnswer(t *testing.T) {
	for _, cloud := range clouds {
		variants := []map[string]string{{}}
		if cloud == cloudDigitalOcean {
			variants = []map[string]string{
				{"existing_database_login": "password"},
				{"existing_database_login": "secret"},
			}
		}
		for _, variant := range variants {
			sets := allOnSets(cloud)
			for k, v := range variant {
				sets = append(sets, k+"="+v)
			}
			r := mustResolve(t, "demo", sets...)
			files, err := render("demo", r.ans)
			if err != nil {
				t.Fatal(err)
			}
			tfvars := string(fileBody(files, filepath.Join(renderedDir, varsFile)))
			values := string(fileBody(files, filepath.Join(inputsDir, valuesFile)))
			for k := range r.ans {
				q := questionFor(k, cloud)
				leaf := k[strings.LastIndex(k, ".")+1:]
				if !q.Setup && !strings.Contains(tfvars, leaf+" ") {
					t.Errorf("%s %v: tfvars has no %s", cloud, variant, k)
				}
				if !strings.Contains(values, leaf+":") {
					t.Errorf("%s %v: cluster-values.yaml has no %s", cloud, variant, k)
				}
			}
			// And the answers file reads back as the same answers.
			back := mustResolveLayers(t, "demo", mustParse(t, values))
			if !reflect.DeepEqual(back.ans, r.ans) {
				t.Errorf("%s %v: cluster-values.yaml does not read back:\n got %v\nwant %v", cloud, variant, back.ans, r.ans)
			}
		}
	}
}

func TestScanVariablesFindsObjects(t *testing.T) {
	vars := readRootVars(t, cloudDigitalOcean)
	for k, want := range map[string]string{
		"oidc.cli_scope":                   `"openid profile email offline_access"`,
		"existing_database.dsn_secret.key": `"externalDSN"`,
		"existing_database.port":           "5432",
		"region":                           `"nyc3"`,
		"control_plane_allowed_cidrs":      "[]",
	} {
		if vars[k].Default != want {
			t.Errorf("%s default = %q, want %q", k, vars[k].Default, want)
		}
	}
	for _, k := range []string{"parent_domain", "image_tag", "oidc.issuer", "existing_database.dsn_secret.name"} {
		if v, ok := vars[k]; !ok || v.HasDefault {
			t.Errorf("%s: %+v %v (want present, no default)", k, v, ok)
		}
	}
}

func TestQueryCacheSizeIsCheckedAsInTerraform(t *testing.T) {
	for v, ok := range map[string]bool{"": true, "8Gi": true, "512Mi": true, "0Gi": false, "8G": false, "8 Gi": false, "8Gi\n": false} {
		if got := checkCacheSize(v, nil) == nil; got != ok {
			t.Errorf("checkCacheSize(%q) accepted = %v, want %v", v, got, ok)
		}
	}
}
