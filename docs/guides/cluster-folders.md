# Set up statefs cloud clusters, keep each one in a folder, and see them on a local page

This guide shows how to make a statefs instance in your cloud account from the command line. The tool asks for the values, writes them into a folder for the instance, and runs Terraform ([`deploy/terraform`](../../deploy/terraform)). Each instance has its own folder. A later upgrade or teardown uses only that folder. A local page lists the instances and your local kind clusters.

The tool is `statefs-clusters` ([`cmd/statefs-clusters`](../../cmd/statefs-clusters)). It does not replace the preparation steps in the guide for your cloud: the tokens, the domain and the images. Do those steps first: [deploy-digitalocean.md](deploy-digitalocean.md) for DigitalOcean, [self-host.md](self-host.md) for AWS.

## 1. An example

You want an instance called `demo` on DigitalOcean. You use an OpenID Connect provider for sign-in.

1. Build the tool:

   ```bash
   go build -o bin/statefs-clusters ./cmd/statefs-clusters
   ```

2. Start the guided setup. Answer the questions. Press Enter to take the value in brackets.

   ```text
   $ bin/statefs-clusters setup demo

   == Cloud and region
   Cloud (digitalocean, aws): digitalocean
   Region [nyc3]:

   == Domain and instance label
   Parent domain: inst.example.com
   Instance label [demo]:

   == Images
   Image registry: registry.digitalocean.com/acme
   Image tag: v0.7.1
   Pull from this account's DigitalOcean Container Registry with no pull secret? [Y/n]:
   Does the registry need a user name and a password (a pull secret)? [y/N]:

   == Database
   Database (managed, existing) [managed]:

   == Sign-in
   Sign-in (none, oidc) [none]: oidc
   Issuer URL: https://login.example.com
   Client id: client_01JD8X
   Sign-up (open, invite, closed) [invite]:
   Scope of the CLIs [openid profile email offline_access]:
   Scope of the home portal [openid profile email]:

   == Certificates
   Email for Let's Encrypt notices: ops@example.com
   Use the Let's Encrypt staging server? [y/N]: y

   == Sizes
   Members in the replication group [3]:
   Droplet size of each node [s-2vcpu-4gb]:
   Number of nodes [3]:
   Managed PostgreSQL size [db-s-1vcpu-1gb]:

   made statefs-clusters/demo
   ...
   ```

3. Set the secrets in your shell. The setup shows their names.

   ```bash
   export DIGITALOCEAN_ACCESS_TOKEN=...
   export SPACES_ACCESS_KEY_ID=...
   export SPACES_SECRET_ACCESS_KEY=...
   export TF_VAR_dns01_token=...
   ```

4. Look at what Terraform will get:

   ```bash
   bin/statefs-clusters render demo
   ```

5. Make the instance:

   ```bash
   bin/statefs-clusters plan demo
   bin/statefs-clusters apply demo
   ```

6. Open the local page:

   ```bash
   bin/statefs-clusters portal
   ```

   Then open http://127.0.0.1:8471. The page shows `demo`, its links, and a live check of each link.

```mermaid
flowchart LR
  flags["--set key=value"] --> setup
  file["--values file.yaml"] --> setup
  prompts["prompts"] --> setup
  defaults["defaults of variables.tf"] --> setup
  setup["statefs-clusters setup"] -->|"templates of deploy/terraform/&lt;cloud&gt;/templates"| folder["statefs-clusters/&lt;name&gt;/<br/>inputs/cluster-values.yaml<br/>rendered/terraform.tfvars"]
  env["your shell, or secrets.env"] -->|"secrets, by name only"| tf
  folder -->|"render, plan, apply, destroy"| tf["Terraform<br/>-chdir=deploy/terraform/&lt;cloud&gt;"]
  tf --> cloud["Your cloud account"]
  tf -->|"each successful apply"| hist["history/&lt;time&gt;/"]
  folder -->|"portal: reads the state files"| page["Local page<br/>127.0.0.1:8471"]
```

