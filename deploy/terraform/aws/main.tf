# One statefs instance on AWS, from nothing: a VPC (public and private
# subnets, one NAT gateway), an EKS cluster, an RDS PostgreSQL, an S3
# bucket with its own key, DNS records in your delegated Route 53 zone,
# and the charts. It creates only new resources: it reads no existing
# cluster, database or bucket.

# A generated label is three words, for example red-beard-pelican: easy
# to read, say and type. A label longer than 24 characters (the limit in
# variables.tf) becomes its last two words, cut to 19 characters, and
# four characters of random_string.
resource "random_pet" "instance" {
  length = 3
}

resource "random_string" "instance" {
  length  = 8
  lower   = true
  upper   = false
  numeric = true
  special = false
}

# Lists the zones of the region; it reads nothing of yours.
data "aws_availability_zones" "available" {
  state = "available"
}

locals {
  pet_words          = split("-", random_pet.instance.id)
  generated_instance = length(random_pet.instance.id) <= 24 ? random_pet.instance.id : "${trim(substr(join("-", slice(local.pet_words, 1, 3)), 0, 19), "-")}-${substr(random_string.instance.result, 0, 4)}"
  instance           = coalesce(var.instance, local.generated_instance)
  name               = "statefs-${local.instance}"
  domain             = "${local.instance}.${var.parent_domain}"
  azs                = slice(data.aws_availability_zones.available.names, 0, var.availability_zones)
  tags = {
    "statefs/instance" = local.instance
  }
}

module "network" {
  source             = "../modules/network/aws"
  name               = local.name
  cidr               = var.vpc_cidr
  availability_zones = local.azs
  cluster_name       = local.name
  tags               = local.tags
}

module "kubernetes" {
  source               = "../modules/kubernetes/aws"
  name                 = local.name
  kubernetes_version   = var.kubernetes_version
  subnet_ids           = concat(module.network.private_subnet_ids, module.network.public_subnet_ids)
  node_subnet_ids      = module.network.private_subnet_ids
  node_instance_type   = var.node_instance_type
  node_count           = var.node_count
  public_access_cidrs  = var.api_allowed_cidrs
  admin_principal_arns = var.admin_principal_arns
  network_ready        = module.network.ready
  tags                 = local.tags
}

module "database" {
  source                   = "../modules/database/aws"
  name                     = local.name
  vpc_id                   = module.network.vpc_id
  subnet_ids               = module.network.private_subnet_ids
  client_security_group_id = module.kubernetes.cluster_security_group_id
  postgres_version         = var.postgres_version
  instance_class           = var.db_instance_class
  allocated_storage_gib    = var.db_allocated_storage_gib
  multi_az                 = var.db_multi_az
  tags                     = local.tags
}

module "storage" {
  source      = "../modules/storage/aws"
  bucket_name = local.name
  user_name   = "${local.name}-members"
  region      = var.region
  tags        = local.tags
}

module "install" {
  source = "../modules/install"

  domain              = local.domain
  letsencrypt_email   = var.letsencrypt_email
  letsencrypt_staging = var.letsencrypt_staging
  dns01 = {
    provider        = "route53"
    route53_zone_id = module.dns.zone_id
    route53_region  = var.region
  }
  cluster_ready      = module.kubernetes.ready
  cert_manager_ready = module.dns.cert_manager_identity

  # A Network Load Balancer in the public subnets.
  ingress_service_annotations = {
    "service.beta.kubernetes.io/aws-load-balancer-type" = "nlb"
  }

  statefs_chart       = var.statefs_chart
  image_registry      = var.image_registry
  image_tag           = var.image_tag
  image_pull_server   = var.image_pull_server
  image_pull_username = var.image_pull_username
  image_pull_password = var.image_pull_password

  database_dsn      = module.database.dsn
  db_max_open_conns = var.db_max_open_conns
  # Members register by their public host name, so the records come first.
  statefs_ready = "${module.database.ready}/${module.dns.ready}"

  s3 = {
    bucket        = module.storage.bucket
    endpoint      = module.storage.endpoint
    region        = module.storage.region
    path_style    = module.storage.path_style
    access_key_id = module.storage.access_key_id
  }
  s3_secret_access_key = module.storage.secret_access_key

  members        = var.members
  member_storage = var.member_storage
  # The VPC CNI enforces NetworkPolicy only when you turn that on.
  network_policy = false
  oidc           = var.oidc
  extra_values   = var.extra_values

  live_tail_streams = var.live_tail_streams
  query_cache_size  = var.query_cache_size
}

module "dns" {
  source           = "../modules/dns/aws"
  parent_domain    = var.parent_domain
  instance         = local.instance
  ingress_hostname = module.install.ingress_hostname
  cluster_name     = module.kubernetes.name
  tags             = local.tags
}
