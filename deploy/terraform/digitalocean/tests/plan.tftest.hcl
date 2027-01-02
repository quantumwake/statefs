# Offline checks of the DigitalOcean configuration: every provider is
# mocked, and every run is a plan. No cloud account, no cluster. The DNS
# records wait for the load balancer's address, which no plan knows:
# modules/dns/digitalocean/tests checks them with an address given.
#
#   cd deploy/terraform/digitalocean && terraform init -backend=false && terraform test

mock_provider "digitalocean" {
  override_during = plan

  mock_data "digitalocean_kubernetes_versions" {
    defaults = {
      latest_version = "1.34.1-do.0"
    }
  }

  mock_resource "digitalocean_kubernetes_cluster" {
    defaults = {
      id       = "k8s-0001"
      endpoint = "https://k8s-0001.k8s.ondigitalocean.com"
      kube_config = [{
        cluster_ca_certificate = "Y2EtcGVt" # base64("ca-pem")
        token                  = "mock-token"
        host                   = "https://k8s-0001.k8s.ondigitalocean.com"
        client_certificate     = ""
        client_key             = ""
        expires_at             = ""
        raw_config             = ""
      }]
    }
  }

  mock_resource "digitalocean_database_cluster" {
    defaults = {
      id           = "db-0001"
      private_host = "private-db-0001.db.ondigitalocean.com"
      port         = 25060
      user         = "doadmin"
      password     = "p@ss/word"
    }
  }

  mock_resource "digitalocean_spaces_key" {
    defaults = {
      access_key = "DO00MOCKACCESS"
      secret_key = "mock-secret"
    }
  }
}

mock_provider "kubernetes" {
  override_during = plan

  mock_data "kubernetes_service_v1" {
    defaults = {
      status = [{ load_balancer = [{ ingress = [{ ip = "203.0.113.10", hostname = "", ip_mode = "" }] }] }]
    }
  }
}

mock_provider "helm" {
  override_during = plan
}

mock_provider "random" {
  override_during = plan

  mock_resource "random_pet" {
    defaults = {
      id = "red-beard-pelican"
    }
  }

  mock_resource "random_string" {
    defaults = {
      result = "k3x9qa7m"
    }
  }
}

variables {
  parent_domain     = "inst.example.com"
  image_registry    = "registry.example.com/statefs"
  image_tag         = "v0.0.0-test"
  letsencrypt_email = "ops@example.com"
  dns01_token       = "mock-dns-token"
}

run "random_instance_names_everything" {
  command = plan

  assert {
    condition     = output.instance == "red-beard-pelican"
    error_message = "the instance label defaults to the random id"
  }

  assert {
    condition     = output.domain == "red-beard-pelican.inst.example.com"
    error_message = "the domain is <instance>.<parent_domain>"
  }

  assert {
    condition     = module.kubernetes.name == "statefs-red-beard-pelican" && module.storage.bucket == "statefs-red-beard-pelican"
    error_message = "the cluster and the bucket are named statefs-<instance>"
  }
}

run "database_firewall_admits_only_the_cluster" {
  command = plan

  variables {
    instance = "demo1"
  }

  assert {
    condition     = module.database[0].firewall_rules == [{ type = "k8s", value = "k8s-0001" }]
    error_message = "the database firewall has exactly one rule: the new cluster"
  }

  assert {
    condition     = startswith(nonsensitive(module.database[0].dsn), "postgres://doadmin:p%40ss%2Fword@private-db-0001.db.ondigitalocean.com:25060/statefs?")
    error_message = "the DSN uses the private host and an escaped password"
  }

  assert {
    condition     = endswith(nonsensitive(module.database[0].dsn), "sslmode=require")
    error_message = "the DSN requires TLS"
  }
}

run "managed_database_is_the_default" {
  command = plan

  variables {
    instance = "demo1"
  }

  assert {
    condition     = length(module.database) == 1
    error_message = "without database_source, Terraform makes the managed PostgreSQL"
  }

  assert {
    condition     = output.database_secret == { name = "statefs-database", key = "externalDSN", written_by = "terraform" }
    error_message = "the managed database's connection string goes to statefs-database, written by Terraform"
  }

  assert {
    condition     = output.database_host == "private-db-0001.db.ondigitalocean.com" && output.database_dsn_redacted == ""
    error_message = "the managed database is reached at its private host"
  }
}