## 2. Three ways to give the values

You can use the prompts, flags, a values file, or a mix of them. For each value, the tool uses the first source that has it:

| Order | Source | Example |
|---|---|---|
| 1 | A flag | `--set image_tag=v0.7.1`, `--cloud aws` |
| 2 | A values file | `--values demo.yaml` |
| 3 | The stored answers of the folder (`upgrade` only) | `inputs/cluster-values.yaml` |
| 4 | A prompt | `Image tag:` |
| 5 | The default in `variables.tf` | `region = "nyc3"` |

- The tool asks only the questions that apply. For example, it asks for the database host only when you choose `existing`.
- The tool checks each answer as `variables.tf` checks it. A prompt asks again when an answer is not valid. A flag or a file with a value that is not valid stops the setup. The error names each bad value.
- `--non-interactive` never prompts. It stops when a required value is missing, and it names every missing value.
- `--advanced` also asks the questions that have good defaults: the VPC range, the Kubernetes version, the API CIDRs, the database standbys, more chart values, and others. Without it, these take the default or the value from a flag or a file.
- `--dry-run` shows the files that the setup would write. It writes nothing.

A setup with no prompts:

```bash
bin/statefs-clusters setup demo --non-interactive \
  --cloud digitalocean \
  --set parent_domain=inst.example.com \
  --set image_registry=registry.digitalocean.com/acme \
  --set image_tag=v0.7.1 \
  --set letsencrypt_email=ops@example.com
```

### The values file

The values file is YAML. JSON is also YAML, so a JSON file works too.

- The keys are the names of the variables in `variables.tf`. The attributes of `oidc` and `existing_database` are nested.
- Three keys are decisions of the setup. They are not variables:
  - `sign_in`: `none` or `oidc`.
  - `image_pull_secret`: `true` when the registry needs a user name and a password.
  - `existing_database_login` (DigitalOcean): `password` or `secret`.
- When you do not give a decision, the keys that you give choose it. For example, `oidc.issuer` without `sign_in` gives `sign_in: oidc`.
- Put quotes around a version or a tag that looks like a number, for example `image_tag: "1.10"`. YAML reads `1.10` as the number 1.1. The tool refuses a number for a text value.
- A key that the tool does not know stops the setup. This catches a typing error.
- A key for a secret stops the setup. Secrets never go in the file.
- `null` means "unset": Terraform uses its default. For example, `instance: null` gives three random words.

Example:

```yaml
cloud: digitalocean
region: fra1
parent_domain: inst.example.com
image_registry: registry.digitalocean.com/acme
image_tag: v0.7.1
letsencrypt_email: ops@example.com
database_source: existing
existing_database_login: password
existing_database:
  host: db.example.net
  user: statefs
sign_in: oidc
oidc:
  issuer: https://login.example.com
  client_id: client_01JD8X
```

The setup writes every answer to `inputs/cluster-values.yaml` in this format. To make the same instance again in a new folder, give that file. Set a new instance label:

```bash
bin/statefs-clusters setup demo2 --values statefs-clusters/demo/inputs/cluster-values.yaml --set instance=demo2
```

### The questions, in order

