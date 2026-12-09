# statefs on DigitalOcean or AWS, with Terraform

One `terraform apply` makes a new statefs instance in your cloud account: a private network, a Kubernetes cluster, a managed PostgreSQL, a bucket with its own key, DNS records in a domain you already delegated, TLS for every host, and the statefs chart. It makes only new resources.

**Start with the guide:** [docs/guides/deploy-digitalocean.md](../../docs/guides/deploy-digitalocean.md) for DigitalOcean, [docs/guides/self-host.md](../../docs/guides/self-host.md) for the overview and AWS. Neither configuration has run end to end on a real account yet: `check.sh` (below) mocks every provider.

| Folder | What it is |
|---|---|
| [`digitalocean/`](digitalocean) | The root configuration for DigitalOcean. Run terraform here. |
| [`aws/`](aws) | The root configuration for AWS. Run terraform here. |
| `modules/network/<cloud>` | A new VPC. On AWS: public and private subnets in 2 zones, one NAT gateway. |
| `modules/kubernetes/<cloud>` | A new DOKS or EKS cluster with one node pool. On EKS: the EBS CSI driver (default gp3 StorageClass) and the pod identity agent. |
| `modules/database/<cloud>` | A new managed PostgreSQL in the VPC. Its firewall admits the cluster only. `prevent_destroy`. On DigitalOcean, `database_source = "existing"` skips it and uses a PostgreSQL you have. |
| `modules/storage/<cloud>` | A new bucket, and a new access key that reaches that bucket only. `prevent_destroy`. |
| `modules/dns/<cloud>` | `<instance>.<parent>` and `*.<instance>.<parent>` at the ingress load balancer, in a zone you delegated. On AWS also cert-manager's Route 53 pod identity. |
| `modules/install` | ingress-nginx, cert-manager with a Let's Encrypt wildcard certificate (DNS-01), and the statefs umbrella chart (`deploy/charts/statefs`). |

## How the pieces connect

```mermaid
flowchart LR
  network --> kubernetes
  network --> database
  kubernetes -->|"cluster id / security group"| database
  kubernetes -->|"endpoint, CA, token"| install
  database -->|"DSN (Secret statefs-database)"| install
  storage -->|"bucket, endpoint, key (Secret statefs-s3)"| install
  install -->|"load balancer address"| dns
  dns -.->|"AWS: zone id, cert-manager identity"| install
```

## Secrets: what is where

- **In Terraform state:** the database password, the bucket key, and (DigitalOcean) a short-lived cluster token. Keep state in an encrypted remote backend: see the README of each root.
- **Write-only, never in state:** the DigitalOcean DNS-01 token, a registry password, and the password of a database you brought (Terraform 1.11 write-only arguments).
- **Never seen by Terraform:** the cluster's own secrets (signing key, vault key, operator tokens, the operator console password). The statefs chart generates them on first install, keeps them across upgrades, and keeps them on uninstall.

## Check it without a cloud account

```bash
deploy/terraform/check.sh
```

It runs `terraform fmt -check`, then `init -backend=false`, `validate` and `test` for both roots and both DNS modules, then reads the tfvars that the guided setup renders (its golden files) with the checks of each root's `variables.tf`, then checks that the database and bucket modules keep `prevent_destroy` and that nothing imports or reads an existing cluster, database or bucket, then `tflint` when installed. Every provider in the tests is mocked and every run is a plan: no credentials, no cluster.

## A guided setup, and one folder for each instance

`statefs-clusters setup <name>` asks for the values of a root, or takes them from flags or a values file, and renders `terraform.tfvars` into the folder `statefs-clusters/<name>/`. The templates are in `<root>/templates/`. The folder keeps the answers, the rendered files, the state, the data dir and a history of each apply, so a later upgrade or teardown needs only the folder. The local page lists the instances, their links and their health. See [docs/guides/cluster-folders.md](../../docs/guides/cluster-folders.md).

When you add a variable to a root, add its question in `cmd/statefs-clusters/questions.go` and its line in the root's templates. `go test ./cmd/statefs-clusters` fails until you do.

## The chart it installs

`modules/install` installs `deploy/charts/statefs` from this checkout (`statefs_chart` points elsewhere). It sets only what differs from the chart's defaults: the external database (`directory.externalDSNSecret`), the members' S3 tier (`group.s3`), the hosts and TLS, the images, and sign-in (`directory.auth.oidc`, `directory.userConsole.oidc`). `terraform output` does not show the values; `module.install.statefs_values` does, in `terraform console`.