run "existing_database_password_stays_out_of_state" {
  command = plan

  variables {
    instance        = "demo1"
    database_source = "existing"
    existing_database = {
      host = "pg.example.net"
      port = 25060
      user = "statefs dir"
    }
    database_password = "mock pass+/word"
  }

  assert {
    condition     = length(module.database) == 0
    error_message = "an existing database means no managed PostgreSQL"
  }

  assert {
    condition     = output.database_secret == { name = "statefs-database", key = "externalDSN", written_by = "write_only" }
    error_message = "the connection string goes to statefs-database as a write-only value"
  }

  assert {
    condition     = output.database_dsn_redacted == "postgres://statefs%20dir:****@pg.example.net:25060/statefs?sslmode=require"
    error_message = "the DSN escapes the user, uses the given host, port and the default database name, and requires TLS"
  }

  assert {
    condition     = module.install.statefs_values.directory.externalDSNSecret == { name = "statefs-database", key = "externalDSN" }
    error_message = "the directory reads the Secret Terraform wrote"
  }
}

run "existing_database_from_a_secret" {
  command = plan

  variables {
    instance        = "demo1"
    database_source = "existing"
    existing_database = {
      dsn_secret = { name = "my-postgres", key = "dsn" }
    }
  }

  assert {
    condition     = length(module.database) == 0
    error_message = "an existing database means no managed PostgreSQL"
  }

  assert {
    condition     = output.database_secret == { name = "my-postgres", key = "dsn", written_by = "none" }
    error_message = "Terraform writes no Secret when one exists already"
  }

  assert {
    condition     = module.install.statefs_values.directory.externalDSNSecret == { name = "my-postgres", key = "dsn" }
    error_message = "the directory reads the named Secret and key"
  }
}

run "existing_database_needs_host_and_user" {
  command = plan

  variables {
    instance          = "demo1"
    database_source   = "existing"
    existing_database = { host = "pg.example.net" }
    database_password = "mock"
  }

  expect_failures = [var.existing_database]
}

run "existing_database_needs_a_password" {
  command = plan

  variables {
    instance          = "demo1"
    database_source   = "existing"
    existing_database = { host = "pg.example.net", user = "statefs" }
  }

  expect_failures = [var.database_password]
}

run "bucket_key_scoped_to_the_bucket" {
  command = plan

  variables {
    instance = "demo1"
  }

  assert {
    condition     = module.storage.grants == [{ bucket = "statefs-demo1", permission = "readwrite" }]
    error_message = "the members' key reaches this bucket only"
  }

  assert {
    condition     = module.storage.endpoint == "https://nyc3.digitaloceanspaces.com"
    error_message = "the S3 endpoint is the region's Spaces endpoint"
  }
}

run "urls_and_sso_redirect" {
  command = plan

  variables {
    instance = "demo1"
  }

  assert {
    condition = output.urls == {
      directory    = "https://directory.demo1.inst.example.com"
      console      = "https://console.demo1.inst.example.com"
      home         = "https://home.demo1.inst.example.com"
      home_signin  = "https://home.demo1.inst.example.com/signin/key"
      query        = "https://query.demo1.inst.example.com"
      first_member = "https://group-a-0.demo1.inst.example.com"
    }
    error_message = "every URL is a host under the instance's domain"
  }

  assert {
    condition     = output.sso_redirect_uri == "https://home.demo1.inst.example.com/sso/callback"
    error_message = "the SSO redirect is the tenant console's /sso/callback"
  }

  assert {
    condition     = output.kubeconfig_command == "doctl kubernetes cluster kubeconfig show statefs-demo1 > kubeconfig && chmod 600 kubeconfig"
    error_message = "the kubeconfig goes to its own file"
  }
}

run "no_oidc_means_no_sso" {
  command = plan

  variables {
    instance = "demo1"
  }

  assert {
    condition     = jsonencode(module.install.statefs_values.directory.auth.oidc) == "{}"
    error_message = "without oidc the directory trusts no issuer"
  }

  assert {
    condition     = module.install.statefs_values.directory.userConsole.oidc.issuer == ""
    error_message = "without oidc the console shows no SSO button"
  }
}

run "oidc_wires_issuer_audiences_and_redirect" {
  command = plan

  variables {
    instance = "demo1"
    oidc = {
      issuer    = "https://login.example.com"
      client_id = "statefs"
      audiences = ["statefs-cli"]
    }
  }

  assert {
    condition = jsonencode(module.install.statefs_values.directory.auth.oidc.issuers) == jsonencode([{
      issuer        = "https://login.example.com"
      audiences     = ["statefs", "statefs-cli"]
      seat          = { claim = "sub" }
      signup        = "invite"
      redirect_uris = ["https://home.demo1.inst.example.com/sso/callback"]
      public        = { client_id = "statefs", scope = "openid profile email offline_access" }
    }])
    error_message = "the directory trusts the issuer, keys accounts by sub, and pins the console's redirect"
  }

  assert {
    condition     = module.install.statefs_values.directory.userConsole.oidc.clientId == "statefs"
    error_message = "the console's SSO button uses the public client"
  }

  assert {
    condition     = module.install.statefs_values.directory.userConsole.oidc.scope == "openid profile email"
    error_message = "the console asks for email, so an invitation for one address can match"
  }
}

