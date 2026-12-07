terraform {
  # 1.11: write-only arguments (the registry password never reaches
  # state) and mock providers for `terraform test`.
  required_version = ">= 1.11"

  required_providers {
    aws        = { source = "hashicorp/aws", version = "~> 6.75" }
    helm       = { source = "hashicorp/helm", version = "~> 3.3" }
    kubernetes = { source = "hashicorp/kubernetes", version = "~> 3.6" }
    random     = { source = "hashicorp/random", version = "~> 3.9" }
  }

  # State holds the database password and the bucket key. Keep it in an
  # encrypted remote backend, for example a private, encrypted S3 bucket
  # with use_lockfile (see README.md). Local state by default.
  # backend "s3" {}
}