| Section | Questions | Asked when |
|---|---|---|
| Cloud and region | `cloud`, `region`, `aws_profile` (AWS) | always |
| Domain and instance label | `parent_domain`, `instance` (default: the folder name; `-` for three random words) | always |
| Images | `image_registry`, `image_tag`, `registry_integration` (DigitalOcean), `image_pull_secret` | always |
| | `image_pull_server`, `image_pull_username` | `image_pull_secret` is yes |
| Database | `database_source` (DigitalOcean) | DigitalOcean |
| | `existing_database_login` | `database_source` is `existing` |
| | `existing_database.host`, `.port`, `.name`, `.user`, `.sslmode` | `existing_database_login` is `password` |
| | `existing_database.dsn_secret.name`, `.key` | `existing_database_login` is `secret` |
| Sign-in | `sign_in` | always |
| | `oidc.issuer`, `oidc.client_id`, `oidc.signup`, `oidc.cli_scope`, `oidc.console_scope` | `sign_in` is `oidc` |
| Certificates | `letsencrypt_email`, `letsencrypt_staging` | always |
| Sizes | `members`, `node_size` or `node_instance_type`, `node_count`, `db_size` (managed) or `db_instance_class` | always |
| Advanced | every other variable of `variables.tf` | with `--advanced` |

The client id is not a secret. The clients are public clients with PKCE.

A test reads both `variables.tf` files. It fails when a variable has no question, when a question names a variable that does not exist, or when a default is different. When you add a variable, add its question in [`questions.go`](../../cmd/statefs-clusters/questions.go) and its line in the templates.

## 3. Secrets

These values are secrets. They never go in a values file, in `terraform.tfvars`, or in the output of the tool.

| Name | Cloud | When |
|---|---|---|
| `DIGITALOCEAN_ACCESS_TOKEN` | DigitalOcean | always |
| `SPACES_ACCESS_KEY_ID`, `SPACES_SECRET_ACCESS_KEY` | DigitalOcean | always |
| `TF_VAR_dns01_token` | DigitalOcean | always |
| `TF_VAR_database_password` | DigitalOcean | an existing database with a password |
| `TF_VAR_image_pull_password` | both | a registry with a pull secret |
| `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_SESSION_TOKEN` | AWS | optional: `aws_profile`, `AWS_PROFILE` or SSO also work |

**The default: your shell.** Export the secrets in your shell. The tool checks only that they are there. `setup`, `render` and `upgrade` show each name and where it is. `plan`, `apply` and `destroy` stop when a required secret is missing. They name it.

**The option: `secrets.env`.** Give `--save-secrets` to the setup. The setup takes each secret from your shell. When a secret is not in your shell, the setup asks for it. The terminal does not show what you type. The setup writes the secrets to `statefs-clusters/<name>/secrets.env` (mode 0600). `plan`, `apply` and `destroy` give these values to the Terraform action only: not to `terraform init`, and not to any other command. A value in the file wins over the same name in your shell.

> **Warning:** `secrets.env` holds your tokens in plain text. Anyone who can read the file, a backup of your disk, or a copy of the folder can use your cloud account. Git ignores the folder, but other tools (backup, sync, a copy to another computer) do not. Use the file only on a computer that only you use. Delete it when you remove the instance. The tool refuses a `secrets.env` that other users can read.

More protections:

- The setup refuses an answer that holds the value of a secret, for example a token typed as the client id. The error names the file, not the value.
- `render` runs `terraform console` with no secret. Every secret name is removed from its environment. Each write-only variable gets a placeholder.

## 4. Look at the values before apply

```bash
bin/statefs-clusters render demo
```

`render` shows:

1. The final `rendered/terraform.tfvars`.
2. Each secret by name, and where it is: `set (environment)`, `set (secrets.env)` or `MISSING`.
3. The values that Terraform gives to the statefs chart. The tool runs `terraform init` and then `terraform console` on `module.install.statefs_values`. This needs the provider registry (network). It does not need cloud credentials. `(known after apply)` marks a value that the cloud gives during apply, for example the bucket name.

If `terraform init` or `terraform console` fails, `render` tells you why. The tfvars above are then the full view. To skip Terraform, give `--no-terraform`.

## 5. The folders

The tool keeps one folder for each instance, in `statefs-clusters/` at the repository root. Git ignores this folder.

