terraform {
  # 1.11: write-only arguments (the DNS-01 token and the registry
  # password never reach state) and mock providers for `terraform test`.
  # 1.11.4: on 1.11.0 to 1.11.3 the plan tests fail, because a mock
  # returns a value for a write-only attribute.
  required_version = ">= 1.11.4"

  required_providers {
    digitalocean = { source = "digitalocean/digitalocean", version = "~> 2.109" }
    helm         = { source = "hashicorp/helm", version = "~> 3.3" }
    kubernetes   = { source = "hashicorp/kubernetes", version = "~> 3.6" }
    random       = { source = "hashicorp/random", version = "~> 3.9" }
  }

  # State holds the database password, the bucket key and a cluster
  # token. Keep it in an encrypted remote backend, for example a private
  # Spaces bucket (S3 backend, see README.md). Local state by default.
  # backend "s3" {}
}