run "oidc_scopes_must_include_openid" {
  command = plan

  variables {
    instance = "demo1"
    oidc = {
      issuer    = "https://login.example.com"
      client_id = "statefs"
      cli_scope = "profile email offline_access"
    }
  }

  expect_failures = [var.oidc]
}

run "chart_values_point_at_the_new_resources" {
  command = plan

  variables {
    instance = "demo1"
  }

  assert {
    condition     = module.install.statefs_values.directory.postgres.enabled == false && module.install.statefs_values.directory.externalDSNSecret.name == "statefs-database"
    error_message = "the directory uses the managed database through a Secret, not the bundled Postgres"
  }

  assert {
    condition = module.install.statefs_values.group.s3 == {
      enabled    = true
      bucket     = "statefs-demo1"
      endpoint   = "https://nyc3.digitaloceanspaces.com"
      region     = "nyc3"
      pathStyle  = true
      secretName = "statefs-s3"
    }
    error_message = "the members' S3 tier is the new bucket, keys from the statefs-s3 Secret"
  }

  assert {
    condition     = module.install.statefs_values.group.ingress.domain == "demo1.inst.example.com" && module.install.statefs_values.directory.ingress.domain == "demo1.inst.example.com"
    error_message = "both charts serve the instance's domain"
  }

  assert {
    condition     = module.install.statefs_values.directory.ingress.tls.enabled && module.install.statefs_values.group.ingress.scheme == "https"
    error_message = "TLS on every host"
  }
}

run "members_need_enough_nodes" {
  command = plan

  variables {
    instance   = "demo1"
    members    = 3
    node_count = 2
  }

  expect_failures = [var.node_count]
}

run "oidc_issuer_must_be_https" {
  command = plan

  variables {
    instance = "demo1"
    oidc = {
      issuer    = "http://login.example.com"
      client_id = "statefs"
    }
  }

  expect_failures = [var.oidc]
}

run "dns01_token_goes_to_cert_manager_write_only" {
  command = plan

  variables {
    instance = "demo1"
  }

  assert {
    condition     = length(module.install.dns01_secret) == 1 && module.install.dns01_secret[0] == "cert-manager/digitalocean-dns01"
    error_message = "the DigitalOcean DNS-01 token lands in one Secret in cert-manager's namespace"
  }
}

run "a_long_generated_label_is_cut_to_24_characters" {
  command = plan

  override_resource {
    target          = random_pet.instance
    override_during = plan
    values = {
      id = "extraordinarily-magnificent-hippopotamus"
    }
  }

  assert {
    condition     = output.instance == "magnificent-hippopo-k3x9"
    error_message = "a long three-word label becomes the last two words, cut, and four random characters"
  }

  assert {
    condition     = length(output.instance) <= 24
    error_message = "the generated label fits the 24-character limit"
  }
}

run "live_tail_and_query_cache_are_on" {
  command = plan

  variables {
    instance = "demo1"
  }

  assert {
    condition     = module.install.statefs_values.group.limits.eventsMaxStreams == 256
    error_message = "the members serve the live tail: 256 streams each"
  }

  assert {
    condition     = module.install.statefs_values.directory.query.cacheDir == "/cache" && module.install.statefs_values.directory.query.cacheSize == "8Gi"
    error_message = "the query service has its block cache at /cache, 8Gi"
  }
}

run "live_tail_and_query_cache_can_be_off" {
  command = plan

  variables {
    instance          = "demo1"
    live_tail_streams = 0
    query_cache_size  = ""
  }

  assert {
    condition     = module.install.statefs_values.group.limits.eventsMaxStreams == 0
    error_message = "live_tail_streams = 0 leaves the live tail off"
  }

  assert {
    condition     = module.install.statefs_values.directory.query.cacheDir == ""
    error_message = "query_cache_size = \"\" leaves the block cache off"
  }
}

run "the_cache_size_reaches_the_chart" {
  command = plan

  variables {
    instance         = "demo1"
    query_cache_size = "512Mi"
  }

  assert {
    condition     = module.install.statefs_values.directory.query.cacheSize == "512Mi"
    error_message = "query_cache_size sets the size limit of the cache volume"
  }
}

run "a_bad_cache_size_is_refused" {
  command = plan

  variables {
    instance         = "demo1"
    query_cache_size = "8G"
  }

  expect_failures = [var.query_cache_size]
}
