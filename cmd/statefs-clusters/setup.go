package main

// The guided setup and the life of a setup folder: setup, render,
// upgrade, rollback. A setup folder holds everything that a later
// upgrade or teardown needs, at fixed relative paths:
//
//	statefs-clusters/<name>/
//	  cluster.json                 name, cloud, times, commits (no secret)
//	  inputs/cluster-values.yaml   every answer (no secret)
//	  inputs/record.json           what made the answers: tool, commit, root, image tag, chart
//	  rendered/terraform.tfvars    rendered from the inputs (no secret)
//	  rendered/render.json         the template and its digest of each rendered file
//	  terraform.tfstate            the state (it holds secrets: the folder is 0700)
//	  .terraform/                  TF_DATA_DIR
//	  history/<UTC time>/          inputs/ and rendered/ of each successful apply
//	  secrets.env                  only with --save-secrets (0600)
//
// The paths are relative, so the folder can later move to a remote
// store (one bucket key per cluster) with the same layout.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"sort"
	"strings"
	"time"
)

// setupOpts are the flags of setup and upgrade.
type setupOpts struct {
	cloud          string
	values         string
	sets           []string
	nonInteractive bool
	saveSecrets    bool
	advanced       bool
	apply          bool // upgrade: apply after rendering, not plan
}

// record is inputs/record.json: what made the answers.
type record struct {
	Command       string    `json:"command"` // setup, upgrade or rollback
	Written       time.Time `json:"written"`
	Tool          string    `json:"tool"`
	ToolVersion   string    `json:"tool_version"`
	SourceCommit  string    `json:"source_commit,omitempty"`
	TerraformRoot string    `json:"terraform_root"`
	ImageRegistry string    `json:"image_registry"`
	ImageTag      string    `json:"image_tag"`
	Chart         string    `json:"chart"`
	ChartVersion  string    `json:"chart_version,omitempty"`
	ChartApp      string    `json:"chart_app_version,omitempty"`
	ValuesFrom    string    `json:"values_from,omitempty"` // the --values file, if any
}

// toolVersion is the module version and VCS revision of the binary.
func toolVersion() string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	v := bi.Main.Version
	rev, dirty := "", false
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if rev != "" {
		if len(rev) > 12 {
			rev = rev[:12]
		}
		v += " " + rev
		if dirty {
			v += "-dirty"
		}
	}
	return v
}

var chartFieldRE = regexp.MustCompile(`(?m)^(version|appVersion):\s*"?([^"\s]+)"?\s*$`)

func (a *app) newRecord(command string, ans answers, valuesFrom string) record {
	cloud, _ := ans["cloud"].(string)
	r := record{
		Command:       command,
		Written:       a.now().UTC(),
		Tool:          "statefs-clusters",
		ToolVersion:   toolVersion(),
		SourceCommit:  gitCommit(a.repo),
		TerraformRoot: "deploy/terraform/" + cloud,
		ValuesFrom:    valuesFrom,
		Chart:         "deploy/charts/statefs",
	}
	r.ImageRegistry, _ = ans["image_registry"].(string)
	r.ImageTag, _ = ans["image_tag"].(string)
	if c, _ := ans["statefs_chart"].(string); c != "" {
		r.Chart = c
		return r
	}
	b, _ := os.ReadFile(filepath.Join(a.repo, "deploy", "charts", "statefs", "Chart.yaml"))
	for _, m := range chartFieldRE.FindAllStringSubmatch(string(b), -1) {
		if m[1] == "version" {
			r.ChartVersion = m[2]
		} else {
			r.ChartApp = m[2]
		}
	}
	return r
}

func jsonBytes(v any) []byte {
	b, _ := json.MarshalIndent(v, "", "  ")
	return append(b, '\n')
}

// gather resolves the answers of setup or upgrade from the flags, the
// values file, the stored answers and the prompts.
func (a *app) gather(name string, o setupOpts, stored *layer) (*resolved, error) {
	var layers []layer
	fl, err := flagLayer(o.sets, o.cloud)
	if err != nil {
		return nil, err
	}
	layers = append(layers, fl)
	if o.values != "" {
		vl, err := fileLayer(o.values, "values file "+filepath.Base(o.values))
		if err != nil {
			return nil, err
		}
		layers = append(layers, vl)
	}
	if stored != nil {
		for _, l := range layers {
			if c, ok := l.vals["cloud"]; ok && c != stored.vals["cloud"] {
				return nil, fmt.Errorf("cluster %s is on %v: an upgrade cannot change the cloud (%s says %v)", name, stored.vals["cloud"], l.name, c)
			}
		}
		layers = append(layers, *stored)
	}
	ro := resolveOpts{name: name, layers: layers, advanced: o.advanced, imageTag: checkoutImageTag(a.repo)}
	if !o.nonInteractive {
		ro.prompt = a.prompter()
	}
	return resolve(ro)
}

