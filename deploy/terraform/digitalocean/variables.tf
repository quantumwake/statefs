# ---- where ------------------------------------------------------------------

variable "parent_domain" {
  description = "A domain you ALREADY delegated to DigitalOcean DNS, for example inst.example.com. The instance gets <instance>.<parent_domain> and *.<instance>.<parent_domain>."
  type        = string

  validation {
    condition     = can(regex("^([a-z0-9]([a-z0-9-]*[a-z0-9])?\\.)+[a-z]{2,}$", var.parent_domain))
    error_message = "parent_domain is a lowercase domain name, for example inst.example.com."
  }
}

variable "instance" {
  description = "The instance label, the first part of its domain. null = three random words, for example red-beard-pelican."
  type        = string
  default     = null

  validation {
    condition     = var.instance == null || can(regex("^[a-z0-9]([a-z0-9-]{0,22}[a-z0-9])?$", var.instance))
    error_message = "instance is 1-24 lowercase letters, digits or dashes, not starting or ending with a dash."
  }
}

variable "region" {
  description = "DigitalOcean region slug for the cluster, the database and the bucket. Pick one that has Spaces (for example nyc3, sfo3, ams3, fra1, sgp1, syd1)."
  type        = string
  default     = "nyc3"
}

variable "vpc_ip_range" {
  description = "Private IP range of the new VPC. null lets DigitalOcean pick one that does not overlap your other VPCs."
  type        = string
  default     = null
}

# ---- Kubernetes -------------------------------------------------------------

variable "kubernetes_version_prefix" {
  description = "Kubernetes version prefix, for example \"1.34.\". Empty = the newest DigitalOcean offers."
  type        = string
  default     = ""
}

variable "node_size" {
  description = "Droplet size of each node."
  type        = string
  default     = "s-2vcpu-4gb"
}

variable "node_count" {
  description = "Number of nodes. At least members: two members of a group never share a node."
  type        = number
  default     = 3

  validation {
    condition     = var.node_count >= var.members
    error_message = "node_count must be at least members: two members of a group never share a node."
  }
}

variable "ha_control_plane" {
  description = "High-availability Kubernetes control plane (billed separately)."
  type        = bool
  default     = false
}

variable "control_plane_allowed_cidrs" {
  description = "When set, only these CIDRs reach the Kubernetes API. Include the address you run terraform from."
  type        = list(string)
  default     = []
}

# ---- database ---------------------------------------------------------------

variable "database_source" {
  description = "managed: Terraform makes a new managed PostgreSQL (db_size, db_node_count, postgres_version). existing: the directory uses a PostgreSQL that you have (existing_database). See docs/guides/deploy-digitalocean.md."
  type        = string
  default     = "managed"

  validation {
    condition     = contains(["managed", "existing"], var.database_source)
    error_message = "database_source is managed or existing."
  }
}

variable "existing_database" {
  description = <<-EOT
    The PostgreSQL that you have (database_source = "existing"). Give host and user,
    and export the password as TF_VAR_database_password. Or give dsn_secret: a Secret
    in the statefs namespace whose key holds the whole connection string; Terraform
    then reads no host, user or password.
  EOT
  type = object({
    host    = optional(string, "")
    port    = optional(number, 5432)
    name    = optional(string, "statefs")
    user    = optional(string, "")
    sslmode = optional(string, "require")
    dsn_secret = optional(object({
      name = string
      key  = optional(string, "externalDSN")
    }))
  })
  default = null

  validation {
    condition = var.database_source == "managed" || (
      try(var.existing_database.dsn_secret.name, "") != "" ||
      (try(var.existing_database.host, "") != "" && try(var.existing_database.user, "") != "")
    )
    error_message = "With database_source = \"existing\", set existing_database.host and existing_database.user, or existing_database.dsn_secret."
  }

  validation {
    condition     = var.existing_database == null || contains(["disable", "allow", "prefer", "require", "verify-ca", "verify-full"], try(var.existing_database.sslmode, ""))
    error_message = "existing_database.sslmode is a libpq sslmode: disable, allow, prefer, require, verify-ca or verify-full."
  }
}

variable "database_password" {
  description = "Password of existing_database.user. Set it as TF_VAR_database_password on every run. Never in state."
  type        = string
  default     = null
  sensitive   = true
  ephemeral   = true

  validation {
    condition     = var.database_source == "managed" || try(var.existing_database.dsn_secret.name, "") != "" || var.database_password != null
    error_message = "With existing_database.host, export TF_VAR_database_password=..."
  }
}

variable "database_password_revision" {
  description = "Raise by one to write a new database_password into the cluster."
  type        = number
  default     = 1
}

variable "db_size" {
  description = "Managed PostgreSQL node size (database_source = \"managed\"). db-s-1vcpu-1gb allows 22 connections: keep 3 x db_max_open_conns below it."
  type        = string
  default     = "db-s-1vcpu-1gb"
}

