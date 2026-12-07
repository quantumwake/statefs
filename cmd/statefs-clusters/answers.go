package main

// Answers: the values of a cluster, from three ways in. The order of
// precedence is:
//
//  1. command-line flags (--set key=value, --cloud),
//  2. the values file (--values cluster-values.yaml),
//  3. the stored answers of the folder (upgrade only),
//  4. a prompt for what is still missing (not with --non-interactive),
//  5. the default of variables.tf.
//
// A question is asked only when it applies: the existing_database
// fields only with database_source = existing, for one.

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// answers are typed values by key: string, int, bool, []string, or nil
// (null: Terraform's own default).
type answers map[string]any

// layer is one source of answers, by flat key, before typing.
type layer struct {
	name string
	vals map[string]any
	// quiet: keys that do not apply are dropped without a warning
	// (the stored answers of a folder).
	quiet bool
}

// setFlags collects repeated --set key=value flags.
type setFlags []string

func (s *setFlags) String() string     { return strings.Join(*s, ",") }
func (s *setFlags) Set(v string) error { *s = append(*s, v); return nil }

// flagLayer is the --set flags (and --cloud). A value is a string; the
// question's kind types it later.
func flagLayer(sets []string, cloud string) (layer, error) {
	l := layer{name: "flag", vals: map[string]any{}}
	for _, kv := range sets {
		k, v, ok := strings.Cut(kv, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return l, fmt.Errorf("--set %q: use key=value", kv)
		}
		l.vals[k] = v
	}
	if cloud != "" {
		l.vals["cloud"] = cloud
	}
	return l, nil
}

// fileLayer reads a values file (YAML; JSON is YAML too).
func fileLayer(path, name string) (layer, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return layer{}, err
	}
	return parseValues(b, name)
}

func parseValues(b []byte, name string) (layer, error) {
	var doc map[string]any
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return layer{}, fmt.Errorf("%s: %v", name, err)
	}
	l := layer{name: name, vals: map[string]any{}}
	flatten("", doc, l.vals)
	return l, nil
}

// flatten turns nested maps into dotted keys. A list is a leaf. A null
// object (oidc: null) adds nothing.
func flatten(prefix string, m map[string]any, out map[string]any) {
	for k, v := range m {
		key := k
		if prefix != "" {
			key = prefix + "." + k
		}
		if sub, ok := v.(map[string]any); ok {
			flatten(key, sub, out)
			continue
		}
		if v == nil && !knownKey(key) && hasKeyUnder(key) {
			continue
		}
		out[key] = v
	}
}

// hasKeyUnder reports whether some question key starts with prefix + ".".
func hasKeyUnder(prefix string) bool {
	for _, q := range questions {
		if strings.HasPrefix(q.Key, prefix+".") {
			return true
		}
	}
	return false
}

// coerce types a raw value for q: a string from a flag or a prompt, or
// a YAML value from a file.
func coerce(q *question, raw any) (any, error) {
	if raw == nil {
		if q.Nullable {
			return nil, nil
		}
		return nil, errNeeded
	}
	switch q.Kind {
	case kString:
		var s string
		switch v := raw.(type) {
		case string:
			s = strings.TrimSpace(v)
		case int, int64, bool:
			s = fmt.Sprint(v)
		case float64:
			// YAML read 1.10 as the number 1.1: the text is lost.
			return nil, fmt.Errorf("%v is a number in YAML; quote it as a string, for example \"%v\"", v, v)
		default:
			return nil, fmt.Errorf("a string, not %T", raw)
		}
		if s == "" && q.Nullable {
			return nil, nil
		}
		if q.Enum != nil && !contains(q.Enum, s) {
			return nil, fmt.Errorf("%q: one of %s", s, strings.Join(q.Enum, ", "))
		}
		return s, nil
	case kInt:
		switch v := raw.(type) {
		case int:
			return v, nil
		case string:
			n, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil {
				return nil, fmt.Errorf("%q: a whole number", v)
			}
			return n, nil
		}
		return nil, fmt.Errorf("a whole number, not %T", raw)
	case kBool:
		switch v := raw.(type) {
		case bool:
			return v, nil
		case string:
			switch strings.ToLower(strings.TrimSpace(v)) {
			case "true", "yes", "y":
				return true, nil
			case "false", "no", "n":
				return false, nil
			}
			return nil, fmt.Errorf("%q: yes or no", v)
		}
		return nil, fmt.Errorf("yes or no, not %T", raw)
	case kList:
		out := []string{}
		switch v := raw.(type) {
		case string:
			for _, s := range strings.Split(v, ",") {
				if s = strings.TrimSpace(s); s != "" {
					out = append(out, s)
				}
			}
			return out, nil
		case []string:
			return append(out, v...), nil
		case []any:
			for _, x := range v {
				switch x.(type) {
				case string, int, bool:
					out = append(out, fmt.Sprint(x))
				case float64:
					return nil, fmt.Errorf("%v is a number in YAML; quote it as a string", x)
				default:
					return nil, fmt.Errorf("a list of strings, not a list of %T", x)
				}
			}
			return out, nil
		}
		return nil, fmt.Errorf("a list of strings, not %T", raw)
	}
	return nil, fmt.Errorf("unknown kind %d", q.Kind)
}