func (a *app) prompter() *prompter {
	if a.prompt == nil {
		a.prompt = newPrompter(a.runner.stdin, a.errOut)
		if a.prompt.readHidden == nil {
			// A script on stdin: the prompts may have read ahead into
			// the buffer, so later commands (terraform apply's "yes")
			// read through the same buffer.
			a.runner.stdin = a.prompt.in
		}
	}
	return a.prompt
}

// collectSecrets returns the secrets to save with --save-secrets: the
// environment's value of each needed secret, or a hidden prompt. A
// required secret that is in neither is an error.
func (a *app) collectSecrets(c *ctx, o setupOpts) (map[string]string, error) {
	vals := map[string]string{}
	var missing []string
	for _, s := range neededSecrets(c) {
		if v := os.Getenv(s.Env); v != "" {
			vals[s.Env] = v
			continue
		}
		if s.Optional {
			continue
		}
		if o.nonInteractive {
			missing = append(missing, s.Env)
			continue
		}
		v, err := a.prompter().secret(s)
		if err != nil {
			return nil, err
		}
		if v == "" {
			missing = append(missing, s.Env)
			continue
		}
		vals[s.Env] = v
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("--save-secrets: no value for %s (export them, or type them at the prompt)", strings.Join(missing, ", "))
	}
	return vals, nil
}

func (a *app) cmdSetup(name string, o setupOpts) error {
	if !nameRE.MatchString(name) {
		return fmt.Errorf("name %q: 1-24 lowercase letters, digits or dashes, not starting or ending with a dash (it is the default instance label)", name)
	}
	dir := filepath.Join(a.dir, name)
	if fileExists(dir) {
		return fmt.Errorf("%s exists: change it with `upgrade %s`, or pick another name", relTo(a.repo, dir), name)
	}
	if err := a.uniqueInstance(name); err != nil {
		return err
	}
	if !o.nonInteractive {
		fmt.Fprintf(a.errOut, "Guided setup of the statefs cluster folder %s.\nPress Enter to take the value in [brackets]. Secrets are not asked here unless you gave --save-secrets.\n", name)
	}
	r, err := a.gather(name, o, nil)
	if err != nil {
		return err
	}
	c := &ctx{name: name, ans: r.ans}
	if inst, _ := r.ans["instance"].(string); inst != "" && inst != name {
		if err := a.uniqueInstance(inst); err != nil {
			return err
		}
	}

	var saved map[string]string
	if o.saveSecrets {
		if saved, err = a.collectSecrets(c, o); err != nil {
			return err
		}
	}
	files, err := render(name, r.ans)
	if err != nil {
		return err
	}
	secrets := knownSecretValues(saved)
	for _, f := range files {
		if err := assertNoSecret(f.Path, f.Body, secrets); err != nil {
			return err
		}
	}
	rec := a.newRecord("setup", r.ans, o.values)

	a.printIgnored(r)
	if a.runner.dryRun {
		fmt.Fprintf(a.out, "dry run: nothing is written. %s would hold:\n", relTo(a.repo, dir))
		for _, f := range files {
			fmt.Fprintf(a.out, "\n== %s\n%s", f.Path, f.Body)
		}
		fmt.Fprintf(a.out, "\n== secrets (names only)\n%s", a.secretReport(c, saved))
		return nil
	}

	if err := a.ensureDir(); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	if err := writeFolderFiles(dir, files, rec); err != nil {
		return err
	}
	if o.saveSecrets {
		if err := writeSecretsEnv(dir, name, saved); err != nil {
			return err
		}
	}
	m := &meta{Name: name, Cloud: c.cloud(), Created: a.now().UTC(), SourceCommit: rec.SourceCommit}
	if err := writeMeta(dir, m); err != nil {
		return err
	}

	fmt.Fprintf(a.out, "\nmade %s\n", relTo(a.repo, dir))
	for _, f := range files {
		fmt.Fprintf(a.out, "  %s\n", f.Path)
	}
	fmt.Fprintf(a.out, "  %s\n  %s\n", filepath.Join(inputsDir, recordFile), filepath.Join(renderedDir, renderRecord))
	if o.saveSecrets {
		fmt.Fprintf(a.out, "  %s (mode 0600: %d secrets, names below)\n", secretsFile, len(saved))
	}
	fmt.Fprintf(a.out, "\nsecrets (names only)\n%s", a.secretReport(c, saved))
	fmt.Fprintf(a.out, `
Next:
  %[1]s render %[2]s     the final tfvars, the secrets by name, the chart values
  %[1]s plan %[2]s
  %[1]s apply %[2]s
`, a.self, name)
	return nil
}

