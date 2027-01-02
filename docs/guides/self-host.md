# Run statefs in your own cloud

This guide is the overview for DigitalOcean and AWS, and the steps for AWS. One `terraform apply` makes a new statefs instance in your account. You get your own web addresses, for example `https://home.red-beard-pelican.inst.example.com`.

> **Status:** neither configuration has run end to end on a real account yet. Both pass `deploy/terraform/check.sh`, which mocks every provider and only makes plans.

The Terraform code is in [`deploy/terraform`](../../deploy/terraform). It makes only new resources. It does not read or change a cluster, database or bucket that you have now.

## 1. What you get

```mermaid
flowchart TB
  you["You: browser, statefs CLIs, Python client"] -->|"https://*.&lt;instance&gt;.&lt;parent domain&gt;"| dns
  dns["DNS records in your domain<br/>&lt;instance&gt; and *.&lt;instance&gt;"] --> lb["Cloud load balancer"]
  subgraph vpc["New private network (VPC)"]
    subgraph k8s["New Kubernetes cluster (DOKS or EKS)"]
      lb --> ing["ingress-nginx"]
      ing --> dir["directory"]
      ing --> con["operator console<br/>console."]
      ing --> home["tenant console<br/>home."]
      ing --> q["query service<br/>query."]
      ing --> mem["3 members<br/>group-a-0. group-a-1. group-a-2."]
      cm["cert-manager"] -.->|"Let's Encrypt certificate<br/>for *.&lt;instance&gt;.&lt;parent domain&gt;"| ing
    end
    db[("New managed PostgreSQL<br/>firewall: this cluster only")]
  end
  bucket[("New bucket<br/>with its own access key")]
  dir --> db
  mem --> bucket
```

Terraform makes these resources:

| Part | DigitalOcean | AWS |
|---|---|---|
| Private network | a VPC | a VPC, 2 public and 2 private subnets, 1 NAT gateway |
| Kubernetes | a DOKS cluster, 3 nodes | an EKS cluster, 3 nodes in the private subnets |
| Database | a Managed PostgreSQL cluster in the VPC | an RDS PostgreSQL instance in the private subnets |
| Database firewall | admits the cluster only | a security group that admits the cluster only |
| Bucket | a Spaces bucket, and a Spaces key for that bucket only | an S3 bucket, and an IAM user with a key for that bucket only |
| DNS | 2 A records in your domain | 2 CNAME records in your hosted zone |
| Certificates | cert-manager, DNS-01 with a DigitalOcean token | cert-manager, DNS-01 with a pod identity for Route 53 |
| In the cluster | ingress-nginx, cert-manager, the statefs chart | the same |

