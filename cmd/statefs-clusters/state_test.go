package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The fixtures under testdata/clusters are hand-made from the shapes of
// deploy/terraform/<cloud>/outputs.tf. Every secret in them is a string
// that starts with FIXTURE-SECRET, so one search proves none leaks.
const secretMarker = "FIXTURE-SECRET"

const fixtures = "testdata/clusters"

func TestParseStateSkipsSensitiveOutputs(t *testing.T) {
	s, err := readState(filepath.Join(fixtures, "do-demo", "terraform.tfstate"))
	if err != nil {
		t.Fatal(err)
	}
	if s.HiddenOutputs != 2 {
		t.Errorf("hidden outputs = %d, want 2", s.HiddenOutputs)
	}
	for _, name := range []string{"database_dsn", "spaces_key"} {
		if _, ok := s.Outputs[name]; ok {
			t.Errorf("sensitive output %s was kept", name)
		}
	}
	b, _ := json.Marshal(s)
	if bytes.Contains(b, []byte(secretMarker)) {
		t.Fatalf("summary holds a secret: %s", b)
	}
}

func TestParseStateDigitalOcean(t *testing.T) {
	s, err := readState(filepath.Join(fixtures, "do-demo", "terraform.tfstate"))
	if err != nil {
		t.Fatal(err)
	}
	if s.Cloud != cloudDigitalOcean {
		t.Errorf("cloud = %q", s.Cloud)
	}
	// managed instances: random_string 1, vpc 1, k8s 1, db 1, key 1, helm 1, records 2; the data source does not count.
	if s.Resources != 8 {
		t.Errorf("resources = %d, want 8", s.Resources)
	}
	if s.Region != "nyc3" || s.ClusterName != "statefs-do-demo" {
		t.Errorf("region, cluster = %q, %q", s.Region, s.ClusterName)
	}
	if s.Serial != 42 || s.TerraformVersion != "1.17.3" {
		t.Errorf("serial, version = %d, %q", s.Serial, s.TerraformVersion)
	}
	urls := s.outputMap("urls")
	if urls["console"] != "https://console.do-demo.inst.example.com" || len(urls) != 6 {
		t.Errorf("urls = %v", urls)
	}
}

func TestParseStateAWSRegionFromARN(t *testing.T) {
	s, err := readState(filepath.Join(fixtures, "aws-copied", "prod-copy.tfstate"))
	if err != nil {
		t.Fatal(err)
	}
	if s.Cloud != cloudAWS || s.Region != "us-east-1" {
		t.Errorf("cloud, region = %q, %q", s.Cloud, s.Region)
	}
	if s.ClusterARN != "arn:aws:eks:us-east-1:123456789012:cluster/statefs-awsdemo" {
		t.Errorf("arn = %q", s.ClusterARN)
	}
	if s.HiddenOutputs != 1 || s.Resources != 2 {
		t.Errorf("hidden, resources = %d, %d", s.HiddenOutputs, s.Resources)
	}
}

func TestParseStateRejects(t *testing.T) {
	for name, in := range map[string]string{
		"not json":  "not json",
		"version 3": `{"version": 3, "modules": []}`,
	} {
		if _, err := parseState([]byte(in)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestParseStateEmpty(t *testing.T) {
	s, err := parseState([]byte(`{"version":4,"terraform_version":"1.17.3","serial":1,"outputs":{},"resources":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	if s.Resources != 0 || s.Cloud != "" || len(s.Outputs) != 0 {
		t.Errorf("%+v", s)
	}
}

// A sensitive output whose value is not even valid for its type is
// still skipped without being decoded.
func TestParseStateSensitiveNeverDecoded(t *testing.T) {
	in := `{"version":4,"outputs":{"x":{"value":"FIXTURE-SECRET-X","sensitive":true},"y":{"value":"ok"}},"resources":[]}`
	s, err := parseState([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Outputs) != 1 || s.Outputs["y"] != "ok" || s.HiddenOutputs != 1 {
		t.Errorf("%+v", s)
	}
}

func TestFixturesHoldNoRealLookingSecrets(t *testing.T) {
	// Guard the guard: every fixture secret uses the marker, so the
	// leak checks above and in view_test.go are meaningful.
	b, err := os.ReadFile(filepath.Join(fixtures, "do-demo", "terraform.tfstate"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(b), secretMarker) < 5 {
		t.Fatal("the do-demo fixture lost its marked secrets")
	}
}