func (a *app) printIgnored(r *resolved) {
	for _, k := range r.ignored {
		fmt.Fprintf(a.errOut, "note: %s does not apply to these answers: not used\n", k)
	}
}

// secretReport is the state of each needed secret, by name only.
func (a *app) secretReport(c *ctx, file map[string]string) string {
	var b strings.Builder
	states := secretStates(neededSecrets(c), file)
	printSecretStates(&b, states)
	b.WriteString(awsCredentialNote(c))
	if miss := missingSecrets(states); len(miss) > 0 {
		fmt.Fprintf(&b, "  plan, apply and destroy need them. Export them, or run setup with --save-secrets.\n")
	}
	return b.String()
}

// writeFolderFiles writes the rendered files, render.json and
// record.json into dir (folders 0700, files 0600).
func writeFolderFiles(dir string, files []renderedFile, rec record) error {
	all := append([]renderedFile{}, files...)
	all = append(all,
		renderedFile{Path: filepath.Join(renderedDir, renderRecord), Body: renderInfoOf(files)},
		renderedFile{Path: filepath.Join(inputsDir, recordFile), Body: jsonBytes(rec)},
	)
	for _, f := range all {
		p := filepath.Join(dir, f.Path)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return err
		}
		if err := writeFile0600(p, f.Body); err != nil {
			return err
		}
	}
	return nil
}

func writeFile0600(p string, b []byte) error {
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// storedLayer reads the folder's inputs/cluster-values.yaml.
func storedLayer(f *folder) (*layer, error) {
	p := filepath.Join(f.Dir, inputsDir, valuesFile)
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("cluster %s has no %s/%s: it was not made by setup. Edit its %s by hand, or make a new folder with setup", f.Name, inputsDir, valuesFile, varsFile)
	}
	if err != nil {
		return nil, err
	}
	l, err := parseValues(b, "stored "+inputsDir+"/"+valuesFile)
	if err != nil {
		return nil, err
	}
	l.quiet = true
	return &l, nil
}

// storedAnswers resolves the folder's stored answers, with no prompt.
func storedAnswers(f *folder) (*ctx, error) {
	l, err := storedLayer(f)
	if err != nil {
		return nil, err
	}
	r, err := resolve(resolveOpts{name: f.Name, layers: []layer{*l}})
	if err != nil {
		return nil, err
	}
	return &ctx{name: f.Name, ans: r.ans}, nil
}

func isSetupFolder(f *folder) bool {
	return fileExists(filepath.Join(f.Dir, inputsDir, valuesFile))
}

// currentFiles reads the folder's files at the paths the templates
// write.
func currentFiles(dir string) map[string][]byte {
	out := map[string][]byte{}
	for _, o := range outputs {
		b, _ := os.ReadFile(filepath.Join(dir, o.Path))
		out[o.Path] = b
	}
	return out
}

