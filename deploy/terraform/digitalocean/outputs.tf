output "instance" {
  description = "The instance label."
  value       = local.instance
}

output "domain" {
  description = "The instance's domain. Every host is under it."
  value       = local.domain
}

output "urls" {
  description = "directory: API and CLI logins. console: the operator console (user ops). home: the tenant console. query: the SQL service. first_member: one member's data-plane host."
  value       = module.install.urls
}

output "sso_redirect_uri" {
  description = "Register this redirect URI at your identity provider (public client, PKCE)."
  value       = module.install.sso_redirect_uri
}

output "kubeconfig_command" {
  description = "Writes a kubeconfig for the new cluster to ./kubeconfig (needs doctl). Use it with --kubeconfig kubeconfig; it does not change your default context."
  value       = module.kubernetes.kubeconfig_command
}

output "console_password_command" {
  description = "Prints the operator console's generated password (user ops). Run it after kubeconfig_command."
  value       = module.install.console_password_command
}

output "ingress_ip" {
  description = "Public IP address of the ingress load balancer. Both DNS records point here."
  value       = module.install.ingress_ip
}

output "cluster_name" {
  description = "Name of the DOKS cluster."
  value       = module.kubernetes.name
}

output "database_host" {
  description = "Host of the directory's PostgreSQL: the managed one's private host (reachable from the cluster only), or existing_database.host. Empty with existing_database.dsn_secret."
  value       = local.managed_database ? one(module.database[*].private_host) : try(var.existing_database.host, "")
}

output "database_dsn_redacted" {
  description = "The connection string Terraform writes for an existing database, with the password replaced by ****. Empty for a managed database or dsn_secret."
  value       = local.install_database_source == "write_only" ? "${local.existing_dsn_head}****${local.existing_dsn_tail}" : ""
}

output "database_secret" {
  description = "The Secret in the statefs namespace that holds the directory's connection string, and what wrote it: terraform, write_only (never in state) or none (it existed already)."
  value       = module.install.database_secret
}

output "bucket" {
  description = "Spaces bucket of the members' S3 tier."
  value       = module.storage.bucket
}
