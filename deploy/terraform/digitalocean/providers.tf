# DigitalOcean: the API token from DIGITALOCEAN_ACCESS_TOKEN, and a Spaces key
# from SPACES_ACCESS_KEY_ID / SPACES_SECRET_ACCESS_KEY (buckets are made
# through the Spaces S3 API).
provider "digitalocean" {}

# Kubernetes and Helm talk to the NEW cluster only: its endpoint, CA and
# token come from the cluster this configuration creates. No kubeconfig
# file and no kube context is read.
provider "kubernetes" {
  host                   = module.kubernetes.endpoint
  token                  = module.kubernetes.token
  cluster_ca_certificate = module.kubernetes.cluster_ca_certificate
}

provider "helm" {
  kubernetes = {
    host                   = module.kubernetes.endpoint
    token                  = module.kubernetes.token
    cluster_ca_certificate = module.kubernetes.cluster_ca_certificate
  }
}
