# A new managed PostgreSQL cluster for the directory, on the instance's
# VPC. Its firewall admits the Kubernetes cluster and nothing else.

terraform {
  required_version = ">= 1.11.4"
  required_providers {
    digitalocean = { source = "digitalocean/digitalocean", version = ">= 2.109" }
  }
}

variable "name" {
  description = "Database cluster name. Unique in the account."
  type        = string
}

variable "region" {
  description = "DigitalOcean region slug. Use the cluster's region."
  type        = string
}

variable "vpc_id" {
  description = "VPC the database joins. It has a private address there."
  type        = string
}

variable "kubernetes_cluster_id" {
  description = "The only client the database firewall admits."
  type        = string
}

variable "postgres_version" {
  description = "PostgreSQL major version."
  type        = string
  default     = "16"
}

variable "size" {
  description = "Database node size slug."
  type        = string
}

variable "node_count" {
  description = "Database nodes: 1 = no standby; 2 or 3 adds standbys for failover."
  type        = number
  default     = 1
}

variable "database" {
  description = "Name of the database the directory uses."
  type        = string
  default     = "statefs"
}

variable "tags" {
  description = "Tags on the database cluster."
  type        = list(string)
  default     = []
}

resource "digitalocean_database_cluster" "this" {
  name                 = var.name
  engine               = "pg"
  version              = var.postgres_version
  size                 = var.size
  region               = var.region
  node_count           = var.node_count
  private_network_uuid = var.vpc_id
  tags                 = var.tags

  lifecycle {
    # The directory's tenants, identities and keys live here. Removing
    # the instance takes a deliberate edit: see docs/guides/deploy-digitalocean.md.
    prevent_destroy = true
  }
}

resource "digitalocean_database_db" "statefs" {
  cluster_id = digitalocean_database_cluster.this.id
  name       = var.database
}

resource "digitalocean_database_firewall" "this" {
  cluster_id = digitalocean_database_cluster.this.id

  rule {
    type  = "k8s"
    value = var.kubernetes_cluster_id
  }
}

# The directory signs in as the cluster's admin user (doadmin), whose
# password DigitalOcean generates; it is in Terraform state. Why not a
# user of its own: from PostgreSQL 15 a new user may not create tables in
# the public schema until someone GRANTs it, and this database is
# private to the VPC, so Terraform cannot run that GRANT. The database
# cluster serves this instance only.
locals {
  dsn = format(
    "postgres://%s:%s@%s:%d/%s?sslmode=require",
    digitalocean_database_cluster.this.user,
    urlencode(digitalocean_database_cluster.this.password),
    digitalocean_database_cluster.this.private_host,
    digitalocean_database_cluster.this.port,
    digitalocean_database_db.statefs.name,
  )
}

output "id" {
  description = "Database cluster id."
  value       = digitalocean_database_cluster.this.id
}

output "private_host" {
  description = "Private host name, reachable only inside the VPC."
  value       = digitalocean_database_cluster.this.private_host
}

output "port" {
  description = "PostgreSQL port."
  value       = digitalocean_database_cluster.this.port
}

output "dsn" {
  description = "Connection string for the directory (private host, TLS required). Holds the password."
  value       = local.dsn
  sensitive   = true
}

output "ready" {
  description = "Known once the firewall admits the cluster: install the directory after it."
  value       = digitalocean_database_firewall.this.id
}

output "firewall_rules" {
  description = "The firewall's rules, for tests and review."
  value       = [for r in digitalocean_database_firewall.this.rule : { type = r.type, value = r.value }]
}
