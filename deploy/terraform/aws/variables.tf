# ---- where ------------------------------------------------------------------

variable "parent_domain" {
  description = "A Route 53 public hosted zone you ALREADY delegated, for example inst.example.com. The instance gets <instance>.<parent_domain> and *.<instance>.<parent_domain>."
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
  description = "AWS region for everything."
  type        = string
  default     = "us-east-1"
}

variable "aws_profile" {
  description = "AWS profile name. null = the environment's credentials (AWS_PROFILE, keys, SSO)."
  type        = string
  default     = null
}

variable "availability_zones" {
  description = "How many availability zones to spread subnets over (2 or 3)."
  type        = number
  default     = 2

  validation {
    condition     = var.availability_zones >= 2 && var.availability_zones <= 3
    error_message = "availability_zones is 2 or 3."
  }
}

variable "vpc_cidr" {
  description = "CIDR of the new VPC."
  type        = string
  default     = "10.40.0.0/16"
}

# ---- Kubernetes -------------------------------------------------------------

variable "kubernetes_version" {
  description = "EKS Kubernetes version, for example \"1.34\". null = the EKS default at creation."
  type        = string
  default     = null
}

variable "node_instance_type" {
  description = "EC2 instance type of each node."
  type        = string
  default     = "t3.large"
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

variable "api_allowed_cidrs" {
  description = "CIDRs that reach the Kubernetes API endpoint. Include the address you run terraform from."
  type        = list(string)
  default     = ["0.0.0.0/0"]
}

variable "admin_principal_arns" {
  description = "More IAM users or roles that get cluster-admin. The identity that runs terraform gets it already."
  type        = list(string)
  default     = []
}

# ---- database ---------------------------------------------------------------

variable "db_instance_class" {
  description = "RDS instance class."
  type        = string
  default     = "db.t4g.micro"
}

variable "db_allocated_storage_gib" {
  description = "Database storage in GiB (it grows on its own up to 5x)."
  type        = number
  default     = 20
}

variable "db_multi_az" {
  description = "Keep a database standby in a second zone."
  type        = bool
  default     = false
}

variable "db_max_open_conns" {
  description = "Directory connection pool per pod. During a rolling update 3 pods run: 3 x this must fit the database's limit."
  type        = number
  default     = 10
}

variable "postgres_version" {
  description = "PostgreSQL major version."
  type        = string
  default     = "16"
}

# ---- statefs ----------------------------------------------------------------

variable "image_registry" {
  description = "Registry path of your statefs images, for example 123456789012.dkr.ecr.us-east-1.amazonaws.com/statefs. Nodes pull from ECR in this account without a pull secret. See docs/guides/self-host.md, \"Build and push the images\"."
  type        = string
}

variable "image_tag" {
  description = "Tag of the statefs images."
  type        = string
}

variable "image_pull_server" {
  description = "Registry host for a pull secret (a private registry outside ECR). Empty = no pull secret."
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

# ---- sign-in ----------------------------------------------------------------

variable "oidc" {
  description = "Your identity provider (OpenID Connect). null = no SSO yet: people sign in with a password or a key pair. See docs/guides/self-host.md."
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
