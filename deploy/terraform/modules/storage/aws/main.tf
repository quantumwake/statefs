# A new S3 bucket for the members' S3 tier (private, encrypted, no
# public access), and a NEW IAM user whose access key can use this
# bucket only.
#
# Why a key and not a pod identity: the member builds its S3 client
# from static keys or from nothing (pkg/tier/s3env.go), so a role
# bound to the pods would go unused today. When the member reads the
# SDK's default credential chain, swap the user for an EKS pod identity.

terraform {
  required_version = ">= 1.11.4"
  required_providers {
    aws = { source = "hashicorp/aws", version = ">= 6.0" }
  }
}

variable "bucket_name" {
  description = "Bucket name. Unique across all of S3."
  type        = string
}

variable "user_name" {
  description = "Name of the IAM user the members sign in as."
  type        = string
}

variable "region" {
  description = "Region of the bucket (the provider's region)."
  type        = string
}

variable "tags" {
  description = "Tags on every resource."
  type        = map(string)
  default     = {}
}

resource "aws_s3_bucket" "this" {
  bucket = var.bucket_name
  tags   = var.tags

  lifecycle {
    # The members' compacted blocks live here. Removing the instance
    # takes a deliberate edit: see docs/guides/self-host.md.
    prevent_destroy = true
  }
}

resource "aws_s3_bucket_public_access_block" "this" {
  bucket                  = aws_s3_bucket.this.id
  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}

resource "aws_s3_bucket_ownership_controls" "this" {
  bucket = aws_s3_bucket.this.id
  rule {
    object_ownership = "BucketOwnerEnforced"
  }
}

resource "aws_s3_bucket_server_side_encryption_configuration" "this" {
  bucket = aws_s3_bucket.this.id
  rule {
    apply_server_side_encryption_by_default {
      sse_algorithm = "AES256"
    }
  }
}

resource "aws_iam_user" "members" {
  name = var.user_name
  tags = var.tags
}

data "aws_iam_policy_document" "bucket" {
  statement {
    sid       = "Bucket"
    actions   = ["s3:ListBucket", "s3:GetBucketLocation"]
    resources = [aws_s3_bucket.this.arn]
  }
  statement {
    sid = "Objects"
    actions = [
      "s3:GetObject",
      "s3:PutObject",
      "s3:DeleteObject",
      "s3:AbortMultipartUpload",
      "s3:ListMultipartUploadParts",
    ]
    resources = ["${aws_s3_bucket.this.arn}/*"]
  }
}

resource "aws_iam_user_policy" "bucket" {
  name   = "statefs-bucket"
  user   = aws_iam_user.members.name
  policy = data.aws_iam_policy_document.bucket.json
}

# The secret is in Terraform state.
resource "aws_iam_access_key" "members" {
  user = aws_iam_user.members.name
}

output "bucket" {
  description = "Bucket name."
  value       = aws_s3_bucket.this.bucket
}

output "endpoint" {
  description = "S3 endpoint. Empty = AWS S3 itself."
  value       = ""
}

output "region" {
  description = "Region the S3 client signs for."
  value       = var.region
}

output "path_style" {
  description = "AWS S3 takes virtual-host style."
  value       = false
}

output "access_key_id" {
  description = "Access key id the members use."
  value       = aws_iam_access_key.members.id
}

output "secret_access_key" {
  description = "Secret key the members use. It is in Terraform state."
  value       = aws_iam_access_key.members.secret
  sensitive   = true
}

output "policy_resources" {
  description = "Every resource the key's policy names, for tests and review."
  value       = flatten([for s in data.aws_iam_policy_document.bucket.statement : s.resources])
}
