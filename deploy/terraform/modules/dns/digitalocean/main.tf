# Two records in a domain you ALREADY delegated to DigitalOcean DNS:
#   <instance>.<parent>    and    *.<instance>.<parent>
# both pointing at the ingress load balancer. Every statefs host
# (directory., home., console., query., group-a-0. ...) is under the
# wildcard. The domain itself is not created or changed here.

terraform {
  required_version = ">= 1.11.4"
  required_providers {
    digitalocean = { source = "digitalocean/digitalocean", version = ">= 2.109" }
  }
}

variable "parent_domain" {
  description = "The delegated domain in DigitalOcean DNS, for example inst.example.com."
  type        = string
}

variable "instance" {
  description = "The instance label: the records are <instance>.<parent_domain> and *.<instance>.<parent_domain>."
  type        = string
}

variable "ingress_ip" {
  description = "Public IPv4 address of the ingress load balancer."
  type        = string
}

variable "ttl" {
  description = "Record TTL in seconds."
  type        = number
  default     = 300
}

resource "digitalocean_record" "apex" {
  domain = var.parent_domain
  type   = "A"
  name   = var.instance
  value  = var.ingress_ip
  ttl    = var.ttl

  lifecycle {
    precondition {
      condition     = var.ingress_ip != ""
      error_message = "The ingress load balancer has no address yet. Run terraform apply again in a minute."
    }
  }
}

resource "digitalocean_record" "wildcard" {
  domain = var.parent_domain
  type   = "A"
  name   = "*.${var.instance}"
  value  = var.ingress_ip
  ttl    = var.ttl
}

output "domain" {
  description = "The instance's domain: <instance>.<parent_domain>."
  value       = "${var.instance}.${var.parent_domain}"
}

output "ready" {
  description = "Known once both records exist: install statefs after it (members register by host name)."
  value       = "${digitalocean_record.apex.id}/${digitalocean_record.wildcard.id}"
}

output "records" {
  description = "The records, for tests and review."
  value = [
    { zone = digitalocean_record.apex.domain, name = digitalocean_record.apex.name, type = digitalocean_record.apex.type, value = digitalocean_record.apex.value },
    { zone = digitalocean_record.wildcard.domain, name = digitalocean_record.wildcard.name, type = digitalocean_record.wildcard.type, value = digitalocean_record.wildcard.value },
  ]
}
