# Offline checks of the AWS configuration: every provider is mocked, and
# every run is a plan. No AWS account, no cluster. The DNS records wait
# for the load balancer's host name, which no plan knows:
# modules/dns/aws/tests checks them with a host name given.
#
#   cd deploy/terraform/aws && terraform init -backend=false && terraform test

mock_provider "aws" {
  override_during = plan

  mock_data "aws_availability_zones" {
    defaults = {
      names = ["us-east-1a", "us-east-1b", "us-east-1c"]
    }
  }

  mock_data "aws_partition" {
    defaults = {
      partition = "aws"
    }
  }

  mock_data "aws_route53_zone" {
    defaults = {
      zone_id = "Z0000000000MOCK"
    }
  }

  mock_data "aws_iam_policy_document" {
    defaults = {
      json = "{}"
    }
  }

  mock_resource "aws_eks_cluster" {
    defaults = {
      name     = "statefs-demo1"
      endpoint = "https://ABC.gr7.us-east-1.eks.amazonaws.com"
      certificate_authority = [{
        data = "Y2EtcGVt" # base64("ca-pem")
      }]
    }
  }

  mock_resource "aws_s3_bucket" {
    defaults = {
      arn = "arn:aws:s3:::statefs-demo1"
    }
  }

  mock_resource "aws_db_instance" {
    defaults = {
      address = "statefs-demo1.abcdefgh.us-east-1.rds.amazonaws.com"
      port    = 5432
    }
  }
}

mock_provider "kubernetes" {
  override_during = plan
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

  mock_resource "random_password" {
    defaults = {
      result = "mockpassword"
    }
  }
}

variables {
  parent_domain     = "inst.example.com"
  instance          = "demo1"
  image_registry    = "123456789012.dkr.ecr.us-east-1.amazonaws.com/statefs"
  image_tag         = "v0.0.0-test"
  letsencrypt_email = "ops@example.com"
}

run "random_instance_names_everything" {
  command = plan

  variables {
    instance = null
  }

  assert {
    condition     = output.domain == "red-beard-pelican.inst.example.com"
    error_message = "the domain is <random id>.<parent_domain>"
  }

  assert {
    condition     = module.storage.bucket == "statefs-red-beard-pelican" && module.database.id == "statefs-red-beard-pelican"
    error_message = "the bucket and the database are named statefs-<instance>"
  }
}

run "network_two_zones_public_and_private" {
  command = plan

  assert {
    condition     = length(module.network.public_subnet_ids) == 2 && length(module.network.private_subnet_ids) == 2
    error_message = "one public and one private subnet per zone"
  }

  assert {
    condition = module.network.subnet_cidrs == {
      public  = ["10.40.0.0/20", "10.40.16.0/20"]
      private = ["10.40.128.0/20", "10.40.144.0/20"]
    }
    error_message = "subnets are /20s of the VPC, public low, private high"
  }
}

run "database_admits_only_the_cluster" {
  command = plan

  assert {
    condition     = module.database.admitted_security_group_id == module.kubernetes.cluster_security_group_id
    error_message = "the database security group admits the EKS cluster security group"
  }

  assert {
    condition     = nonsensitive(module.database.dsn) == "postgres://statefs:mockpassword@statefs-demo1.abcdefgh.us-east-1.rds.amazonaws.com:5432/statefs?sslmode=require"
    error_message = "the DSN uses the private address and requires TLS"
  }
}

run "bucket_key_scoped_to_the_bucket" {
  command = plan

  assert {
    condition     = toset(module.storage.policy_resources) == toset(["arn:aws:s3:::statefs-demo1", "arn:aws:s3:::statefs-demo1/*"])
    error_message = "the members' key reaches this bucket only"
  }
}

run "urls_sso_and_kubeconfig" {
  command = plan

  variables {
    aws_profile = "statefs-admin"
  }

  assert {
    condition     = output.urls.directory == "https://directory.demo1.inst.example.com" && output.urls.home == "https://home.demo1.inst.example.com"
    error_message = "every URL is a host under the instance's domain"
  }

  assert {
    condition     = output.sso_redirect_uri == "https://home.demo1.inst.example.com/sso/callback"
    error_message = "the SSO redirect is the tenant console's /sso/callback"
  }

  assert {
    condition     = output.kubeconfig_command == "aws eks update-kubeconfig --name statefs-demo1 --region us-east-1 --kubeconfig kubeconfig --profile statefs-admin"
    error_message = "the kubeconfig goes to its own file, with the profile"
  }
}

run "chart_values_point_at_the_new_resources" {
  command = plan

  assert {
    condition = module.install.statefs_values.group.s3 == {
      enabled    = true
      bucket     = "statefs-demo1"
      endpoint   = ""
      region     = "us-east-1"
      pathStyle  = false
      secretName = "statefs-s3"
    }
    error_message = "the members' S3 tier is the new bucket on AWS S3, keys from the statefs-s3 Secret"
  }

  assert {
    condition     = length(module.install.dns01_secret) == 0
    error_message = "Route 53 uses cert-manager's pod identity: no token Secret"
  }
}

run "members_need_enough_nodes" {
  command = plan

  variables {
    node_count = 2
  }

  expect_failures = [var.node_count]
}

run "live_tail_and_query_cache_are_on" {
  command = plan

  variables {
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
    query_cache_size = "8G"
  }

  expect_failures = [var.query_cache_size]
}