On DigitalOcean, the directory can use a PostgreSQL that you have in place of a new one. Read [Choose your database](deploy-digitalocean.md#3-choose-your-database).

The web addresses are under `<instance>.<parent domain>`:

| Address | What it is |
|---|---|
| `https://directory.<instance>.<parent domain>` | The directory. The CLIs and the clients connect here. |
| `https://console.<instance>.<parent domain>` | The operator console. User `ops`, with a generated password. |
| `https://home.<instance>.<parent domain>` | The tenant console. People sign in here. |
| `https://query.<instance>.<parent domain>` | The SQL query service. |
| `https://group-a-0.<instance>.<parent domain>` | One member. Each member has an address. |


## 2. Choose your cloud

| Cloud | Guide |
|---|---|
| DigitalOcean | [Run statefs on DigitalOcean](deploy-digitalocean.md). It has every step, from the tokens to the first sign-in. |
| AWS | Sections 3 to 9 below. The sign-in, the steps after apply and the checks are the same as on DigitalOcean, so this guide links to them. |

## 3. AWS: what you need first

### 3.1 An AWS profile

1. Use an AWS profile that can make IAM roles and users, EKS, EC2, VPC, RDS, S3 and Route 53 records.
2. Set the profile in your shell, or set `aws_profile` in `terraform.tfvars`:

   ```bash
   export AWS_PROFILE=your-profile
   aws sts get-caller-identity
   ```

This identity becomes an administrator of the new cluster.

### 3.2 The tools

| Tool | Version | Why |
|---|---|---|
| `terraform` | 1.11.4 or newer | It makes everything. |
| `aws` CLI v2 | current | Terraform gets a cluster token with it. You get the kubeconfig. |
| `kubectl` | within one minor version of the cluster | You read the console password and check the pods. |
| `docker` with `buildx` | current, optional | Only to build your own images (section 3.4). |
| `dig` | any | You check the DNS. |
| `helm` | 3.x, optional | You can look at the releases. Terraform does not need it. |

### 3.3 A domain with delegated DNS

The instance gets two DNS records in a domain that you have now. That domain is the **parent domain**, for example `inst.example.com`.

1. Make a public hosted zone for the parent domain in Route 53.
2. Find where the NS records of the parent domain are: at your registrar, or in the DNS of the domain above it.
3. Set those NS records to the four name servers of your hosted zone.
4. Check the delegation:

   ```bash
   dig +short NS inst.example.com
   ```

   The result is the four `awsdns` servers of your hosted zone.

### 3.4 The images

CI publishes the five images, public, at `ghcr.io/quantumwake`: `statefs-directory`, `statefs-member`, `statefs-query`, `statefs-console` and `statefs-user-console`. Their tags are each `v*` release, `main` and each 7-character commit. To use them, set `image_registry = "ghcr.io/quantumwake"` and `image_tag` to a release, for example `v0.7.1`. They need no pull secret.

To use your own images instead, build them and push them to ECR:

1. Choose a registry path, for example `123456789012.dkr.ecr.us-east-1.amazonaws.com/statefs`.
2. Make the five ECR repositories under that path: `statefs-directory`, `statefs-member`, `statefs-query`, `statefs-console` and `statefs-user-console`.
3. Sign in to the registry with `docker login`. Use `aws ecr get-login-password`.
4. Build and push the images. The nodes are `linux/amd64`. From the root of this repository:

   ```bash
   REG=123456789012.dkr.ecr.us-east-1.amazonaws.com/statefs   # your registry path
   TAG=v0.0.0                                                 # your tag
   B="docker buildx build --platform linux/amd64 --push"
   $B -f deploy/docker/Dockerfile.directory -t $REG/statefs-directory:$TAG .
   $B -f deploy/docker/Dockerfile.member    -t $REG/statefs-member:$TAG .
   $B -f deploy/docker/Dockerfile.query     -t $REG/statefs-query:$TAG .
   $B -t $REG/statefs-console:$TAG      ui
   $B -t $REG/statefs-user-console:$TAG user-ui
   ```

The nodes read ECR in the same account with no pull secret. For another private registry, set `image_pull_server` and `image_pull_username`, and export the password as `TF_VAR_image_pull_password`.

### 3.5 Sign-in

Choose your sign-in as in [Choose your sign-in](deploy-digitalocean.md#2-choose-your-sign-in). The `oidc` variable is the same on AWS.

### 3.6 The database

On AWS, Terraform makes a new RDS PostgreSQL in the private subnets. A database that you have is not supported on AWS yet. Sign-in to RDS with an IAM role is planned. It is not built.

## 4. AWS: make the instance

> **Warning:** The ambient kube context on your computer can point at another cluster. This configuration does not use it. Do not add a kubeconfig path to the providers.

1. Go to the folder:

   ```bash
   cd deploy/terraform/aws
   ```

2. Copy the example values:

   ```bash
   cp terraform.tfvars.example terraform.tfvars
   ```

3. Open `terraform.tfvars`. Set `parent_domain`, `image_registry`, `image_tag` and `letsencrypt_email`. The other variables are in [`variables.tf`](../../deploy/terraform/aws/variables.tf).
4. To use SSO, set `oidc`. Read section 3.5.
5. Read section 8 about Terraform state. Configure a remote state backend if you share this instance with other people.
6. Prepare Terraform:

   ```bash
   terraform init
   ```

7. Look at the plan. Make sure that it only creates resources:

   ```bash
   terraform plan
   ```

8. Make the instance. This takes 15 to 30 minutes:

   ```bash
   terraform apply
   ```

9. If `apply` stops with an error, read it. For a load balancer address, a Helm timeout or a provider timing error, run `terraform apply` again. It continues from where it stopped.
10. Show the results:

    ```bash
    terraform output
    ```

## 5. AWS: after apply and checks

The steps are the same as on DigitalOcean. Run each `terraform output` command in `deploy/terraform/aws`.

1. Do [After apply](deploy-digitalocean.md#7-after-apply): the kubeconfig, the operator password, the redirect URI, the first organization and its admin, the first person and their key.
2. Do [Check that it works](deploy-digitalocean.md#8-check-that-it-works).

## 6. AWS: remove the instance

> **Warning:** These steps delete the database and the bucket. All tenants, identities, keys and data go away. You cannot undo this. The database and the bucket have `prevent_destroy`, so a plain `terraform destroy` stops with an error.

1. Make a copy of the data that you want to keep.
2. Empty the bucket: `aws s3 rm s3://<bucket> --recursive`. A bucket with objects does not delete.
3. Open `deploy/terraform/modules/database/aws/main.tf`. Change `prevent_destroy = true` to `prevent_destroy = false`.
4. Open `deploy/terraform/modules/storage/aws/main.tf`. Make the same change.
5. Open `deploy/terraform/modules/database/aws/main.tf`. Change `deletion_protection = true` to `false`. Run `terraform apply`.
6. Delete the instance:

   ```bash
   terraform destroy
   ```

7. Undo the changes of steps 3 to 5 in your checkout.
8. Look for resources that remain:
   - RDS keeps a final snapshot, `statefs-<instance>-final`. Delete it when you do not need it.
   - Volumes of the members, in EBS Volumes.
   - Load balancers, in EC2, Load Balancers.

## 7. AWS: cost

Each resource below costs money while it exists. Prices change, so this guide does not show them. Read the pricing page of each one. The DigitalOcean list is in [Cost](deploy-digitalocean.md#11-cost).

- EKS control plane: <https://aws.amazon.com/eks/pricing/>
- The nodes (EC2): <https://aws.amazon.com/ec2/pricing/on-demand/>
- The member volumes and node disks (EBS): <https://aws.amazon.com/ebs/pricing/>
- RDS for PostgreSQL, its storage and backups: <https://aws.amazon.com/rds/postgresql/pricing/>
- S3: <https://aws.amazon.com/s3/pricing/>
- The NAT gateway and its public IP address: <https://aws.amazon.com/vpc/pricing/>
- The Network Load Balancer: <https://aws.amazon.com/elasticloadbalancing/pricing/>
- Route 53 queries: <https://aws.amazon.com/route53/pricing/>

## 8. Terraform state and secrets

Terraform state is a file that records what Terraform made. Some secrets are in it:

| In state | Why |
|---|---|
| The password of a database that Terraform made | The provider returns it (DigitalOcean) or Terraform generates it (AWS). The directory needs it. |
| The bucket access key and secret | The provider returns them. The members need them. |
| A short-lived cluster token (DigitalOcean only) | The DigitalOcean provider returns it with the cluster. |

These secrets are **not** in state:

- The DNS-01 token for cert-manager and the registry password. Terraform sends them to the cluster as write-only values.
- On DigitalOcean, the password of a database that you have (`TF_VAR_database_password`). Terraform sends the connection string to the cluster as a write-only value. With `existing_database.dsn_secret`, Terraform never sees it.
- The cluster's own secrets: the signing key, the vault key, the operator tokens and the operator console password. The statefs chart generates them in the cluster at first install.
- The EKS cluster token. Terraform gets a new one from `aws eks get-token` at each run.

> **Warning:** Anyone who can read the state can read the database and the bucket. Keep the state in an encrypted remote backend with access control.

Use one of these backends:

- **AWS:** an S3 bucket with encryption, versioning and `use_lockfile = true`.
- **DigitalOcean:** a private Spaces bucket, with the S3 backend.

Read the README in each root folder for an example.

## 9. AWS: troubleshooting

Start with [Troubleshooting](deploy-digitalocean.md#9-troubleshooting). Its `kubectl` commands and its sign-in table are the same on AWS. These items differ on AWS:

- **The certificate stays pending:** check that the hosted zone is the parent domain, and that it is public.
- **The DNS name does not resolve:** compare the result of `dig` with `terraform output ingress_hostname`.
- **The directory cannot reach the database:** open the security group `statefs-<instance>-db`. It must admit TCP 5432 from the EKS cluster security group. Run `terraform apply` again. It puts back a rule that someone removed.
- **`ImagePullBackOff`:** check `image_registry` and `image_tag` (section 3.4). With your own registry, check the five repositories too.
