package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// stateSummary is what the tool takes from a Terraform state file. It is
// built field by field from a whitelist: the outputs that are NOT marked
// sensitive, a resource count, and a few named, non-secret attributes of
// the Kubernetes cluster resource. Every other byte of the state (the
// database password, the bucket key, the cluster token, every resource
// attribute not named here) is parsed past and dropped.
type stateSummary struct {
	TerraformVersion string         `json:"terraform_version,omitempty"`
	Serial           int64          `json:"serial"`
	Cloud            string         `json:"cloud,omitempty"`
	Outputs          map[string]any `json:"outputs"`
	HiddenOutputs    int            `json:"hidden_outputs"`
	Resources        int            `json:"resources"`
	Region           string         `json:"region,omitempty"`
	ClusterName      string         `json:"cluster_name,omitempty"`
	ClusterARN       string         `json:"cluster_arn,omitempty"`
}

// rawState is the part of the state file format (version 4) the tool
// reads. Output values stay raw until the sensitive flag is checked, so
// a sensitive value is never decoded into a Go value at all.
type rawState struct {
	Version          int                  `json:"version"`
	TerraformVersion string               `json:"terraform_version"`
	Serial           int64                `json:"serial"`
	Outputs          map[string]rawOutput `json:"outputs"`
	Resources        []rawResource        `json:"resources"`
}

type rawOutput struct {
	Value     json.RawMessage `json:"value"`
	Sensitive bool            `json:"sensitive"`
}

type rawResource struct {
	Mode      string        `json:"mode"`
	Type      string        `json:"type"`
	Provider  string        `json:"provider"`
	Instances []rawInstance `json:"instances"`
}

type rawInstance struct {
	Attributes json.RawMessage `json:"attributes"`
}

// clusterAttrs are the only resource attributes the tool decodes, and
// only from the Kubernetes cluster resource of each cloud. Unknown
// fields (kube_config with its token, for one) are discarded by
// encoding/json.
type clusterAttrs struct {
	Name   string `json:"name"`
	Region string `json:"region"`
	ARN    string `json:"arn"`
}

// readState parses the state file at path.
func readState(path string) (*stateSummary, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseState(b)
}

// parseState parses the bytes of a Terraform state file (format
// version 4, Terraform 0.12 and later).
func parseState(b []byte) (*stateSummary, error) {
	var raw rawState
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, fmt.Errorf("not a Terraform state file: %w", err)
	}
	if raw.Version != 4 {
		return nil, fmt.Errorf("state format version %d: only version 4 is read", raw.Version)
	}

	s := &stateSummary{
		TerraformVersion: raw.TerraformVersion,
		Serial:           raw.Serial,
		Outputs:          map[string]any{},
	}
	for name, out := range raw.Outputs {
		if out.Sensitive {
			s.HiddenOutputs++
			continue
		}
		var v any
		if err := json.Unmarshal(out.Value, &v); err != nil {
			continue
		}
		s.Outputs[name] = v
	}

	for _, r := range raw.Resources {
		if s.Cloud == "" {
			s.Cloud = cloudOfProvider(r.Provider)
		}
		if r.Mode != "managed" {
			continue
		}
		s.Resources += len(r.Instances)
		s.takeClusterAttrs(r)
	}
	return s, nil
}

// takeClusterAttrs reads name, region and ARN from the cloud's
// Kubernetes cluster resource, when r is that resource.
func (s *stateSummary) takeClusterAttrs(r rawResource) {
	if r.Type != "digitalocean_kubernetes_cluster" && r.Type != "aws_eks_cluster" {
		return
	}
	if len(r.Instances) == 0 {
		return
	}
	var a clusterAttrs
	if err := json.Unmarshal(r.Instances[0].Attributes, &a); err != nil {
		return
	}
	s.ClusterName = a.Name
	s.ClusterARN = a.ARN
	s.Region = a.Region
	if s.Region == "" {
		s.Region = regionOfARN(a.ARN)
	}
}

// cloudOfProvider maps a provider address, for example
// provider["registry.terraform.io/digitalocean/digitalocean"], to the
// cloud name the tool uses. Kubernetes, Helm and random say nothing
// about the cloud.
func cloudOfProvider(p string) string {
	switch {
	case strings.Contains(p, "/digitalocean/digitalocean"):
		return cloudDigitalOcean
	case strings.Contains(p, "/hashicorp/aws"):
		return cloudAWS
	}
	return ""
}

// regionOfARN returns the region field of an ARN
// (arn:aws:eks:us-east-1:123456789012:cluster/name), or "".
func regionOfARN(arn string) string {
	parts := strings.Split(arn, ":")
	if len(parts) < 6 || parts[0] != "arn" {
		return ""
	}
	return parts[3]
}

// outputString returns a string output, or "".
func (s *stateSummary) outputString(name string) string {
	v, _ := s.Outputs[name].(string)
	return v
}

// outputMap returns a map-of-strings output (the urls output), or nil.
func (s *stateSummary) outputMap(name string) map[string]string {
	m, ok := s.Outputs[name].(map[string]any)
	if !ok {
		return nil
	}
	out := map[string]string{}
	for k, v := range m {
		if str, ok := v.(string); ok {
			out[k] = str
		}
	}
	return out
}