variable "db_node_count" {
  description = "PostgreSQL nodes: 1 = no standby, 2 or 3 = standbys for failover."
  type        = number
  default     = 1
}

variable "db_max_open_conns" {
  description = "Directory connection pool per pod. During a rolling update 3 pods run: 3 x this must fit the database's limit."
  type        = number
  default     = 6
}

variable "postgres_version" {
  description = "PostgreSQL major version."
  type        = string
  default     = "16"
}

# ---- statefs ----------------------------------------------------------------

variable "image_registry" {
  description = "Registry path of your statefs images, for example registry.digitalocean.com/acme. See docs/guides/deploy-digitalocean.md, \"Build and push the images\"."
  type        = string
}

variable "image_tag" {
  description = "Tag of the statefs images."
  type        = string
}

variable "registry_integration" {
  description = "Let the cluster pull from this account's DigitalOcean Container Registry without a pull secret."
  type        = bool
  default     = false
}

variable "image_pull_server" {
  description = "Registry host for a pull secret (another private registry). Empty = no pull secret."
  type        = string
  default     = ""
}

variable "image_pull_username" {
  description = "User name for the pull secret."
  type        = string
  default     = ""
}

variable "image_pull_password" {
  description = "Password or token for the pull secret. Set it as TF_VAR_image_pull_password. Never in state."
  type        = string
  default     = null
  sensitive   = true
  ephemeral   = true
}

variable "members" {
  description = "Members in the replication group: one leader, the rest replicas."
  type        = number
  default     = 3
}

variable "member_storage" {
  description = "Volume size per member."
  type        = string
  default     = "20Gi"
}

variable "statefs_chart" {
  description = "The statefs umbrella chart. null = deploy/charts/statefs in this repository."
  type        = string
  default     = null
}

variable "live_tail_streams" {
  description = "Live tails that one member serves at once. 0 leaves the route off, and clients poll."
  type        = number
  default     = 256
  validation {
    condition     = var.live_tail_streams >= 0 && floor(var.live_tail_streams) == var.live_tail_streams
    error_message = "live_tail_streams is a whole number, 0 or more."
  }
}

variable "query_cache_size" {
  description = "Size limit of the volume of the query service block cache, an emptyDir at /cache, for example 8Gi. The service does not keep the cache under it: a larger cache can make Kubernetes restart the query pod. \"\" turns the cache off."
  type        = string
  default     = "8Gi"
  validation {
    condition     = can(regex("^([1-9][0-9]*(Mi|Gi))?$", var.query_cache_size))
    error_message = "query_cache_size is a size such as 8Gi or 512Mi, or \"\"."
  }
}

variable "extra_values" {
  description = "More values files (YAML strings) for the statefs chart, applied last."
  type        = list(string)
  default     = []
}

# ---- certificates -----------------------------------------------------------

variable "letsencrypt_email" {
  description = "Email Let's Encrypt sends certificate notices to."
  type        = string
}

variable "letsencrypt_staging" {
  description = "Use the Let's Encrypt staging server (browsers do not trust it). For trial runs."
  type        = bool
  default     = false
}

variable "dns01_token" {
  description = "DigitalOcean API token cert-manager uses to write the DNS-01 TXT record. Set it as TF_VAR_dns01_token on every run. Never in state."
  type        = string
  sensitive   = true
  ephemeral   = true
}

variable "dns01_token_revision" {
  description = "Raise by one to write a new dns01_token into the cluster."
  type        = number
  default     = 1
}

# ---- sign-in ----------------------------------------------------------------

variable "oidc" {
  description = "Your identity provider (OpenID Connect). null = no SSO yet: people sign in with a password or a key pair. See docs/guides/deploy-digitalocean.md."
  type = object({
    issuer    = string
    client_id = string
    audiences = optional(list(string), [])
    signup    = optional(string, "invite")
    label     = optional(string, "")
    # The scope the CLIs ask for. offline_access gives them a refresh
    # token, so a CLI sign-in lasts longer than one id_token.
    cli_scope = optional(string, "openid profile email offline_access")
    # The scope the home portal asks for. email puts the address in the
    # id_token, which an invitation for one address needs.
    console_scope = optional(string, "openid profile email")
  })
  default = null

  validation {
    condition     = var.oidc == null || (contains(split(" ", try(var.oidc.cli_scope, "")), "openid") && contains(split(" ", try(var.oidc.console_scope, "")), "openid"))
    error_message = "oidc.cli_scope and oidc.console_scope must include openid."
  }

  validation {
    condition     = var.oidc == null || can(regex("^https://", var.oidc.issuer))
    error_message = "oidc.issuer starts with https://."
  }

  validation {
    condition     = var.oidc == null || contains(["open", "invite", "closed"], try(var.oidc.signup, ""))
    error_message = "oidc.signup is open, invite or closed."
  }
}
