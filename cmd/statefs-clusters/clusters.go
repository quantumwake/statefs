package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	cloudDigitalOcean = "digitalocean"
	cloudAWS          = "aws"

	metaFile       = "cluster.json"
	varsFile       = "terraform.tfvars"
	stateFileName  = "terraform.tfstate"
	dataDirName    = ".terraform"
	kubeconfigFile = "kubeconfig"

	// statefsNamespace is the install module's default namespace. The
	// roots do not export it; the console_password_command output names
	// it, and parseNamespace reads it from there when present.
	statefsNamespace = "statefs"
)

// clouds are the Terraform roots under deploy/terraform.
var clouds = []string{cloudDigitalOcean, cloudAWS}

// nameRE is the instance label rule of both roots (variable "instance").
var nameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,22}[a-z0-9])?$`)

// meta is cluster.json: what the folder records about itself. It holds
// no secret.
type meta struct {
	Name          string    `json:"name"`
	Cloud         string    `json:"cloud"`
	Created       time.Time `json:"created"`
	SourceCommit  string    `json:"source_commit,omitempty"`
	LastApply     time.Time `json:"last_apply,omitzero"`
	LastApplyFrom string    `json:"last_apply_commit,omitempty"`
}

// folder is one cluster folder on disk, before its state is read.
type folder struct {
	Name    string
	Dir     string // absolute
	Meta    *meta  // nil: no cluster.json (a copied-in state)
	State   string // absolute path of the state file, "" when none
	MetaErr string // cluster.json exists but does not parse
}

func (f *folder) dataDir() string        { return filepath.Join(f.Dir, dataDirName) }
func (f *folder) kubeconfigPath() string { return filepath.Join(f.Dir, kubeconfigFile) }

// varsPath is the folder's tfvars file: rendered/terraform.tfvars in a
// folder made by setup, else terraform.tfvars (a folder made by new).
func (f *folder) varsPath() string {
	if p := filepath.Join(f.Dir, renderedDir, varsFile); fileExists(p) {
		return p
	}
	return filepath.Join(f.Dir, varsFile)
}

// statePath is where Terraform reads and writes this folder's state:
// the state file found in the folder, else terraform.tfstate.
func (f *folder) statePath() string {
	if f.State != "" {
		return f.State
	}
	return filepath.Join(f.Dir, stateFileName)
}

// loadFolder reads one cluster folder. A folder counts when it holds a
// cluster.json, or a state file: terraform.tfstate, or exactly one other
// *.tfstate file (a state someone copied in under another name).
func loadFolder(dir string) (*folder, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	f := &folder{Name: filepath.Base(abs), Dir: abs}

	hasMeta := false
	if b, err := os.ReadFile(filepath.Join(abs, metaFile)); err == nil {
		hasMeta = true
		var m meta
		if err := json.Unmarshal(b, &m); err != nil {
			f.MetaErr = fmt.Sprintf("%s does not parse: %v", metaFile, err)
		} else {
			f.Meta = &m
		}
	}

	f.State = findState(abs)
	if !hasMeta && f.State == "" {
		return nil, errNotACluster
	}
	return f, nil
}

var errNotACluster = errors.New("no cluster.json and no state file")

// findState returns the folder's state file, or "".
func findState(dir string) string {
	p := filepath.Join(dir, stateFileName)
	if _, err := os.Stat(p); err == nil {
		return p
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "*.tfstate"))
	if len(matches) != 1 {
		return ""
	}
	return matches[0]
}

// listFolders returns every cluster folder under root, by name. A
// missing root is an empty list.
func listFolders(root string) ([]*folder, error) {
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []*folder
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		f, err := loadFolder(filepath.Join(root, e.Name()))
		if err != nil {
			continue
		}
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// findFolder returns the cluster folder called name under root.
func findFolder(root, name string) (*folder, error) {
	if name == "" || strings.ContainsAny(name, `/\`) || strings.HasPrefix(name, ".") {
		return nil, fmt.Errorf("%q is not a cluster name", name)
	}
	f, err := loadFolder(filepath.Join(root, name))
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, errNotACluster) {
		return nil, fmt.Errorf("no cluster %q in %s", name, root)
	}
	return f, err
}

// writeMeta writes cluster.json (mode 0600).
func writeMeta(dir string, m *meta) error {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, metaFile), append(b, '\n'), 0o600)
}

// tfvarsRE matches a top-level `key = "value"` line of a tfvars file.
var tfvarsRE = regexp.MustCompile(`(?m)^\s*([a-z_][a-z0-9_]*)\s*=\s*"([^"]*)"\s*(#.*)?$`)

// readTFVars returns the plain string assignments of a tfvars file. It
// is not an HCL parser: it reads the simple lines the examples use
// (region, parent_domain, instance, aws_profile), for display only.
func readTFVars(path string) map[string]string {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	out := map[string]string{}
	for _, m := range tfvarsRE.FindAllStringSubmatch(string(b), -1) {
		out[m[1]] = m[2]
	}
	return out
}

// instanceLineRE matches the example's instance line, set or commented.
var instanceLineRE = regexp.MustCompile(`(?m)^#?\s*instance\s*=.*$`)

// setInstance sets `instance = "<name>"` in a tfvars text: it replaces
// the example's instance line, or appends one.
func setInstance(text, name string) string {
	line := fmt.Sprintf("instance = %q", name)
	if instanceLineRE.MatchString(text) {
		done := false
		return instanceLineRE.ReplaceAllStringFunc(text, func(string) string {
			if done {
				return ""
			}
			done = true
			return line
		})
	}
	if !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	return text + "\n# The instance label: the folder name.\n" + line + "\n"
}
