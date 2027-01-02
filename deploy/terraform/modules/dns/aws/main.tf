# Records in a Route 53 public hosted zone you ALREADY delegated:
#   <instance>.<parent>    and    *.<instance>.<parent>
# both CNAMEs to the ingress load balancer's host name. Every statefs
# host (directory., home., console., query., group-a-0. ...) is under
# the wildcard. The zone itself is looked up, never created or changed.
#
# It also gives cert-manager an EKS pod identity that may change TXT
# records in this zone only, for the Let's Encrypt DNS-01 challenge.

terraform {
  required_version = ">= 1.11.4"
  required_providers {
    aws = { source = "hashicorp/aws", version = ">= 6.0" }
  }
}

variable "parent_domain" {
  description = "Name of the delegated public hosted zone, for example inst.example.com."
  type        = string
}

variable "instance" {
  description = "The instance label: the records are <instance>.<parent_domain> and *.<instance>.<parent_domain>."
  type        = string
}

variable "ingress_hostname" {
  description = "Host name of the ingress load balancer."
  type        = string
}

variable "cluster_name" {
  description = "EKS cluster for cert-manager's pod identity."
  type        = string
}

variable "cert_manager_namespace" {
  description = "Namespace of cert-manager."
  type        = string
  default     = "cert-manager"
}

variable "cert_manager_service_account" {
  description = "Service account of cert-manager's controller."
  type        = string
  default     = "cert-manager"
}

variable "ttl" {
  description = "Record TTL in seconds."
  type        = number
  default     = 300
}

variable "tags" {
  description = "Tags on the IAM role."
  type        = map(string)
  default     = {}
}

# Reads the zone you delegated. It changes nothing in it but the records
# below.
data "aws_route53_zone" "parent" {
  name         = var.parent_domain
  private_zone = false
}

locals {
  domain = "${var.instance}.${var.parent_domain}"
}

resource "aws_route53_record" "apex" {
  zone_id = data.aws_route53_zone.parent.zone_id
  name    = local.domain
  type    = "CNAME"
  ttl     = var.ttl
  records = [var.ingress_hostname]

  lifecycle {
    precondition {
      condition     = var.ingress_hostname != ""
      error_message = "The ingress load balancer has no address yet. Run terraform apply again in a minute."
    }
  }
}

resource "aws_route53_record" "wildcard" {
  zone_id = data.aws_route53_zone.parent.zone_id
  name    = "*.${local.domain}"
  type    = "CNAME"
  ttl     = var.ttl
  records = [var.ingress_hostname]
}

# ---- cert-manager DNS-01 identity ----------------------------------------

data "aws_iam_policy_document" "assume" {
  statement {
    actions = ["sts:AssumeRole", "sts:TagSession"]
    principals {
      type        = "Service"
      identifiers = ["pods.eks.amazonaws.com"]
    }
  }
}

data "aws_iam_policy_document" "dns01" {
  statement {
    sid       = "Change"
    actions   = ["route53:GetChange"]
    resources = ["arn:aws:route53:::change/*"]
  }
  statement {
    sid       = "Records"
    actions   = ["route53:ChangeResourceRecordSets", "route53:ListResourceRecordSets"]
    resources = ["arn:aws:route53:::hostedzone/${data.aws_route53_zone.parent.zone_id}"]
  }
  statement {
    sid       = "Zones"
    actions   = ["route53:ListHostedZonesByName"]
    resources = ["*"]
  }
}

resource "aws_iam_role" "cert_manager" {
  name               = "${var.cluster_name}-cert-manager"
  assume_role_policy = data.aws_iam_policy_document.assume.json
  tags               = var.tags
}

resource "aws_iam_role_policy" "cert_manager" {
  name   = "route53-dns01"
  role   = aws_iam_role.cert_manager.id
  policy = data.aws_iam_policy_document.dns01.json
}

resource "aws_eks_pod_identity_association" "cert_manager" {
  cluster_name    = var.cluster_name
  namespace       = var.cert_manager_namespace
  service_account = var.cert_manager_service_account
  role_arn        = aws_iam_role.cert_manager.arn
  tags            = var.tags
}

output "domain" {
  description = "The instance's domain: <instance>.<parent_domain>."
  value       = local.domain
}

output "zone_id" {
  description = "Hosted zone id (cert-manager's solver needs it)."
  value       = data.aws_route53_zone.parent.zone_id
}

output "cert_manager_identity" {
  description = "Depends on cert-manager's pod identity: install cert-manager after this is known."
  value       = aws_eks_pod_identity_association.cert_manager.association_id
}

output "ready" {
  description = "Known once both records exist: install statefs after it (members register by host name)."
  value       = "${aws_route53_record.apex.id}/${aws_route53_record.wildcard.id}"
}

output "records" {
  description = "The records, for tests and review."
  value = [
    { name = aws_route53_record.apex.name, type = aws_route53_record.apex.type, value = one(aws_route53_record.apex.records) },
    { name = aws_route53_record.wildcard.name, type = aws_route53_record.wildcard.type, value = one(aws_route53_record.wildcard.records) },
  ]
}