func (a *app) cmdUpgrade(name string, o setupOpts) error {
	f, err := findFolder(a.dir, name)
	if err != nil {
		return err
	}
	stored, err := storedLayer(f)
	if err != nil {
		return err
	}
	r, err := a.gather(name, o, stored)
	if err != nil {
		return err
	}
	a.printIgnored(r)
	c := &ctx{name: name, ans: r.ans}
	file, err := readSecretsEnv(f.Dir)
	if err != nil {
		return err
	}
	files, err := render(name, r.ans)
	if err != nil {
		return err
	}
	secrets := knownSecretValues(file)
	for _, rf := range files {
		if err := assertNoSecret(rf.Path, rf.Body, secrets); err != nil {
			return err
		}
	}

	before := currentFiles(f.Dir)
	changed := false
	for _, rf := range files {
		if d := diffLines(rf.Path, before[rf.Path], rf.Body); d != "" {
			changed = true
			fmt.Fprint(a.out, d)
		}
	}
	if !changed {
		fmt.Fprintf(a.out, "no change in the rendered files of %s\n", name)
	}
	fmt.Fprintf(a.out, "\nsecrets (names only)\n%s", a.secretReport(c, file))
	if a.runner.dryRun {
		fmt.Fprintln(a.out, "\ndry run: nothing is written. Then these commands would run:")
	} else if changed {
		if err := writeFolderFiles(f.Dir, files, a.newRecord("upgrade", r.ans, o.values)); err != nil {
			return err
		}
		if hs := historyEntries(f.Dir); len(hs) > 0 {
			fmt.Fprintf(a.out, "\nwrote the new inputs and rendered files. The last applied copy is %s/%s.\nTo undo: %s rollback %s\n\n", historyDir, hs[len(hs)-1], a.self, name)
		} else {
			fmt.Fprintf(a.out, "\nwrote the new inputs and rendered files. Nothing was applied yet, so there is no copy to roll back to.\n\n")
		}
	}
	action := "plan"
	if o.apply {
		action = "apply"
	}
	return a.cmdTerraform(action, name, nil)
}

// historyEntries returns the folder's history folder names, oldest first.
func historyEntries(dir string) []string {
	es, _ := os.ReadDir(filepath.Join(dir, historyDir))
	var out []string
	for _, e := range es {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

// snapshot copies inputs/ and rendered/ (or a folder's own
// terraform.tfvars) to history/<time>/, unless the newest snapshot is
// the same.
func (a *app) snapshot(f *folder) (string, error) {
	var paths []string
	for _, d := range []string{inputsDir, renderedDir} {
		es, _ := os.ReadDir(filepath.Join(f.Dir, d))
		for _, e := range es {
			if e.Type().IsRegular() && !strings.HasSuffix(e.Name(), ".tmp") {
				paths = append(paths, filepath.Join(d, e.Name()))
			}
		}
	}
	if len(paths) == 0 && fileExists(filepath.Join(f.Dir, varsFile)) {
		paths = append(paths, varsFile)
	}
	if len(paths) == 0 {
		return "", nil
	}
	if hs := historyEntries(f.Dir); len(hs) > 0 && sameFiles(f.Dir, filepath.Join(f.Dir, historyDir, hs[len(hs)-1]), paths) {
		return "", nil
	}
	name := stamp(a.now())
	dst := filepath.Join(f.Dir, historyDir, name)
	for _, p := range paths {
		b, err := os.ReadFile(filepath.Join(f.Dir, p))
		if err != nil {
			return "", err
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dst, p)), 0o700); err != nil {
			return "", err
		}
		if err := os.WriteFile(filepath.Join(dst, p), b, 0o600); err != nil {
			return "", err
		}
	}
	return name, nil
}

// sameFiles reports whether every path holds the same bytes in a and b,
// and b holds no other file.
func sameFiles(a, b string, paths []string) bool {
	n := 0
	filepath.WalkDir(b, func(_ string, d fs.DirEntry, _ error) error {
		if d != nil && d.Type().IsRegular() {
			n++
		}
		return nil
	})
	if n != len(paths) {
		return false
	}
	for _, p := range paths {
		x, err1 := os.ReadFile(filepath.Join(a, p))
		y, err2 := os.ReadFile(filepath.Join(b, p))
		if err1 != nil || err2 != nil || !bytes.Equal(x, y) {
			return false
		}
	}
	return true
}

