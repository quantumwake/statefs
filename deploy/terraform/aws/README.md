# statefs on AWS

The steps are in [docs/guides/self-host.md](../../../docs/guides/self-host.md). In short:

```bash
export AWS_PROFILE=your-profile               # or set aws_profile in terraform.tfvars
cp terraform.tfvars.example terraform.tfvars  # then set your values
terraform init
terraform plan
terraform apply
terraform output
```

It makes: a VPC with 2 public and 2 private subnets and one NAT gateway, an EKS cluster (nodes in the private subnets, EBS CSI driver, pod identity agent), an RDS PostgreSQL whose security group admits only the cluster, an S3 bucket with an IAM user whose key reaches that bucket only, two CNAME records in your Route 53 zone, cert-manager's Route 53 pod identity, and in the cluster ingress-nginx (behind a Network Load Balancer), cert-manager and statefs.

Terraform reaches the new cluster with `aws eks get-token` on each run, so the AWS CLI must be installed. No cluster token lands in state.

## Remote state

State holds the database password and the bucket key. Keep it in an encrypted S3 bucket of its own (made by hand, not by this configuration). Add to `versions.tf`:

```hcl
terraform {
  backend "s3" {
    bucket       = "your-state-bucket"
    key          = "statefs/<instance>.tfstate"
    region       = "us-east-1"
    encrypt      = true
    use_lockfile = true
  }
}
```

## Notes

- The members use an IAM user's access key, not a pod identity: the member builds its S3 client from static keys only (`pkg/tier/s3env.go`). When it reads the SDK's default credential chain, the key can give way to an EKS pod identity.
- The database has `deletion_protection` and `prevent_destroy`, and keeps a final snapshot on delete. The guide's removal section lists the steps.
- The ingress is a Network Load Balancer made by the cluster, not by Terraform. `terraform destroy` removes it when it uninstalls ingress-nginx.
- The VPC CNI does not enforce NetworkPolicy unless you turn that on, so the charts' policies are off here.
