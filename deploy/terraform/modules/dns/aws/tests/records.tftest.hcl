# Offline: the AWS provider is mocked; every run is a plan.

mock_provider "aws" {
  override_during = plan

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
}

variables {
  parent_domain    = "inst.example.com"
  instance         = "demo1"
  ingress_hostname = "abc-123.elb.us-east-1.amazonaws.com"
  cluster_name     = "statefs-demo1"
}

run "wildcard_and_apex_at_the_load_balancer" {
  command = plan

  assert {
    condition = toset([for r in output.records : "${r.type} ${r.name} ${r.value}"]) == toset([
      "CNAME demo1.inst.example.com abc-123.elb.us-east-1.amazonaws.com",
      "CNAME *.demo1.inst.example.com abc-123.elb.us-east-1.amazonaws.com",
    ])
    error_message = "two CNAMEs, <instance>.<parent> and *.<instance>.<parent>, at the load balancer"
  }

  assert {
    condition     = aws_route53_record.apex.zone_id == "Z0000000000MOCK" && aws_route53_record.wildcard.zone_id == "Z0000000000MOCK"
    error_message = "the records go in the delegated zone"
  }
}

run "cert_manager_may_change_this_zone_only" {
  command = plan

  assert {
    condition = one([
      for s in data.aws_iam_policy_document.dns01.statement : s.resources if s.sid == "Records"
    ]) == toset(["arn:aws:route53:::hostedzone/Z0000000000MOCK"])
    error_message = "record changes are scoped to the delegated zone"
  }

  assert {
    condition     = aws_eks_pod_identity_association.cert_manager.namespace == "cert-manager" && aws_eks_pod_identity_association.cert_manager.service_account == "cert-manager"
    error_message = "the identity binds to cert-manager's service account"
  }
}

run "no_address_no_records" {
  command = plan

  variables {
    ingress_hostname = ""
  }

  expect_failures = [aws_route53_record.apex]
}