```text
statefs-clusters/
  .gitignore                    ignores everything in the folder
  demo/
    cluster.json                name, cloud, created time, last apply, commits
    inputs/
      cluster-values.yaml       every answer (no secret)
      record.json               what made the answers: tool version, commit,
                                Terraform root, image tag, chart version
    rendered/
      terraform.tfvars          rendered from the answers (no secret)
      render.json               the template and its digest for each file
    terraform.tfstate           the state of this instance
    .terraform/                 the Terraform data dir of this instance
    history/
      20261206T153000Z/         inputs/ and rendered/ of each successful apply
    secrets.env                 only with --save-secrets (mode 0600)
    kubeconfig                  written by "statefs-clusters kubeconfig demo"
```

- The folder holds everything that an upgrade or a teardown needs. The Terraform code comes from your checkout. `record.json` and `cluster.json` name the commit.
- Each instance has its own state and its own data dir. Two instances never share them.
- The state holds secrets: the database password and the bucket key. The tool makes the folders with mode 0700 and the files with mode 0600.
- `inputs/`, `rendered/`, `history/` and `cluster.json` hold no secret.
- The paths in the folder are relative. Local folders are the default. A remote store (one bucket key for each instance, with the same paths) is planned. It is not built.

To use another folder, give `--dir <path>` or set `STATEFS_CLUSTERS_DIR`.

### The templates

The templates are in `deploy/terraform/<cloud>/templates/`. They are Go `text/template` files. The tool has them built in.

| Template | Output |
|---|---|
| `terraform.tfvars.tmpl` | `rendered/terraform.tfvars` |
| `cluster-values.yaml.tmpl` | `inputs/cluster-values.yaml` |

Each rendered file names its template and the digest of the template. When a template changes, the next `upgrade` shows the change in its diff.

### See a state that you did not make here

The tool reads any statefs state file. Make a folder and copy the state into it:

```bash
mkdir -p -m 700 statefs-clusters/team-test
cp /path/to/terraform.tfstate statefs-clusters/team-test/
```

The file can have another name, for example `tf.tfstate`. The folder must hold only one `*.tfstate` file. The tool finds the cloud and the region in the state.

A remote state (for example an S3 backend) is not in a file. Pull a copy:

```bash
terraform -chdir=deploy/terraform/digitalocean state pull > statefs-clusters/team-test/terraform.tfstate
```

A folder with only a state file is for viewing. `plan`, `apply` and `destroy` need a tfvars file in the folder.

## 6. The commands

Run the commands from the repository root.

| Command | What it does |
|---|---|
| `setup <name>` | The guided setup. Makes the folder and renders its files. |
| `render <name>` | Shows the tfvars, the secrets by name, and the chart values. |
| `upgrade <name>` | Renders again with your changes, shows the diff, then runs `plan` (`--apply`: `apply`). |
| `rollback <name>` | Puts back the inputs and rendered files of the last apply (`--to <entry>`: an older one). Runs nothing. |
| `plan <name>` | Runs `terraform init` and `terraform plan` for the folder. |
| `apply <name>` | Runs `terraform init` and `terraform apply`. Copies the inputs to `history/`. Records the time and the commit in `cluster.json`. |
| `destroy <name>` | Runs `terraform init` and `terraform destroy` for the folder. |
| `new <name> --cloud digitalocean\|aws` | The manual path: makes the folder with the example tfvars file of the cloud. Section 9. |
| `list` | Shows every folder: cloud, region, status, resource count, last change, domain. |
| `show <name>` | Shows one folder: its links, its outputs and the commands to copy. |
| `kubeconfig <name>` | Writes the kubeconfig of the instance into its folder (mode 0600). |
| `portal` | Starts the local page. |

More arguments for Terraform go after `--`:

```bash
bin/statefs-clusters plan demo -- -target=module.dns
```

`--dry-run` prints the commands. It runs none:

```bash
bin/statefs-clusters plan demo --dry-run
```

The tool runs Terraform with:

