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
  description = "Writes a kubeconfig for the new cluster to ./kubeconfig (needs the AWS CLI). Use it with --kubeconfig kubeconfig; it does not change your default kubeconfig."
  value = join(" ", compact([
    "aws eks update-kubeconfig --name ${module.kubernetes.name} --region ${var.region} --kubeconfig kubeconfig",
    var.aws_profile == null ? "" : "--profile ${var.aws_profile}",
  ]))
}

output "console_password_command" {
  description = "Prints the operator console's generated password (user ops). Run it after kubeconfig_command."
  value       = module.install.console_password_command
}

output "ingress_hostname" {
  description = "Host name of the ingress load balancer. Both DNS records point here."
  value       = module.install.ingress_hostname
}

output "cluster_name" {
  description = "Name of the EKS cluster."
  value       = module.kubernetes.name
}

output "database_host" {
  description = "Private host name of the RDS instance (reachable from the cluster only)."
  value       = module.database.host
}

output "bucket" {
  description = "S3 bucket of the members' S3 tier."
  value       = module.storage.bucket
}
