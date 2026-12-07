package main

// Rendering: the answers go through the templates of
// deploy/terraform/<cloud>/templates (embedded in the tool) and become
// the files of the cluster folder:
//
//	inputs/cluster-values.yaml  every answer, in the values-file format
//	rendered/terraform.tfvars   what Terraform reads
//
// Each rendered file names its template and the template's digest, so
// a change of template shows in the file and in an upgrade's diff.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"
	"text/template"

	tftemplates "github.com/quantumwake/statefs/deploy/terraform"
)

const (
	inputsDir    = "inputs"
	renderedDir  = "rendered"
	historyDir   = "history"
	valuesFile   = "cluster-values.yaml"
	recordFile   = "record.json"
	renderRecord = "render.json"
)

// output is one file the templates make: the template's name and where
// the result goes in the folder.
type output struct {
	Template string // under deploy/terraform/<cloud>/templates
	Path     string // relative to the cluster folder
}

var outputs = []output{
	{Template: "cluster-values.yaml.tmpl", Path: path.Join(inputsDir, valuesFile)},
	{Template: "terraform.tfvars.tmpl", Path: path.Join(renderedDir, varsFile)},
}

// renderedFile is the result of one template.
type renderedFile struct {
	Path     string // relative to the cluster folder
	Template string // deploy/terraform/<cloud>/templates/<name>
	Digest   string // sha256 of the template, 12 hex digits
	Body     []byte
}

// renderData is what a template sees. Keys are the answer keys
// ("region", "oidc.issuer"). It holds no secret.
type renderData struct {
	Name     string // the folder name
	Cloud    string
	Template string // this template's path and digest
	ans      answers
}

// Has reports whether key has a value that is not null.
func (d renderData) Has(key string) bool { v, ok := d.ans[key]; return ok && v != nil }

// Is reports whether key's value is the string s.
func (d renderData) Is(key, s string) bool { v, _ := d.ans[key].(string); return v == s }

// True reports whether key's value is true.
func (d renderData) True(key string) bool { v, _ := d.ans[key].(bool); return v }

// HCL is key's value as an HCL literal ("null" when absent).
func (d renderData) HCL(key string) string { return hclLiteral(d.ans[key]) }

// YAML is key's value as a YAML literal ("null" when absent).
func (d renderData) YAML(key string) string { return yamlLiteral(d.ans[key]) }

// Line is `name = <HCL>` for a top-level variable that has a value, and
// "" for one that is absent or null (Terraform then uses its default).
func (d renderData) Line(key string) string {
	if !d.Has(key) {
		return ""
	}
	return key + " = " + d.HCL(key)
}

// hclLiteral writes v as an HCL value. Strings escape quotes,
// backslashes, control characters and the template sequences ${ and %{.
func hclLiteral(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return hclString(x)
	case bool:
		return strconv.FormatBool(x)
	case int:
		return strconv.Itoa(x)
	case []string:
		parts := make([]string, len(x))
		for i, s := range x {
			parts[i] = hclString(s)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	}
	panic(fmt.Sprintf("hclLiteral: %T", v))
}

func hclString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c == '\n':
			b.WriteString(`\n`)
		case c == '\r':
			b.WriteString(`\r`)
		case c == '\t':
			b.WriteString(`\t`)
		case c < 0x20 || c == 0x7f:
			fmt.Fprintf(&b, `\u%04x`, c)
		case (c == '$' || c == '%') && i+1 < len(s) && s[i+1] == '{':
			b.WriteByte(c)
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// yamlLiteral writes v as a YAML value: strings double-quoted (JSON
// strings are YAML), lists in flow style.
func yamlLiteral(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return jsonString(x)
	case bool:
		return strconv.FormatBool(x)
	case int:
		return strconv.Itoa(x)
	case []string:
		parts := make([]string, len(x))
		for i, s := range x {
			parts[i] = jsonString(s)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	}
	panic(fmt.Sprintf("yamlLiteral: %T", v))
}

func jsonString(s string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.Encode(s)
	return strings.TrimSuffix(b.String(), "\n")
}

func templatePath(cloud, name string) string { return path.Join(cloud, "templates", name) }

func digest(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])[:12]
}

