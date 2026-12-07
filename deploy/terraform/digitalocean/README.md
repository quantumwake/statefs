# statefs on DigitalOcean

The steps are in [docs/guides/deploy-digitalocean.md](../../../docs/guides/deploy-digitalocean.md). In short:

```bash
export DIGITALOCEAN_ACCESS_TOKEN=...                 # API token, write access
export SPACES_ACCESS_KEY_ID=...               # Spaces key, to make the bucket
export SPACES_SECRET_ACCESS_KEY=...
export TF_VAR_dns01_token=...                 # token with domain scopes only, for cert-manager
cp terraform.tfvars.example terraform.tfvars  # then set your values
terraform init
terraform plan
terraform apply
terraform output
```

It makes: a VPC, a DOKS cluster, a Managed PostgreSQL with a firewall that admits only that cluster (or, with `database_source = "existing"`, nothing: the directory uses a PostgreSQL you have), a Spaces bucket with a Spaces key for that bucket only, two A records in your DigitalOcean DNS domain, and in the cluster ingress-nginx, cert-manager and statefs.

## Remote state

State holds the database password, the Spaces key and a short-lived cluster token. Keep it in a private Spaces bucket of its own (made by hand, not by this configuration). Add to `versions.tf`:

```hcl
terraform {
  backend "s3" {
    bucket                      = "your-state-bucket"
    key                         = "statefs/<instance>.tfstate"
    region                      = "us-east-1" # any value; the endpoint decides
    endpoints                   = { s3 = "https://nyc3.digitaloceanspaces.com" }
    skip_credentials_validation = true
    skip_requesting_account_id  = true
    skip_region_validation      = true
    skip_s3_checksum            = true
    use_path_style              = true
  }
}
```

Then `terraform init` with `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` set to a Spaces key for that bucket.

## Notes

- The directory signs in to PostgreSQL as `doadmin`: from PostgreSQL 15 a new user cannot create tables until it is granted, and Terraform cannot reach the private database to grant it. The database cluster serves this instance only.
- The Kubernetes version is the newest DigitalOcean offers at creation (`kubernetes_version_prefix` narrows it). Terraform does not upgrade it afterwards: upgrade on purpose.
- DOKS enforces NetworkPolicy (Cilium), so the charts' console and query policies are on.
