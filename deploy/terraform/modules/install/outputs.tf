output "ingress_ip" {
  description = "Public IPv4 address of the ingress load balancer (DigitalOcean). Empty when the load balancer has a host name instead."
  value       = try(local.lb.ip, "")
}

output "ingress_hostname" {
  description = "Host name of the ingress load balancer (AWS). Empty when it has an IP address instead."
  value       = try(local.lb.hostname, "")
}

output "hosts" {
  description = "Host names of the statefs services."
  value       = local.hosts
}

output "urls" {
  description = "Every URL of the instance."
  value = {
    directory    = "https://${local.hosts.directory}"
    console      = "https://${local.hosts.console}"
    home         = "https://${local.hosts.home}"
    home_signin  = "https://${local.hosts.home}/signin/key"
    query        = "https://${local.hosts.query}"
    first_member = "https://${local.group_name}-0.${var.domain}"
  }
}

output "sso_redirect_uri" {
  description = "The redirect URI to register at the identity provider for the tenant console's public client."
  value       = local.sso_callback
}

output "namespace" {
  description = "Kubernetes namespace of statefs."
  value       = kubernetes_namespace_v1.statefs.metadata[0].name
}

output "console_password_command" {
  description = "Prints the operator console's password (user ops), which the chart generated."
  value       = "kubectl --kubeconfig kubeconfig -n ${var.namespace} get secret directory-console-basic-auth -o jsonpath='{.data.password}' | base64 --decode; echo"
}

output "statefs_values" {
  description = "The values Terraform passes to the statefs chart (no secrets), for review."
  value       = local.statefs_values
}

output "dns01_secret" {
  description = "namespace/name of the DigitalOcean DNS-01 token Secret ([] with route53). Its value is write-only: never in state."
  value       = [for x in kubernetes_secret_v1.dns01 : "${x.metadata[0].namespace}/${x.metadata[0].name}"]
}

output "database_secret" {
  description = "The Secret the directory reads its connection string from, and what wrote it: terraform (in state), write_only (never in state) or none (it existed already)."
  value = {
    name = local.database_secret.name
    key  = local.database_secret.key
    written_by = (
      length(kubernetes_secret_v1.database) > 0 ? "terraform" :
      length(kubernetes_secret_v1.database_wo) > 0 ? "write_only" : "none"
    )
  }
}