// render runs every template of the cloud over the answers.
func render(name string, ans answers) ([]renderedFile, error) {
	cloud, _ := ans["cloud"].(string)
	if !isCloud(cloud) {
		return nil, fmt.Errorf("render: unknown cloud %q", cloud)
	}
	var out []renderedFile
	for _, o := range outputs {
		tp := templatePath(cloud, o.Template)
		src, err := tftemplates.Templates.ReadFile(tp)
		if err != nil {
			return nil, err
		}
		t, err := template.New(o.Template).Option("missingkey=error").Parse(string(src))
		if err != nil {
			return nil, fmt.Errorf("template %s: %w", tp, err)
		}
		dg := digest(src)
		data := renderData{Name: name, Cloud: cloud, Template: "deploy/terraform/" + tp + " sha256:" + dg, ans: ans}
		var b bytes.Buffer
		if err := t.Execute(&b, data); err != nil {
			return nil, fmt.Errorf("template %s: %w", tp, err)
		}
		out = append(out, renderedFile{Path: o.Path, Template: "deploy/terraform/" + tp, Digest: dg, Body: squeeze(b.Bytes())})
	}
	return out, nil
}

// squeeze trims trailing spaces and drops the blank lines a template
// leaves where a value is absent. A blank line stays only before a
// comment line: the templates put one before each section heading.
func squeeze(b []byte) []byte {
	lines := strings.Split(string(b), "\n")
	var out []string
	for i, l := range lines {
		l = strings.TrimRight(l, " \t")
		if l != "" {
			out = append(out, l)
			continue
		}
		if len(out) == 0 || out[len(out)-1] == "" {
			continue
		}
		for _, next := range lines[i+1:] {
			if next = strings.TrimSpace(next); next != "" {
				if strings.HasPrefix(next, "#") {
					out = append(out, "")
				}
				break
			}
		}
	}
	return []byte(strings.Join(out, "\n") + "\n")
}

// renderInfo is rendered/render.json: which templates made the files.
type renderInfo struct {
	Templates map[string]string `json:"templates"` // folder path -> template path sha256:digest
}

func renderInfoOf(files []renderedFile) []byte {
	ri := renderInfo{Templates: map[string]string{}}
	for _, f := range files {
		ri.Templates[f.Path] = f.Template + " sha256:" + f.Digest
	}
	b, _ := json.MarshalIndent(ri, "", "  ")
	return append(b, '\n')
}

// diffLines is a line diff of two texts, with two lines of context:
// "-" lines are in a only, "+" lines in b only. "" when equal.
func diffLines(name string, a, b []byte) string {
	if bytes.Equal(a, b) {
		return ""
	}
	x := splitLines(a)
	y := splitLines(b)
	// Longest common subsequence, by dynamic programming: the files
	// are small.
	n, m := len(x), len(y)
	lcs := make([][]int, n+1)
	for i := range lcs {
		lcs[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if x[i] == y[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}
	type op struct {
		c byte
		s string
	}
	var ops []op
	i, j := 0, 0
	for i < n || j < m {
		switch {
		case i < n && j < m && x[i] == y[j]:
			ops = append(ops, op{' ', x[i]})
			i++
			j++
		case i < n && (j == m || lcs[i+1][j] >= lcs[i][j+1]):
			ops = append(ops, op{'-', x[i]})
			i++
		default:
			ops = append(ops, op{'+', y[j]})
			j++
		}
	}
	const ctxLines = 2
	show := make([]bool, len(ops))
	for k, o := range ops {
		if o.c == ' ' {
			continue
		}
		for d := max(0, k-ctxLines); d <= min(len(ops)-1, k+ctxLines); d++ {
			show[d] = true
		}
	}
	var out strings.Builder
	fmt.Fprintf(&out, "--- %s (before)\n+++ %s (after)\n", name, name)
	gap := false
	for k, o := range ops {
		if !show[k] {
			gap = true
			continue
		}
		if gap || k == 0 {
			out.WriteString("@@\n")
			gap = false
		}
		fmt.Fprintf(&out, "%c %s\n", o.c, o.s)
	}
	return out.String()
}

func splitLines(b []byte) []string {
	s := strings.TrimSuffix(string(b), "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// sortedAnswerKeys returns the keys of ans in question order.
func sortedAnswerKeys(ans answers) []string {
	idx := map[string]int{}
	for i, q := range questions {
		if _, ok := idx[q.Key]; !ok {
			idx[q.Key] = i
		}
	}
	keys := make([]string, 0, len(ans))
	for k := range ans {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return idx[keys[i]] < idx[keys[j]] })
	return keys
}
