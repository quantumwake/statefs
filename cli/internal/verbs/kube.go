// The kube door's one read: statefs-admin's surface verbs (cordon,
// uncordon, groups) need the cluster token, and they read it from the
// install surface at run time — the Secret the chart mounts — so the
// token never sits in a person's environment or shell history.
//
// Nothing here writes to the cluster. The Secrets themselves belong to
// the Helm chart (deploy/charts): their values are chart values, set at
// install or upgrade. The CLI's old `secrets` and `s3` verbs, which wrote
// them with kubectl, were removed for that reason.
package verbs

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
)

// clusterSecretName is the chart's settings Secret; registerToken in it
// is the cluster token the surface verbs present.
const clusterSecretName = "statefs-secrets"

// kube is the thin kubectl seam: kubeconfig + context + namespace, JSON
// in and out. kubectl does the talking, so the operator's own kube
// context and RBAC apply.
type kube struct{ config, ctx, ns string }

// kubectl is the binary the seam runs; tests point it at a fake.
var kubectl = "kubectl"

// kubectlCmd builds one kubectl call. A non-empty config pins the
// kubeconfig file (--kubeconfig), so the call never reads KUBECONFIG or
// ~/.kube/config. Every kubectl call in this package goes through here.
func kubectlCmd(config string, args ...string) *exec.Cmd {
	if config != "" {
		args = append([]string{"--kubeconfig", config}, args...)
	}

	return exec.Command(kubectl, args...)
}

func (k kube) run(args ...string) ([]byte, error) {
	cmd := kubectlCmd(k.config, append([]string{"--context", k.ctx, "-n", k.ns}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("kubectl %s: %s", strings.Join(args[:min(len(args), 3)], " "), strings.TrimSpace(stderr.String()))
	}

	return out, nil
}

// secretData decodes a Secret's data map (values stay in memory only).
func (k kube) secretData(name string) (map[string][]byte, error) {
	out, err := k.run("get", "secret", name, "-o", "json")
	if err != nil {
		return nil, err
	}

	var s struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal(out, &s); err != nil {
		return nil, err
	}

	data := make(map[string][]byte, len(s.Data))
	for key, b64 := range s.Data {
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return nil, fmt.Errorf("secret %s/%s: %w", name, key, err)
		}

		data[key] = raw
	}

	return data, nil
}
