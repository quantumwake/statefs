# A new DOKS cluster in the instance's VPC, with one node pool.

terraform {
  required_version = ">= 1.11.4"
  required_providers {
    digitalocean = { source = "digitalocean/digitalocean", version = ">= 2.109" }
  }
}

variable "name" {
  description = "Cluster name. Unique in the account."
  type        = string
}

variable "region" {
  description = "DigitalOcean region slug."
  type        = string
}

variable "vpc_id" {
  description = "VPC the cluster's nodes join."
  type        = string
}

variable "version_prefix" {
  description = "Kubernetes version prefix, for example \"1.34.\". Empty = the newest version DigitalOcean offers."
  type        = string
  default     = ""
}

variable "node_size" {
  description = "Droplet size slug for every node."
  type        = string
}

variable "node_count" {
  description = "Number of nodes. Keep it at least the number of members: members of one group never share a node."
  type        = number
}

variable "ha_control_plane" {
  description = "Run the control plane in high-availability mode (billed separately)."
  type        = bool
  default     = false
}

variable "registry_integration" {
  description = "Let the cluster pull from this account's DigitalOcean Container Registry."
  type        = bool
  default     = false
}

variable "control_plane_allowed_cidrs" {
  description = "When non-empty, only these CIDRs reach the Kubernetes API. Include the address Terraform runs from."
  type        = list(string)
  default     = []
}

variable "tags" {
  description = "Tags on the cluster and its nodes."
  type        = list(string)
  default     = []
}

# Lists the versions DigitalOcean offers; it reads no existing cluster.
data "digitalocean_kubernetes_versions" "this" {
  version_prefix = var.version_prefix == "" ? null : var.version_prefix
}

resource "digitalocean_kubernetes_cluster" "this" {
  name                 = var.name
  region               = var.region
  version              = data.digitalocean_kubernetes_versions.this.latest_version
  vpc_uuid             = var.vpc_id
  ha                   = var.ha_control_plane
  registry_integration = var.registry_integration
  auto_upgrade         = false
  surge_upgrade        = true
  tags                 = var.tags

  node_pool {
    name       = "${var.name}-pool"
    size       = var.node_size
    node_count = var.node_count
    tags       = var.tags
  }

  dynamic "control_plane_firewall" {
    for_each = length(var.control_plane_allowed_cidrs) > 0 ? [1] : []
    content {
      enabled           = true
      allowed_addresses = var.control_plane_allowed_cidrs
    }
  }

  lifecycle {
    # A newer latest_version must not replace a running cluster: upgrade
    # it on purpose (doctl or the control panel), then raise the prefix.
    ignore_changes = [version]
  }
}

output "id" {
  description = "Cluster id. The database firewall admits it by this id."
  value       = digitalocean_kubernetes_cluster.this.id
}

output "name" {
  description = "Cluster name."
  value       = digitalocean_kubernetes_cluster.this.name
}

output "endpoint" {
  description = "Kubernetes API endpoint."
  value       = digitalocean_kubernetes_cluster.this.endpoint
}

output "cluster_ca_certificate" {
  description = "PEM CA certificate of the Kubernetes API."
  value       = base64decode(digitalocean_kubernetes_cluster.this.kube_config[0].cluster_ca_certificate)
}

output "token" {
  description = "Short-lived API token Terraform uses to install the charts. It is in Terraform state."
  value       = digitalocean_kubernetes_cluster.this.kube_config[0].token
  sensitive   = true
}

output "kubeconfig_command" {
  description = "Command that writes a kubeconfig for this cluster to ./kubeconfig."
  value       = "doctl kubernetes cluster kubeconfig show ${digitalocean_kubernetes_cluster.this.name} > kubeconfig && chmod 600 kubeconfig"
}
