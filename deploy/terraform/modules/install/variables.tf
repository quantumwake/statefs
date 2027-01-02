variable "domain" {
  description = "The instance's domain, <instance>.<parent>. Every host is <name>.<domain>."
  type        = string
}

variable "namespace" {
  description = "Kubernetes namespace of the statefs release."
  type        = string
  default     = "statefs"
}

# ---- ingress and certificates ---------------------------------------------------

variable "ingress_nginx_chart_version" {
  description = "Version of the ingress-nginx Helm chart."
  type        = string
  default     = "4.15.1"
}

variable "ingress_service_annotations" {
  description = "Annotations on the ingress controller's LoadBalancer Service (the cloud's load balancer settings)."
  type        = map(string)
  default     = {}
}

variable "cert_manager_chart_version" {
  description = "Version of the cert-manager Helm chart."
  type        = string
  default     = "v1.21.3"
}

variable "letsencrypt_email" {
  description = "Email Let's Encrypt sends certificate expiry notices to."
  type        = string
}

variable "letsencrypt_staging" {
  description = "Use the Let's Encrypt staging server (untrusted certificates, no rate limits). For trial runs."
  type        = bool
  default     = false
}

variable "dns01" {
  description = <<-EOT
    How cert-manager proves the domain for the wildcard certificate (DNS-01).
    provider "digitalocean": the token comes from dns01_token.
    provider "route53": route53_zone_id and route53_region; credentials come from
    cert-manager's pod identity (dns/aws makes it).
  EOT
  type = object({
    provider        = string
    route53_zone_id = optional(string, "")
    route53_region  = optional(string, "")
  })

  validation {
    condition     = contains(["digitalocean", "route53"], var.dns01.provider)
    error_message = "dns01.provider is digitalocean or route53."
  }
}

variable "dns01_token" {
  description = "DigitalOcean API token cert-manager uses for DNS-01 (dns01.provider digitalocean). Ephemeral: never in state or plan."
  type        = string
  default     = null
  sensitive   = true
  ephemeral   = true
}

variable "dns01_token_revision" {
  description = "Raise by one to write a new dns01_token into the cluster."
  type        = number
  default     = 1
}

variable "cluster_ready" {
  description = "Any value known only once the cluster's nodes (and, on AWS, its storage add-on) are up; nothing installs before it."
  type        = string
  default     = ""
}

variable "cert_manager_ready" {
  description = "Any value known only once cert-manager's cloud identity exists (route53); cert-manager installs after it."
  type        = string
  default     = ""
}

variable "statefs_ready" {
  description = "Any value known only once the database admits the cluster; the statefs chart installs after it."
  type        = string
  default     = ""
}

# ---- statefs -------------------------------------------------------------------

variable "statefs_chart" {
  description = "The statefs umbrella chart: a local path (default: this repository's deploy/charts/statefs) or a chart reference."
  type        = string
  default     = null
}

variable "statefs_chart_version" {
  description = "Chart version, when statefs_chart is a repository or OCI reference. null for a local path."
  type        = string
  default     = null
}

variable "image_registry" {
  description = "Registry and path the statefs images are pulled from, for example ghcr.io/acme. Images: <registry>/statefs-directory, statefs-member, statefs-query, statefs-console, statefs-user-console."
  type        = string
}

variable "image_tag" {
  description = "Tag of every statefs image."
  type        = string
}

variable "image_pull_server" {
  description = "Registry host for a pull secret (empty = the images are public, or the nodes may already pull them)."
  type        = string
  default     = ""
}

variable "image_pull_username" {
  description = "User name for the pull secret."
  type        = string
  default     = ""
}

variable "image_pull_password" {
  description = "Password or token for the pull secret. Ephemeral: never in state or plan."
  type        = string
  default     = null
  sensitive   = true
  ephemeral   = true
}

variable "image_pull_revision" {
  description = "Raise by one to write a new image_pull_password into the cluster."
  type        = number
  default     = 1
}

variable "database_source" {
  description = <<-EOT
    How the directory's connection string reaches the Secret the chart reads.
    "terraform": database_dsn, a value Terraform knows (a database it made). It is in state.
    "write_only": database_dsn_wo, sent to the cluster as a write-only value. Never in state.
    "secret": a Secret that exists already, database_dsn_secret. Terraform never sees the value.
  EOT
  type        = string
  default     = "terraform"

  validation {
    condition     = contains(["terraform", "write_only", "secret"], var.database_source)
    error_message = "database_source is terraform, write_only or secret."
  }
}

variable "database_dsn" {
  description = "PostgreSQL connection string for the directory (database_source terraform)."
  type        = string
  default     = null
  sensitive   = true
}

variable "database_dsn_wo" {
  description = "PostgreSQL connection string for the directory (database_source write_only). Ephemeral: never in state or plan."
  type        = string
  default     = null
  sensitive   = true
  ephemeral   = true
}

variable "database_dsn_revision" {
  description = "Raise by one to write a new database_dsn_wo into the cluster."
  type        = number
  default     = 1
}

variable "database_dsn_secret" {
  description = "The Secret in the statefs namespace that holds the whole connection string (database_source secret). It must exist before the chart installs."
  type = object({
    name = string
    key  = optional(string, "externalDSN")
  })
  default = null
}

variable "db_max_open_conns" {
  description = "Directory connection pool per pod. Pods x this, during a rolling update (3 pods), must fit the database's connection limit."
  type        = number
  default     = 10
}

variable "s3" {
  description = "The members' S3 tier: bucket, endpoint (\"\" = AWS S3), region, path_style and access_key_id."
  type = object({
    bucket        = string
    endpoint      = string
    region        = string
    path_style    = bool
    access_key_id = string
  })
}

variable "s3_secret_access_key" {
  description = "Secret key for s3.access_key_id."
  type        = string
  sensitive   = true
}

variable "members" {
  description = "Members in the replication group (one leader, the rest replicas)."
  type        = number
  default     = 3
}

variable "member_storage" {
  description = "Volume size per member, for example 20Gi."
  type        = string
  default     = "20Gi"
}

variable "live_tail_streams" {
  description = "Live tails (GET /api/v1/state/{ns}/events) that one member serves at once. 0 leaves the route off, and clients poll."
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

variable "member_resources" {
  description = "Kubernetes resources of each member container."
  type        = any
  default = {
    requests = { cpu = "100m", memory = "512Mi" }
    limits   = { memory = "2Gi" }
  }
}

variable "network_policy" {
  description = "Render the charts' NetworkPolicies (console, query). Turn on where the cluster enforces them."
  type        = bool
  default     = false
}

variable "oidc" {
  description = <<-EOT
    Sign-in with your identity provider (OpenID Connect). null = no SSO: people
    sign in with a password or a key pair only.
      issuer     exact issuer URL (the iss of its tokens)
      client_id  public client id of the tenant console (PKCE, no client secret)
      audiences  more client ids whose tokens the directory accepts (a CLI's, say)
      signup     who gets a new account: open, invite or closed
  EOT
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

variable "product_name" {
  description = "What the tenant console calls itself (\"\" = statefs)."
  type        = string
  default     = ""
}

variable "extra_values" {
  description = "More values files (YAML strings) for the statefs chart, applied last."
  type        = list(string)
  default     = []
}
