# A new VPC for one statefs instance. The Kubernetes cluster and the
# managed database both join it, so the database is reachable on its
# private address and never needs a public one.

terraform {
  required_version = ">= 1.11.4"
  required_providers {
    digitalocean = { source = "digitalocean/digitalocean", version = ">= 2.109" }
  }
}

variable "name" {
  description = "Name of the VPC. Unique per region in the account."
  type        = string
}

variable "region" {
  description = "DigitalOcean region slug, for example nyc3."
  type        = string
}

variable "ip_range" {
  description = "Private IP range of the VPC (CIDR). null lets DigitalOcean choose one that does not overlap your other VPCs."
  type        = string
  default     = null
}

resource "digitalocean_vpc" "this" {
  name        = var.name
  region      = var.region
  ip_range    = var.ip_range
  description = "statefs instance ${var.name}"
}

output "id" {
  description = "VPC id (UUID)."
  value       = digitalocean_vpc.this.id
}

output "ip_range" {
  description = "The VPC's private IP range."
  value       = digitalocean_vpc.this.ip_range
}
