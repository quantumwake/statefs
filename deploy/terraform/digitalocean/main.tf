# One statefs instance on DigitalOcean, from nothing: a VPC, a DOKS
# cluster, a managed PostgreSQL, a Spaces bucket with its own key, DNS
# records in your delegated domain, and the charts. It creates only new
# resources: it reads no existing cluster, database or bucket.
#
# database_source = "existing" skips the managed PostgreSQL: the
# directory then uses a PostgreSQL that you have. Terraform does not read
# or change that database; it only writes its connection string into the
# cluster (write-only), or names a Secret that holds it.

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

locals {
  pet_words          = split("-", random_pet.instance.id)
  generated_instance = length(random_pet.instance.id) <= 24 ? random_pet.instance.id : "${trim(substr(join("-", slice(local.pet_words, 1, 3)), 0, 19), "-")}-${substr(random_string.instance.result, 0, 4)}"
  instance           = coalesce(var.instance, local.generated_instance)
  name               = "statefs-${local.instance}"
  domain             = "${local.instance}.${var.parent_domain}"
  tags               = ["statefs", local.name]

  managed_database = var.database_source == "managed"
  dsn_secret       = try(var.existing_database.dsn_secret, null)

  # How the connection string reaches the cluster (modules/install).
  install_database_source = local.managed_database ? "terraform" : (local.dsn_secret != null ? "secret" : "write_only")

  # The connection string of an existing database, in two parts around
  # the password, so the parts without it can be shown. A space must be
  # %20 in a URL's user info: urlencode writes "+", and it writes a real
  # "+" as %2B, so every "+" it writes is a space.
  existing_dsn_head = local.install_database_source != "write_only" ? "" : format(
    "postgres://%s:",
    replace(urlencode(var.existing_database.user), "+", "%20"),
  )
  existing_dsn_tail = local.install_database_source != "write_only" ? "" : format(
    "@%s:%d/%s?sslmode=%s",
    var.existing_database.host,
    var.existing_database.port,
    var.existing_database.name,
    var.existing_database.sslmode,
  )
}

# Ephemeral: built from TF_VAR_database_password, so it never reaches
# state or plan.
locals {
  existing_dsn = local.install_database_source == "write_only" && var.database_password != null ? join("", [
    local.existing_dsn_head,
    replace(urlencode(var.database_password), "+", "%20"),
    local.existing_dsn_tail,
  ]) : null
}

module "network" {
  source   = "../modules/network/digitalocean"
  name     = local.name
  region   = var.region
  ip_range = var.vpc_ip_range
}

module "kubernetes" {
  source                      = "../modules/kubernetes/digitalocean"
  name                        = local.name
  region                      = var.region
  vpc_id                      = module.network.id
  version_prefix              = var.kubernetes_version_prefix
  node_size                   = var.node_size
  node_count                  = var.node_count
  ha_control_plane            = var.ha_control_plane
  registry_integration        = var.registry_integration
  control_plane_allowed_cidrs = var.control_plane_allowed_cidrs
  tags                        = local.tags
}

module "database" {
  count                 = local.managed_database ? 1 : 0
  source                = "../modules/database/digitalocean"
  name                  = local.name
  region                = var.region
  vpc_id                = module.network.id
  kubernetes_cluster_id = module.kubernetes.id
  postgres_version      = var.postgres_version
  size                  = var.db_size
  node_count            = var.db_node_count
  tags                  = local.tags
}

moved {
  from = module.database
  to   = module.database[0]
}

module "storage" {
  source      = "../modules/storage/digitalocean"
  bucket_name = local.name
  region      = var.region
  key_name    = "${local.name}-members"
}

module "install" {
  source = "../modules/install"

  domain              = local.domain
  cluster_ready       = module.kubernetes.id
  letsencrypt_email   = var.letsencrypt_email
  letsencrypt_staging = var.letsencrypt_staging
  dns01 = {
    provider = "digitalocean"
  }
  dns01_token          = var.dns01_token
  dns01_token_revision = var.dns01_token_revision

  statefs_chart       = var.statefs_chart
  image_registry      = var.image_registry
  image_tag           = var.image_tag
  image_pull_server   = var.image_pull_server
  image_pull_username = var.image_pull_username
  image_pull_password = var.image_pull_password

  database_source       = local.install_database_source
  database_dsn          = one(module.database[*].dsn)
  database_dsn_wo       = local.existing_dsn
  database_dsn_revision = var.database_password_revision
  database_dsn_secret   = local.dsn_secret
  db_max_open_conns     = var.db_max_open_conns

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
  network_policy = true # DOKS runs Cilium, which enforces NetworkPolicy
  oidc           = var.oidc
  extra_values   = var.extra_values

  live_tail_streams = var.live_tail_streams
  query_cache_size  = var.query_cache_size

  # Members register by their public host name, so the records come first.
  # An existing database is reachable already (your firewall, your work).
  statefs_ready = "${coalesce(one(module.database[*].ready), "existing")}/${module.dns.ready}"
}

module "dns" {
  source        = "../modules/dns/digitalocean"
  parent_domain = var.parent_domain
  instance      = local.instance
  ingress_ip    = module.install.ingress_ip
}