// cmdRollback puts back the inputs and rendered files of a history
// entry (default: the newest), and shows the diff. It runs nothing:
// plan and apply come next.
func (a *app) cmdRollback(name, to string) error {
	f, err := findFolder(a.dir, name)
	if err != nil {
		return err
	}
	hs := historyEntries(f.Dir)
	if len(hs) == 0 {
		return fmt.Errorf("cluster %s has no history: nothing was applied yet", name)
	}
	if to == "" {
		to = hs[len(hs)-1]
	}
	if !contains(hs, to) {
		return fmt.Errorf("cluster %s has no history entry %q (it has: %s)", name, to, strings.Join(hs, ", "))
	}
	src := filepath.Join(f.Dir, historyDir, to)
	changed := false
	// The rendered files, and the own terraform.tfvars of a folder
	// made by new.
	paths := []string{varsFile}
	for _, o := range outputs {
		paths = append(paths, o.Path)
	}
	for _, p := range paths {
		old, _ := os.ReadFile(filepath.Join(src, p))
		cur, _ := os.ReadFile(filepath.Join(f.Dir, p))
		if len(old) == 0 {
			continue
		}
		if d := diffLines(p, cur, old); d != "" {
			changed = true
			fmt.Fprint(a.out, d)
		}
	}
	if !changed {
		fmt.Fprintf(a.out, "%s already matches history/%s\n", name, to)
		return nil
	}
	if a.runner.dryRun {
		fmt.Fprintln(a.out, "dry run: nothing is written")
		return nil
	}
	if b, err := os.ReadFile(filepath.Join(src, varsFile)); err == nil {
		if err := writeFile0600(filepath.Join(f.Dir, varsFile), b); err != nil {
			return err
		}
	}
	for _, d := range []string{inputsDir, renderedDir} {
		es, _ := os.ReadDir(filepath.Join(src, d))
		for _, e := range es {
			b, err := os.ReadFile(filepath.Join(src, d, e.Name()))
			if err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Join(f.Dir, d), 0o700); err != nil {
				return err
			}
			if err := writeFile0600(filepath.Join(f.Dir, d, e.Name()), b); err != nil {
				return err
			}
		}
	}
	fmt.Fprintf(a.out, "\nput back history/%s. Next: %s plan %s, then apply.\n", to, a.self, name)
	return nil
}

// cmdRender shows what an apply would use: the rendered tfvars, the
// secrets by name, and the values Terraform passes to the statefs chart
// (terraform console on module.install.statefs_values).
func (a *app) cmdRender(name string, noTerraform bool) error {
	f, v, err := a.load(name)
	if err != nil {
		return err
	}
	vars, err := os.ReadFile(f.varsPath())
	if err != nil {
		return fmt.Errorf("cluster %s: %w", name, err)
	}
	fmt.Fprintf(a.out, "== %s\n%s", relTo(f.Dir, f.varsPath()), vars)

	fmt.Fprintln(a.out, "\n== secrets (names only)")
	if isSetupFolder(f) {
		c, err := storedAnswers(f)
		if err != nil {
			return err
		}
		file, err := readSecretsEnv(f.Dir)
		if err != nil {
			return err
		}
		fmt.Fprint(a.out, a.secretReport(c, file))
	} else {
		fmt.Fprintln(a.out, "  this folder was not made by setup: see the comments of its terraform.tfvars")
	}

	fmt.Fprintln(a.out, "\n== values for the statefs chart (module.install.statefs_values)")
	if noTerraform {
		fmt.Fprintln(a.out, "  not shown (--no-terraform). They follow from the tfvars above.")
		return nil
	}
	invs, err := terraformPlan(a.tf, a.repo, f, v.Cloud, "console", nil)
	if err != nil {
		return err
	}
	if a.runner.dryRun {
		for _, inv := range invs {
			a.runner.run(inv)
		}
		return nil
	}
	if out, err := a.runner.output(invs[0]); err != nil {
		fmt.Fprintf(a.out, "  not shown: terraform init failed (%v). init needs the provider registry (network), not cloud credentials.\n%s", err, indent(lastLines(out, 8)))
		return nil
	}
	out, err := a.runner.output(invs[1])
	if err == nil && bytes.Contains(out, []byte("Error: ")) {
		err = errors.New("it printed an error")
	}
	if err != nil {
		fmt.Fprintf(a.out, "  not shown: terraform console failed (%v). The tfvars above are what Terraform gets.\n%s", err, indent(lastLines(out, 8)))
		return nil
	}
	fmt.Fprintf(a.out, "%s", out)
	fmt.Fprintln(a.out, "  (known after apply) marks a value that the cloud gives at apply time.")
	return nil
}

func lastLines(b []byte, n int) string {
	lines := splitLines(bytes.TrimSpace(b))
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func indent(s string) string {
	if s == "" {
		return ""
	}
	return "    " + strings.ReplaceAll(clean2(s), "\n", "\n    ") + "\n"
}

// clean2 is clean that keeps newlines.
func clean2(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = clean(l)
	}
	return strings.Join(lines, "\n")
}
