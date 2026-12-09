# AWS: credentials from your profile or environment (AWS_PROFILE,
# AWS_ACCESS_KEY_ID, SSO). Set aws_profile to name a profile here.
provider "aws" {
  region  = var.region
  profile = var.aws_profile

  # Static: a random instance label is unknown at the first plan, and an
  # unknown default tag makes the provider's final plan inconsistent. The
  # instance tag goes to each module as tags instead.
  default_tags {
    tags = { "managed-by" = "terraform" }
  }
}

# Kubernetes and Helm talk to the NEW cluster only: its endpoint and CA
# come from the cluster this configuration creates, and a short-lived
# token from `aws eks get-token` (the AWS CLI) on each run. No kubeconfig
# file and no kube context is read, and no token lands in state.
locals {
  eks_token_args = concat(
    ["eks", "get-token", "--cluster-name", module.kubernetes.name, "--region", var.region, "--output", "json"],
    var.aws_profile == null ? [] : ["--profile", var.aws_profile],
  )
}

provider "kubernetes" {
  host                   = module.kubernetes.endpoint
  cluster_ca_certificate = module.kubernetes.cluster_ca_certificate

  exec {
    api_version = "client.authentication.k8s.io/v1beta1"
    command     = "aws"
    args        = local.eks_token_args
  }
}

provider "helm" {
  kubernetes = {
    host                   = module.kubernetes.endpoint
    cluster_ca_certificate = module.kubernetes.cluster_ca_certificate
    exec = {
      api_version = "client.authentication.k8s.io/v1beta1"
      command     = "aws"
      args        = local.eks_token_args
    }
  }
}
