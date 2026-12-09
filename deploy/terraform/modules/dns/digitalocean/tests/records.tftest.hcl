# Offline: the DigitalOcean provider is mocked; every run is a plan.

mock_provider "digitalocean" {
  override_during = plan
}

variables {
  parent_domain = "inst.example.com"
  instance      = "demo1"
  ingress_ip    = "203.0.113.10"
}

run "wildcard_and_apex_at_the_load_balancer" {
  command = plan

  assert {
    condition = toset([for r in output.records : "${r.zone} ${r.type} ${r.name} ${r.value}"]) == toset([
      "inst.example.com A demo1 203.0.113.10",
      "inst.example.com A *.demo1 203.0.113.10",
    ])
    error_message = "two A records in the parent domain: <instance> and *.<instance>"
  }

  assert {
    condition     = output.domain == "demo1.inst.example.com"
    error_message = "the instance's domain is <instance>.<parent_domain>"
  }
}

run "no_address_no_records" {
  command = plan

  variables {
    ingress_ip = ""
  }

  expect_failures = [digitalocean_record.apex]
}