- `-chdir=deploy/terraform/<cloud>`
- `-var-file=statefs-clusters/<name>/rendered/terraform.tfvars` (a folder made by `new`: `statefs-clusters/<name>/terraform.tfvars`)
- `-state=statefs-clusters/<name>/terraform.tfstate`
- `TF_DATA_DIR=statefs-clusters/<name>/.terraform`

Set `TERRAFORM` to use another Terraform binary. Terraform 1.11.4 or later is necessary.

Each folder downloads its own providers. To share the downloads, set `TF_PLUGIN_CACHE_DIR`.

### The make targets

The make targets are in [`deploy/clusters.mk`](../../deploy/clusters.mk). This file is separate from the root `Makefile`. Each target builds the tool first.

```bash
make -f deploy/clusters.mk cluster-setup NAME=demo
make -f deploy/clusters.mk cluster-setup NAME=demo VALUES=demo.yaml ARGS=--non-interactive
make -f deploy/clusters.mk cluster-render NAME=demo
make -f deploy/clusters.mk cluster-plan NAME=demo
make -f deploy/clusters.mk cluster-apply NAME=demo
make -f deploy/clusters.mk cluster-upgrade NAME=demo ARGS="--set image_tag=v0.7.1"
make -f deploy/clusters.mk cluster-destroy NAME=demo
make -f deploy/clusters.mk cluster-portal
```

- `NAME` is the folder name.
- `VALUES` is a values file for `cluster-setup` and `cluster-upgrade`.
- `ARGS` goes to the tool. Put Terraform arguments after `--`, for example `ARGS="-- -target=module.dns"`.

`make -f deploy/clusters.mk cluster-help` lists the targets.

### Build and push the images

`images` builds the five statefs images for `linux/amd64` and pushes them. Sign in to the registry first (`docker login`).

```bash
make -f deploy/clusters.mk images REGISTRY=docker.io/acme
```

- The tag is the checkout's release tag (`v*`) when HEAD is on one. Otherwise it is the 7-character commit.
- The setup's default `image_tag` is the same value. The images you push from a checkout are the images the setup names.
- To use another tag, set `TAG=` here and `--set image_tag=` in the setup.

CI builds the same images ([`.github/workflows/images.yml`](../../.github/workflows/images.yml)) and pushes them to `ghcr.io/quantumwake`, the setup's default `image_registry`. A private package needs a pull secret. A public package does not. CI uses these tags:

| Build | Tags |
|---|---|
| Every build | the 7-character commit |
| `main` | `main` |
| A `v*` tag | the tag |
| A pull request | `pr-<number>-<run>`, for example `pr-27-4` |

A pull request builds the head of its branch. Check out `main` or the pull request's branch, and the setup's defaults name the images CI built from it. You change nothing by hand.

## 7. Upgrade an instance

Use `upgrade` to change a value, for example the image tag.

1. Show the change. Write nothing:

   ```bash
   bin/statefs-clusters upgrade demo --set image_tag=v0.7.1 --dry-run
   ```

2. Make the change:

   ```bash
   bin/statefs-clusters upgrade demo --set image_tag=v0.7.1
   ```

   The tool reads `inputs/cluster-values.yaml`, adds your changes, and renders the files again. It shows the diff of the rendered files. The diff has no secret. Then it writes the new files and runs `plan`.

3. Read the plan. Then apply it:

   ```bash
   bin/statefs-clusters apply demo
   ```

The order of precedence is the same as in setup. A value that you do not give comes from the stored answers. An upgrade cannot change the cloud. When a change needs a new answer (for example `database_source=existing`), the tool asks for it, or `--non-interactive` names it.

To use your checkout's newer chart or Terraform code with the same values, run `upgrade demo` with no change. It plans with the current checkout.

### Roll back before or after apply

Each successful `apply` copies `inputs/` and `rendered/` to `history/<UTC time>/`. To go back to the last applied values:

```bash
bin/statefs-clusters rollback demo
bin/statefs-clusters plan demo
bin/statefs-clusters apply demo
```

