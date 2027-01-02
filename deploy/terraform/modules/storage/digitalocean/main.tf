# A new Spaces bucket for the members' S3 tier, and a NEW Spaces access
# key that can read and write this bucket only.
#
# Creating the bucket needs a Spaces key of your own (the provider talks
# to the S3 API for buckets): export SPACES_ACCESS_KEY_ID and
# SPACES_SECRET_ACCESS_KEY before terraform runs. The key the members
# use is a different one, created here and scoped to this bucket.

terraform {
  required_version = ">= 1.11.4"
  required_providers {
    digitalocean = { source = "digitalocean/digitalocean", version = ">= 2.109" }
  }
}

variable "bucket_name" {
  description = "Bucket name. Unique across all of Spaces in the region."
  type        = string
}

variable "region" {
  description = "Spaces region slug (Spaces is not in every region)."
  type        = string
}

variable "key_name" {
  description = "Name of the access key the members use."
  type        = string
}

resource "digitalocean_spaces_bucket" "this" {
  name   = var.bucket_name
  region = var.region
  acl    = "private"

  versioning {
    enabled = false
  }

  lifecycle {
    # The members' compacted blocks live here. Removing the instance
    # takes a deliberate edit: see docs/guides/deploy-digitalocean.md.
    prevent_destroy = true
  }
}

# The secret key is in Terraform state.
resource "digitalocean_spaces_key" "members" {
  name = var.key_name

  grant {
    bucket     = digitalocean_spaces_bucket.this.name
    permission = "readwrite"
  }
}

output "bucket" {
  description = "Bucket name."
  value       = digitalocean_spaces_bucket.this.name
}

output "endpoint" {
  description = "S3 endpoint of the bucket's region."
  value       = "https://${var.region}.digitaloceanspaces.com"
}

output "region" {
  description = "Region the S3 client signs for."
  value       = var.region
}

output "path_style" {
  description = "Path-style addressing (bucket in the path). Spaces accepts it."
  value       = true
}

output "access_key_id" {
  description = "Access key id the members use."
  value       = digitalocean_spaces_key.members.access_key
}

output "secret_access_key" {
  description = "Secret key the members use. It is in Terraform state."
  value       = digitalocean_spaces_key.members.secret_key
  sensitive   = true
}

output "grants" {
  description = "The key's grants, for tests and review."
  value       = [for g in digitalocean_spaces_key.members.grant : { bucket = g.bucket, permission = g.permission }]
}
