// Package terraform holds the templates that cmd/statefs-clusters
// renders into a cluster folder. They sit next to the variables.tf of
// each root, so a change to an input and a change to its template are
// in one place:
//
//	digitalocean/templates/terraform.tfvars.tmpl     -> rendered/terraform.tfvars
//	digitalocean/templates/cluster-values.yaml.tmpl  -> inputs/cluster-values.yaml
//	aws/templates/...                                (the same two)
//
// The templates are Go text/template files. Their input is the answers
// of the guided setup, by key; see cmd/statefs-clusters/render.go for
// the methods a template may call. No secret is ever in the input.
package terraform

import "embed"

// Templates are <cloud>/templates/*.tmpl.
//
//go:embed digitalocean/templates/*.tmpl aws/templates/*.tmpl
var Templates embed.FS