`rollback --to <entry>` puts back an older entry. `ls statefs-clusters/demo/history` lists the entries.

## 8. Remove an instance

`destroy` uses only the folder: the rendered tfvars, the state, the data dir, and `secrets.env` when it exists. The secrets must be in your shell or in `secrets.env`.

The database and the bucket have `prevent_destroy`. A plain `destroy` stops with an error and removes nothing. This is on purpose. To remove an instance, do the steps in "Remove the instance" of the guide for your cloud ([deploy-digitalocean.md](deploy-digitalocean.md#10-remove-the-instance), [self-host.md](self-host.md)). Use `bin/statefs-clusters destroy <name>` for the step that runs `terraform destroy`.

After the instance is gone, delete its folder. The folder holds `secrets.env` and the state.

## 9. The manual path: write the tfvars file yourself

You can skip the guided setup:

```bash
bin/statefs-clusters new demo --cloud digitalocean
$EDITOR statefs-clusters/demo/terraform.tfvars
bin/statefs-clusters plan demo
```

`new` copies the example tfvars file of the cloud into the folder. It sets `instance` to the folder name. Export the secrets in your shell. A folder made by `new` has no `inputs/`, so `upgrade` and `render`'s secret check do not apply to it. `apply` still keeps a copy of its `terraform.tfvars` in `history/`.

## 10. Kubernetes access

The tool never uses your default kubeconfig or your current context. Your default context can be a production cluster.

- The tool removes `KUBECONFIG` and every `KUBE_*` variable from every command that it runs.
- `kubeconfig <name>` writes the file into the folder of the instance. It does not change `~/.kube/config`.
- Every `kubectl` command that the tool prints names the kubeconfig of the folder and the context.

Example:

```bash
bin/statefs-clusters kubeconfig demo
kubectl --kubeconfig statefs-clusters/demo/kubeconfig --context do-nyc3-statefs-demo -n statefs get pods
```

DigitalOcean needs `doctl`. AWS needs the `aws` CLI. For AWS, the tool uses `aws_profile` from the tfvars file when it is set.

## 11. The local page

```bash
bin/statefs-clusters portal
```

Open http://127.0.0.1:8471. To use another port, give `--addr 127.0.0.1:<port>`.

For each instance, the page shows:

- the name, the cloud, the region and the status;
- the created time and the time of the last state change;
- the number of resources in the state;
- the links: operator console, home portal, directory API, query service, first member, key sign-in;
- a live health check of each link;
- the commands for the kubeconfig and the operator console password.

The page also shows your local kind clusters when `kind` is installed. For each kind cluster, it links to the start page (`http://start.statefs.localhost`), the consoles and the directory, and checks each link. A demo without a start page shows amber (404) for that link.

Health check results:

| Result | Meaning |
|---|---|
| green, with a status code | The endpoint answers. 401 from the operator console is correct: it needs its password. |
| amber | The endpoint answers, but there is a problem: no route for the path (404), or a certificate that a browser does not trust. |
| red | No answer: no DNS record, connection refused, a time-out, or a status of 500 or more. |
| grey | Not checked. |

The page is safe to leave open:

- It listens on a loopback address only. It refuses other addresses.
- It answers only requests for `127.0.0.1`, `localhost` or `::1`.
- It only reads. It runs no command. Copy a command to run it.
- It checks only the URLs in the state files. A request cannot name a URL to check.
- It checks only hosts under the `domain` output of the state. A state that points at another host, for example `127.0.0.1`, shows "not checked".

## 12. Later work

A button on the page that launches an instance is not built. The design is in [ONE-CLICK-LAUNCH.md](../cluster/ONE-CLICK-LAUNCH.md).

The cluster folders are local. A remote store for them is not built. The folder layout is ready for it: each folder would be one key prefix in a bucket, with the same relative paths.