// accept types and validates one answer.
func accept(q *question, raw any, c *ctx) (any, error) {
	v, err := coerce(q, raw)
	if err != nil {
		return nil, err
	}
	if v == nil {
		if q.Required {
			return nil, errNeeded
		}
		return nil, nil
	}
	if s, ok := v.(string); ok && s == "" && q.Required {
		return nil, errNeeded
	}
	if q.Check != nil {
		if err := q.Check(v, c); err != nil {
			return nil, err
		}
	}
	return v, nil
}

type resolveOpts struct {
	name     string  // the folder name: the default instance label
	layers   []layer // highest precedence first
	prompt   *prompter
	advanced bool   // prompt the advanced questions too
	imageTag string // the default image_tag (checkoutImageTag)
}

type resolved struct {
	ans     answers
	source  map[string]string // key -> flag, values file, stored, prompt, default
	ignored []string          // given keys that do not apply ("key (from flag)")
}

// resolve answers every question that applies, in order.
func resolve(o resolveOpts) (*resolved, error) {
	var errs []string
	for _, l := range o.layers {
		for k := range l.vals {
			if s, ok := isSecretKey(k); ok {
				errs = append(errs, fmt.Sprintf("%s (%s): a secret is never an answer. Export %s, or use --save-secrets", k, l.name, s.Env))
				continue
			}
			if !knownKey(k) {
				errs = append(errs, fmt.Sprintf("%s (%s): not a setup key", k, l.name))
			}
		}
	}
	if len(errs) > 0 {
		sort.Strings(errs)
		return nil, errors.New("the answers have problems:\n  " + strings.Join(errs, "\n  "))
	}

	r := &resolved{ans: answers{}, source: map[string]string{}}
	c := &ctx{name: o.name, imageTag: o.imageTag, ans: r.ans, layers: o.layers}
	var missing []string
	asked := map[section]bool{}
	for i, q := range questions {
		if i > 0 && c.cloud() == "" {
			break // nothing else applies without a cloud
		}
		if !q.applies(c) {
			continue
		}
		if raw, src, ok := lookup(o.layers, q.Key); ok {
			v, err := accept(q, raw, c)
			if err != nil {
				errs = append(errs, fmt.Sprintf("%s (%s): %v", q.Key, src, err))
				continue
			}
			r.ans[q.Key], r.source[q.Key] = v, src
			continue
		}
		if o.prompt != nil && (!q.Advanced || o.advanced) {
			if !asked[q.Section] {
				asked[q.Section] = true
				o.prompt.section(sectionTitles[q.Section])
			}
			v, err := o.prompt.ask(q, c)
			if err != nil {
				return nil, err
			}
			r.ans[q.Key], r.source[q.Key] = v, "prompt"
			continue
		}
		if q.Required {
			if d := q.defaultValue(c); q.DefaultFn != nil && d != nil && d != "" {
				r.ans[q.Key], r.source[q.Key] = d, "default"
				continue
			}
			missing = append(missing, q.Key)
			continue
		}
		r.ans[q.Key], r.source[q.Key] = q.defaultValue(c), "default"
	}

	// Keys that were given but do not apply.
	for _, l := range o.layers {
		for k := range l.vals {
			if _, done := r.source[k]; done {
				continue
			}
			if c.cloud() != "" && questionFor(k, c.cloud()) == nil {
				errs = append(errs, fmt.Sprintf("%s (%s): not a %s setting", k, l.name, c.cloud()))
				continue
			}
			if !l.quiet {
				r.ignored = append(r.ignored, fmt.Sprintf("%s (%s)", k, l.name))
			}
		}
	}
	sort.Strings(r.ignored)
	r.ignored = dedupe(r.ignored)

	if len(missing) > 0 {
		hints := make([]string, len(missing))
		for i, k := range missing {
			hints[i] = "--set " + k + "=..."
		}
		errs = append(errs, "missing required values: "+strings.Join(missing, ", ")+"\n  give them with "+strings.Join(hints, " ")+" or in the values file")
	}
	if len(errs) > 0 {
		return nil, errors.New("the answers have problems:\n  " + strings.Join(errs, "\n  "))
	}
	return r, nil
}

func lookup(layers []layer, key string) (any, string, bool) {
	for _, l := range layers {
		if v, ok := l.vals[key]; ok {
			return v, l.name, true
		}
	}
	return nil, "", false
}

func dedupe(xs []string) []string {
	out := xs[:0]
	for i, x := range xs {
		if i == 0 || x != xs[i-1] {
			out = append(out, x)
		}
	}
	return out
}

// display formats an answer for a prompt default or a summary.
func display(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case bool:
		if x {
			return "yes"
		}
		return "no"
	case []string:
		return strings.Join(x, ", ")
	}
	return fmt.Sprint(v)
}
