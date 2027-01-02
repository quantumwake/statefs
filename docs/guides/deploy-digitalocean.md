# Run statefs on DigitalOcean

> **Status: not yet run end to end on a real account.** The Terraform in [`deploy/terraform/digitalocean`](../../deploy/terraform/digitalocean) passes `deploy/terraform/check.sh`. That check mocks every provider and only makes plans. Nobody has run `terraform apply` from this configuration on a real DigitalOcean account yet. The sign-in steps follow the code. The only identity provider that a test signs in with is the local mock provider. The WorkOS notes come from a WorkOS setup of another statefs installation, not from this Terraform. If a step fails, open an issue with the error.

This guide makes a new statefs instance in your DigitalOcean account. One `terraform apply` makes it. The steps are in order. Do them one at a time.

For the shortest path (no identity provider, a new managed database), read [Quickstart: a statefs instance on DigitalOcean](quickstart-digitalocean.md).

```mermaid
flowchart TB
  prep["1. Prepare: tokens, tools, domain, registry"] --> signin["2. Choose your sign-in<br/>none, an OIDC provider, or WorkOS"]
  signin --> db["3. Choose your database<br/>new managed, or one you have"]
  db --> images["4. Build and push the images"]
  images --> tfvars["5. Give the values<br/>guided setup, or terraform.tfvars by hand"]
  tfvars --> apply["6. plan, apply"]
  apply --> after["7. After apply: kubeconfig, operator password,<br/>redirect URI, first organization and admin, first person"]
  after --> check["8. Check: curl, statefs CLI, browser, parley"]
```

[Run statefs in your own cloud](self-host.md) is the overview for DigitalOcean and AWS. It shows the parts that Terraform makes, the web addresses, and where the secrets are. Read [section 1](self-host.md#1-what-you-get) of it first.

## 1. What you need first

### 1.1 A DigitalOcean account and its tokens

You need three credentials. Make them in the DigitalOcean control panel.

1. Make an API token with full access (read and write). Terraform and `doctl` use it.
2. Make a Spaces access key with full access. Terraform uses it to make the bucket.
3. Make a second API token for cert-manager. Give it the custom scopes `domain:create`, `domain:read`, `domain:update` and `domain:delete` only. cert-manager uses it to write one TXT record for each certificate.

> **Warning:** Do not put tokens, keys or passwords in `terraform.tfvars`. Put them in your shell only.

4. Set the credentials in your shell:

   ```bash
   export DIGITALOCEAN_ACCESS_TOKEN=...   # step 1: Terraform and doctl both read it
   export SPACES_ACCESS_KEY_ID=...        # step 2
   export SPACES_SECRET_ACCESS_KEY=...
   export TF_VAR_dns01_token=...          # step 3
   ```

You set these variables again in each new shell. `TF_VAR_dns01_token` is a write-only value: Terraform needs it on every run, and it never goes into the Terraform state.

### 1.2 The tools

| Tool | Version | Why |
|---|---|---|
| `terraform` | 1.11.4 or newer | It makes everything. 1.11 adds the write-only values that keep the tokens out of the state. The plan tests fail before 1.11.4. |
| `doctl` | current | You log in to the registry and get the kubeconfig. |
| `kubectl` | within one minor version of the cluster | You read the operator password and look at the pods. |
| `docker` with `buildx` | current, optional | Only to build your own images (section 4). |
| `helm` | 3.x, optional | You can look at the releases. Terraform does not need it. |
| `dig` and `curl` | any | You check the DNS and the web addresses. |
| `statefs` and `statefs-admin` | this release | You make the first organization and check the instance. Read [Install the statefs CLIs](../../INSTALL.md#install-the-statefs-clis). |
| `parley` | current, optional | You check a parley sign-in. |

### 1.3 A domain in DigitalOcean DNS

The instance gets two DNS records in a domain that you have now. That domain is the **parent domain**, for example `inst.example.com`. Its DNS must be at DigitalOcean before you start.

1. Add the parent domain in the control panel (Networking, Domains).
2. Find where the NS records of the parent domain are: at your registrar, or in the DNS of the domain above it.
3. Set those NS records to `ns1.digitalocean.com`, `ns2.digitalocean.com` and `ns3.digitalocean.com`.
4. Check the delegation:

   ```bash
   dig +short NS inst.example.com
   ```

   The result is `ns1.digitalocean.com.`, `ns2.digitalocean.com.` and `ns3.digitalocean.com.`.

The instance gets the label `<instance>` under the parent domain. Every address is under `<instance>.<parent domain>`, for example `https://home.demo.inst.example.com`.

### 1.4 A container registry

CI pushes the images to `ghcr.io/quantumwake` ([quickstart](quickstart-digitalocean.md)). This guide builds your own images and pushes them to a registry that the cluster can read. It uses the DigitalOcean Container Registry.

1. Make a registry in the control panel (Container Registry), or with `doctl registry create <name>`.
2. Write down its path: `registry.digitalocean.com/<name>`.

Another private registry also works. Read `image_pull_server` in [section 5.2](#52-write-terraformtfvars-by-hand).

### 1.5 An instance label

Choose the instance label now, for example `demo`. You set it as `instance` in `terraform.tfvars`. If you do not set it, Terraform makes a label of three random words, for example `red-beard-pelican`.

Set it now if you use an identity provider. The redirect URI contains the label, and you register it at the provider.

## 2. Choose your sign-in

People sign in to the tenant console (`home.`) and to the CLIs. Choose one way:

| Choice | What people use | When |
|---|---|---|
| [2.1 No single sign-on](#21-no-single-sign-on) | A password once, then a key pair. Or an API key. | The fastest start. You can add an identity provider later. |
| [2.2 An OpenID Connect provider](#22-an-openid-connect-provider) | Their account at your provider. | People in a company or a team. [2.3](#23-workos-field-by-field) is WorkOS, [2.4](#24-other-providers-a-checklist) is other providers. |
| [2.5 The local mock provider](#25-the-local-mock-provider-not-for-this-cluster) | Not for this cluster. | Only kind and local tests. |

### 2.1 No single sign-on

Do not set `oidc` in `terraform.tfvars`. The operator makes each organization and its first admin with a password ([section 7.4](#74-make-the-first-organization-and-its-admin)). The CLI uses the password one time and registers a key pair in its place.

### 2.2 An OpenID Connect provider

#### How the sign-in works

```mermaid
sequenceDiagram
  participant B as Browser (home. console)
  participant P as Identity provider
  participant D as statefs directory
  B->>P: GET /.well-known/openid-configuration (the authorization endpoint)
  B->>P: authorize: client_id, redirect_uri, PKCE challenge (S256)
  P-->>B: redirect to https://home.<instance>.<parent domain>/sso/callback?code=...
  B->>D: POST /auth/oidc/code: code, PKCE verifier, redirect_uri (same origin)
  D->>P: token endpoint: code, verifier, client_id (server to server, no client secret)
  P-->>D: id_token
  D->>D: check signature (JWKS), iss, aud, exp, nonce
  D-->>B: a statefs token
```

These facts come from the code:

- The console is a **public client**. It uses the authorization code flow with PKCE (S256). It has no client secret. See `user-ui/src/sso.js`.
- The **directory** exchanges the code at the provider's token endpoint, server to server. The browser never calls the token endpoint. So the provider does not need CORS on its token endpoint, and the provider's access and refresh tokens never reach the browser. See `cluster/pkg/auth/oidccode.go`.
- The directory sends **no client secret** to the token endpoint. A provider that requires a secret at its token endpoint does not work.
- The browser reads the provider's discovery document (`/.well-known/openid-configuration`). That is the only call from the browser to the provider before the sign-in page.
- The redirect URI is `https://home.<instance>.<parent domain>/sso/callback`. Terraform also lists it as the only redirect URI that the directory accepts (`redirect_uris`).
- The issuer must match **exactly**, character by character. The directory compares the `iss` claim and the discovery document's `issuer` field with `oidc.issuer`. A trailing slash counts.
- The directory keys each account by **issuer and subject** (`sub`). If you change the issuer later, every person gets a new, empty account.
- The CLIs (`statefs login --directory`, `parley login`) find the issuer and the client id at `GET /auth/providers` on the directory. Terraform lists `oidc.client_id` there.
- A CLI signs in with the **device grant** by default, or with a browser on the same computer (`--flow pkce_loopback`). The loopback flow uses the redirect URI `http://127.0.0.1:<port>/callback`.

#### What Terraform sets

With `oidc` set, Terraform gives the directory this trust entry (`deploy/terraform/modules/install/main.tf`):

| Trust entry | Value |
|---|---|
| `issuer` | `oidc.issuer` |
| `audiences` | `oidc.client_id`, then `oidc.audiences` |
| `seat` | `{claim: sub}`: one account for each subject |
| `signup` | `oidc.signup`: `invite` by default |
| `redirect_uris` | `https://home.<instance>.<parent domain>/sso/callback` |
| `public` | `{client_id: oidc.client_id, scope: oidc.cli_scope}`, listed at `/auth/providers`. The CLIs ask for this scope. |

It also gives the console's "Sign in" button the issuer, the client id, the label and `oidc.console_scope` (`directory.userConsole.oidc`).

The `signup` value decides who gets a new account:

| `signup` | Who gets a new account |
|---|---|
| `invite` (default) | Only a person who redeems an invitation. Every other person gets 403 `signup_closed`. |
| `open` | Every person that your provider signs in. Each person can make up to 3 organizations. |
| `closed` | Nobody. Accounts that exist continue to work. |

> **Note:** With `invite`, the first account needs an invitation from an admin of an organization that the operator made. [Section 7.5](#75-the-first-person-who-signs-in-through-the-provider) shows how. Do not open sign-up only to make the first account.

### 2.3 WorkOS, field by field

WorkOS has two kinds of client that use similar words. The console and the CLIs use an **OAuth application under Connect**. They do not use the environment's own AuthKit client. Put every setting below on the OAuth application, unless the step says otherwise.

1. **Choose the environment.** WorkOS has a staging environment and a production environment. Each environment has its own AuthKit domain, so each one has its own issuer. Choose the environment before anyone signs in. If you change it later, every person gets a new, empty account.
2. **Find the issuer.** The issuer is the environment's AuthKit domain, for example `https://<your-subdomain>.authkit.app`. A custom AuthKit domain is a different issuer. Choose one and keep it.
3. **Check the issuer.** Read the discovery document:

   ```bash
   curl -s https://<your-subdomain>.authkit.app/.well-known/openid-configuration
   ```

   Check these fields:
   - `issuer` is exactly the URL that you put in `oidc.issuer`.
   - `token_endpoint_auth_methods_supported` contains `none`.
   - `code_challenge_methods_supported` contains `S256`.
   - `device_authorization_endpoint` is present, if people use the CLIs.
4. **Make the client.** Under Connect, make an OAuth application. Make it a public client with PKCE. It has no client secret.
5. **Copy the client id.** It starts with `client_`. It is `oidc.client_id`. It is a public value, not a secret.
6. **Register the redirect URI on the OAuth application.** Add `https://home.<instance>.<parent domain>/sso/callback` to the redirect URIs of the Connect OAuth application. Do not put it only in the environment's redirect settings. If the URI is on the wrong client, WorkOS answers `invalid_redirect_uri` for every redirect.
7. **Turn on the device code grant** for the OAuth application. `statefs login --directory` uses it by default. `parley login --flow device` uses it.
8. **Turn on refresh tokens** (the `offline_access` scope). parley asks for `offline_access` and uses the refresh token. Read [section 9.2](#92-sign-in-problems) about the `statefs` CLI.
9. **Allowed web origins** (under Applications, not Connect). This list is for AuthKit's browser SDK. It does not change the answers of the Connect token endpoint, and statefs does not need CORS there, because the directory exchanges the code. The console reads the discovery document from the browser. If the browser blocks that read with a CORS error, add `https://home.<instance>.<parent domain>` to this list.
10. **WorkOS sign-up.** With `signup = "invite"`, keep sign-up on in WorkOS. An invited person needs a WorkOS login to redeem the invitation. The directory, not WorkOS, decides who gets a statefs account.
11. **Email verification.** An invitation for one email address needs `email_verified` true in the id_token. Turn on email verification in WorkOS if you use such invitations.
12. **Set the values** in `terraform.tfvars`:

    ```hcl
    instance = "demo"
    oidc = {
      issuer    = "https://<your-subdomain>.authkit.app"
      client_id = "client_..."
      signup    = "invite"
      label     = "Sign in with WorkOS"
    }
    ```

> **Note:** Test the browser sign-in against the real provider before people depend on it ([section 8.3](#83-check-the-browser-sign-in)). A CORS preflight (`OPTIONS`) that answers `access-control-allow-origin: *` does not show that the browser can read the answer.

### 2.4 Other providers: a checklist

Use this list for Auth0, Okta, Keycloak or another OpenID Connect provider. None of these providers is tested with statefs.

- [ ] The provider has a discovery document at `<issuer>/.well-known/openid-configuration`.
- [ ] `oidc.issuer` is exactly the `issuer` field of that document. Some providers end the issuer with `/`. Then `oidc.issuer` also ends with `/`.
- [ ] The client is public: token endpoint authentication `none`, no client secret.
- [ ] The client allows the authorization code flow with PKCE `S256`.
- [ ] The client allows the redirect URI `https://home.<instance>.<parent domain>/sso/callback`.
- [ ] For the CLIs: the client allows the device grant, or the loopback redirect `http://127.0.0.1/callback` on any port.
- [ ] The id_token carries `sub`, `aud` with the client id, `exp`, and the `nonce` that the console sent.
- [ ] The id_token is signed with `RS256` or `ES256`. The directory accepts these two by default.
- [ ] For invitations to one email address: the id_token carries `email` and `email_verified`. Read the note about scopes below.

Some providers need two clients: one for the browser and one for the CLIs. Then do these steps:

1. Put the browser client id in `oidc.client_id`.
2. Put the CLI client id in `oidc.audiences`.
3. Give the CLI client id to the CLI: `statefs login --directory <url> --client-id <cli client id>`.

Notes for some providers:

- **Keycloak:** turn off client authentication for the client. Set PKCE to `S256`. Turn on the device grant if people use the CLIs.
- **Auth0 and Okta:** use an application type that has no client secret at the token endpoint. Check which type allows the device grant.
- **Google:** Google's OAuth clients send a client secret to the token endpoint. The directory sends none (`clientAuthentication` in `cluster/pkg/auth/oidccode.go`). Do not expect Google to work today.

**Scopes.** Two settings in `oidc` set the scopes. Each must include `openid`.

| Setting | Default | Why |
|---|---|---|
| `cli_scope` | `openid profile email offline_access` | `offline_access` gives the CLIs a refresh token. Without it, a CLI sign-in ends when the id_token expires. |
| `console_scope` | `openid profile email` | `email` puts the address in the id_token. An invitation for one email address needs it. |

Remove `offline_access` from `cli_scope` only if your provider refuses it.

### 2.5 The local mock provider: not for this cluster

The repository has a mock OpenID Connect provider, `statefs-localdev-idp` ([guide](local-dev-idp.md)). The kind demo uses it. Do not use it on a cloud cluster:

- Terraform refuses an `oidc.issuer` that does not start with `https://`. The mock provider in the chart uses `http://`.
- Every token from the mock provider has the claim `local_development_only`. The directory accepts that claim only from an issuer with `allow_insecure_http`. Do not set `allow_insecure_http` on a shared directory.
- Its admin page can give any user any claim. It has no rate limits that protect real accounts.
- It keeps codes and refresh tokens in the memory of one process. A restart signs everybody out.

Use it to try the sign-in flow on kind ([INSTALL.md](../../INSTALL.md)). On DigitalOcean, start with [no single sign-on](#21-no-single-sign-on), then add a real provider.

## 3. Choose your database

The directory keeps tenants, identities, keys and namespace placement in PostgreSQL. It keeps no rows of your data. Choose one:

| `database_source` | What Terraform does | The password |
|---|---|---|
| `"managed"` (default) | Makes a new DigitalOcean Managed PostgreSQL in the new VPC, with a firewall that admits only the new cluster. | DigitalOcean makes it. It is in the Terraform state. |
| `"existing"` | Makes no database. The directory uses a PostgreSQL that you have. | You give it in your shell (write-only, never in the state), or you put the whole connection string in a Kubernetes Secret. |

On AWS, sign-in to RDS with an IAM role is planned. It is not built.

### 3.1 A new managed database

Prepare nothing. These variables set its size: `db_size`, `db_node_count` and `postgres_version`.

`db-s-1vcpu-1gb` allows 22 connections. During a rolling update, 3 directory pods run. Keep `3 x db_max_open_conns` below the limit of the database. The default `db_max_open_conns` is 6.

The database and its firewall come from [`modules/database/digitalocean`](../../deploy/terraform/modules/database/digitalocean/main.tf). It has `prevent_destroy`.

### 3.2 A database that you have

Terraform does not read, change or delete this database. Prepare it:

1. Make a database for statefs, for example `statefs`.
2. Make a user for the directory.
3. Let the user make tables. On PostgreSQL 15 and later, make the user the owner of the database:

   ```sql
   CREATE DATABASE statefs OWNER statefs;
   ```

   Or give the user the right on the `public` schema:

   ```sql
   GRANT CREATE ON SCHEMA public TO statefs;
   ```

   The directory makes its tables when it starts.
4. Make sure that the cluster can connect to the database. The cluster is new, so its address is not known before `terraform apply`. For a DigitalOcean Managed PostgreSQL, do the two-step apply in [section 6.2](#62-two-step-apply-for-a-database-that-you-have).
5. Use TLS. The default `sslmode` is `require`.
6. Check the connection limit. Keep `3 x db_max_open_conns` below it.

Then choose how the password gets to the cluster.

**A. The password from your shell (write-only).** Set the host, the user and the other values in `terraform.tfvars`. Export the password:

```bash
export TF_VAR_database_password=...
```

```hcl
database_source = "existing"
existing_database = {
  host    = "db.example.net"
  port    = 5432
  name    = "statefs"
  user    = "statefs"
  sslmode = "require"
}
```

Terraform writes the connection string to the Secret `statefs-database` as a write-only value. It is not in the state or the plan. `terraform output database_dsn_redacted` shows it with `****` in place of the password. To give a new password, export it and raise `database_password_revision` by one. Then run `terraform apply`.

**B. A Kubernetes Secret.** Put the whole connection string in a Secret in the `statefs` namespace. Terraform never sees it.

```hcl
database_source = "existing"
existing_database = {
  dsn_secret = { name = "statefs-external-db", key = "externalDSN" }
}
```

The Secret must exist before the chart installs. Make it during the two-step apply in [section 6.2](#62-two-step-apply-for-a-database-that-you-have). The connection string has this form:

```text
postgres://<user>:<url-encoded password>@<host>:<port>/<database>?sslmode=require
```

## 4. Build and push the images

You can skip this section. CI publishes the images, public, at `ghcr.io/quantumwake`. Set `image_registry` to `ghcr.io/quantumwake` and `image_tag` to a release, for example `v0.7.1`. To use your own images:

1. Log in to the registry:

   ```bash
   doctl registry login
   ```

2. Build and push the five images. The nodes are `linux/amd64`. From the root of this repository:

   ```bash
   REG=registry.digitalocean.com/<name>   # your registry path
   TAG=v0.0.0                             # your tag
   B="docker buildx build --platform linux/amd64 --push"
   $B -f deploy/docker/Dockerfile.directory -t $REG/statefs-directory:$TAG .
   $B -f deploy/docker/Dockerfile.member    -t $REG/statefs-member:$TAG .
   $B -f deploy/docker/Dockerfile.query     -t $REG/statefs-query:$TAG .
   $B -t $REG/statefs-console:$TAG      ui
   $B -t $REG/statefs-user-console:$TAG user-ui
   ```

3. Set `image_registry` to `$REG` and `image_tag` to `$TAG` in the next section.

## 5. Give the values

Choose one way:

| Way | What it does |
|---|---|
| [5.1 The guided setup](#51-the-guided-setup) | A tool asks the questions of sections 1 to 4, checks each answer, and writes `terraform.tfvars` into a folder for this instance. It also takes the values from flags or a values file. |
| [5.2 Write terraform.tfvars by hand](#52-write-terraformtfvars-by-hand) | You copy the example file and set each value. |

### 5.1 The guided setup

The tool is `statefs-clusters`. [Set up statefs cloud clusters](cluster-folders.md) is its full guide.

1. Build the tool. From the root of this repository:

   ```bash
   go build -o bin/statefs-clusters ./cmd/statefs-clusters
   ```

2. Start the setup. Use your instance label (section 1.5) as the name:

   ```bash
   bin/statefs-clusters setup demo
   ```

   Or use the make target:

   ```bash
   make -f deploy/clusters.mk cluster-setup NAME=demo
   ```

3. Answer the questions. They follow sections 1 to 4: region, parent domain, instance label, images, database, sign-in, certificates, sizes. Press Enter to take the value in brackets.

   The tool asks only the questions that apply. It does not ask for secrets. At the end, it shows the names of the secrets that you must export (section 1.1).

4. Look at the result:

   ```bash
   bin/statefs-clusters render demo
   ```

   It shows `terraform.tfvars`, each secret by name, and the values for the statefs chart.

5. Go to [section 6](#6-make-the-instance). Use `bin/statefs-clusters plan demo` and `bin/statefs-clusters apply demo` in place of `terraform plan` and `terraform apply`. You do not run `terraform init` yourself.

The folder is `statefs-clusters/demo/`. It holds your answers, the rendered `terraform.tfvars`, the state, and a copy of the values of each apply. Keep the folder. An upgrade (`bin/statefs-clusters upgrade demo --set image_tag=...`) and the removal (section 10) use it.

### 5.2 Write terraform.tfvars by hand

1. Go to the folder:

   ```bash
   cd deploy/terraform/digitalocean
   ```

2. Copy the example values:

   ```bash
   cp terraform.tfvars.example terraform.tfvars
   ```

3. Set the values. Every variable is in [`variables.tf`](../../deploy/terraform/digitalocean/variables.tf).

**You must set:**

| Variable | Example | What it is |
|---|---|---|
| `parent_domain` | `"inst.example.com"` | The domain that you delegated in [1.3](#13-a-domain-in-digitalocean-dns). |
| `image_registry` | `"registry.digitalocean.com/<name>"` | The registry path from [section 4](#4-build-and-push-the-images). |
| `image_tag` | `"v0.0.0"` | The tag of your images. |
| `letsencrypt_email` | `"ops@example.com"` | Let's Encrypt sends certificate notices here. |

**Set in your shell, never in the file:**

| Variable | When |
|---|---|
| `TF_VAR_dns01_token` | Always. Section 1.1, step 3. |
| `TF_VAR_database_password` | With `existing_database.host` (section 3.2, A). |
| `TF_VAR_image_pull_password` | With `image_pull_server`. |

**You can set:**

| Variable | Default | What it is |
|---|---|---|
| `instance` | three random words | The instance label. 1 to 24 lowercase letters, digits or dashes. |
| `region` | `"nyc3"` | The region of the cluster, the database and the bucket. Use a region that has Spaces. |
| `vpc_ip_range` | DigitalOcean chooses | The private IP range of the new VPC. |
| `kubernetes_version_prefix` | `""` (the newest) | For example `"1.34."`. Terraform does not upgrade the cluster later. |
| `node_size` | `"s-2vcpu-4gb"` | The Droplet size of each node. |
| `node_count` | `3` | At least `members`: two members of a group never share a node. |
| `ha_control_plane` | `false` | A high-availability control plane. It costs more. |
| `control_plane_allowed_cidrs` | `[]` (all) | Only these CIDRs reach the Kubernetes API. Include your own address. |
| `database_source` | `"managed"` | `"managed"` or `"existing"`. Section 3. |
| `existing_database` | `null` | Section 3.2. |
| `database_password_revision` | `1` | Raise it by one to write a new database password. |
| `db_size` | `"db-s-1vcpu-1gb"` | The managed database's node size. |
| `db_node_count` | `1` | `1` has no standby. `2` or `3` add standbys. |
| `db_max_open_conns` | `6` | The connection pool of each directory pod. |
| `postgres_version` | `"16"` | The managed database's major version. |
| `registry_integration` | `false` | Set `true` for the DigitalOcean Container Registry. The cluster then pulls with no pull secret. |
| `image_pull_server` | `""` | The host of another private registry. Then also set `image_pull_username` and `TF_VAR_image_pull_password`. |
| `image_pull_username` | `""` | The user name for that registry. |
| `members` | `3` | Members in the replication group: one primary, the rest replicas. |
| `member_storage` | `"20Gi"` | The volume size of each member. |
| `live_tail_streams` | `256` | The live tails that one member serves at once. `0` turns the live tail off, and clients poll. |
| `query_cache_size` | `"8Gi"` | The size limit of the volume of the query service block cache, at `/cache`. A query with `positions` needs the cache. The service does not keep the cache under this size: a larger cache can make Kubernetes restart the query pod. `""` turns the cache off. |

On an existing install, the first `terraform apply` with these two variables restarts each member and the query pod, because their settings change.
| `letsencrypt_staging` | `false` | Use the Let's Encrypt staging server for trial runs. Browsers do not trust its certificates. |
| `dns01_token_revision` | `1` | Raise it by one to write a new `TF_VAR_dns01_token`. |
| `oidc` | `null` | Your identity provider. Section 2. |
| `statefs_chart` | this checkout | Another statefs chart. |
| `extra_values` | `[]` | More YAML values for the statefs chart. They apply last. |

With the DigitalOcean Container Registry, set:

```hcl
registry_integration = true
```

## 6. Make the instance

> **Warning:** The kube context on your computer can point at another cluster. This configuration does not read it. Do not add a kubeconfig path to the providers.

### 6.1 Plan and apply

With the guided setup (5.1), the commands are `bin/statefs-clusters plan <name>` and `bin/statefs-clusters apply <name>`. They run `terraform init` for you. The state is in the folder of the instance. The steps below show the plain Terraform commands.

1. Read [Terraform state and secrets](self-host.md#8-terraform-state-and-secrets). Configure a remote state backend if other people share this instance. [`digitalocean/README.md`](../../deploy/terraform/digitalocean/README.md) has an example for a Spaces bucket.
2. Prepare Terraform:

   ```bash
   terraform init
   ```

3. Look at the plan. Make sure that it only creates resources:

   ```bash
   terraform plan
   ```

4. Make the instance. This takes 15 to 30 minutes:

   ```bash
   terraform apply
   ```

5. If `apply` stops with an error, read it. For a load balancer address, a Helm timeout or a provider timing error, run `terraform apply` again. It continues from where it stopped.
6. Show the results:

   ```bash
   terraform output
   ```

### 6.2 Two-step apply for a database that you have

Do this instead of 6.1, step 4, when the database must admit the new cluster first, or when you use a Secret (section 3.2, B). This step is not verified on a real account.

With the guided setup (5.1), give the Terraform arguments after `--`, for example `bin/statefs-clusters apply demo -- -target=module.kubernetes`.

1. Make the network and the cluster only:

   ```bash
   terraform apply -target=module.kubernetes
   ```

2. Let the database admit the cluster. For a DigitalOcean Managed PostgreSQL, open the database. Under Settings, add the cluster `statefs-<instance>` to Trusted sources. The new VPC is not the database's VPC, so use the database's public host in `existing_database.host`.
3. With a Secret (3.2, B) only: make the `statefs` namespace, write the kubeconfig, and make the Secret from a file:

   ```bash
   terraform apply -target=module.install.kubernetes_namespace_v1.statefs
   eval "$(terraform output -raw kubeconfig_command)"
   kubectl --kubeconfig kubeconfig -n statefs create secret generic statefs-external-db --from-file=externalDSN=./dsn.txt
   ```

   `dsn.txt` holds the connection string on one line. Delete it after this step.
4. Make the rest:

   ```bash
   terraform apply
   ```

## 7. After apply

### 7.1 Get the kubeconfig and the operator password

The kubeconfig goes into the file `kubeconfig` in this folder. It does not change your default kube context. With the guided setup (5.1), run `bin/statefs-clusters kubeconfig demo` in place of step 1. The file is then `statefs-clusters/demo/kubeconfig`.

1. Write the kubeconfig:

   ```bash
   eval "$(terraform output -raw kubeconfig_command)"
   ```

2. Show the password of the operator console. The chart made it at first install:

   ```bash
   eval "$(terraform output -raw console_password_command)"
   ```

3. Open the operator console at `https://console.<instance>.<parent domain>`. Sign in as `ops` with that password.

### 7.2 Register the redirect URI (identity provider only)

1. Show the redirect URI:

   ```bash
   terraform output -raw sso_redirect_uri
   ```

   It is `https://home.<instance>.<parent domain>/sso/callback`.
2. Add this URI to the redirect URIs of your public client at the provider. For WorkOS, add it to the Connect OAuth application (section 2.3, step 6).

### 7.3 Install the CLIs

Install `statefs` and `statefs-admin`. Read [Install the statefs CLIs](../../INSTALL.md#install-the-statefs-clis).

### 7.4 Make the first organization and its admin

An organization is a **tenant**. The operator makes the first one and its first admin.

1. Sign in as the operator. The CLI asks for the password from 7.1:

   ```bash
   statefs-admin login https://console.<instance>.<parent domain> --user ops
   ```

2. Make the organization and its first admin. The CLI asks for a password for the admin:

   ```bash
   statefs-admin tenants create --slug acme --name "Acme" --admin alice
   ```

3. Open `https://home.<instance>.<parent domain>/signin/key`. Sign in as `alice` with that password. With an identity provider, the sign-in page at `/signin` shows only the provider's button. The password form is at `/signin/key`.

### 7.5 The first person who signs in through the provider

Skip this section without an identity provider.

With `signup = "invite"`, a new person gets an account only from an invitation.

1. Sign in as `alice` at `https://home.<instance>.<parent domain>/signin/key`.
2. Open Invitations. Select **Invite a person**.
3. Leave the email empty, or give the person's email. An email needs `email_verified` in the id_token (section 2.4).
4. Copy the link. The console shows it one time.
5. Send the link to the person.
6. The person opens the link, signs in through the provider, and lands in `acme`.

The operator cannot make an admin invitation. An admin of the organization makes it.

With `signup = "open"`, a person signs in at `https://home.<instance>.<parent domain>` and makes an organization. Each account can make up to 3 organizations.

### 7.6 A person's first key for the CLI

A person who signs in through the provider does not need a key on their own computer. The CLI signs in through the same provider:

```bash
statefs login --directory https://directory.<instance>.<parent domain>
statefs whoami
```

The CLI shows a code and a link. Open the link in any browser, sign in, and type the code. To use the browser on the same computer, add `--flow pkce_loopback`. If the account has more than one organization, add `--org <slug>`.

A job that cannot sign in needs a key. A person who signs in through the provider can make a key for their own seat, with these rules:

- It works only in an organization that an account made: with `statefs org create <name>`, or in the console. In an organization that the operator made (`acme` above), the directory refuses with 403 `identity_provider_session`. Nobody can give such a person a key, the operator included (403 `identity_provider_only`).
- The key works only while the person signs in through the provider at least once in 7 days (the issuer's `sponsor_max_idle`, default `168h`). After the next sign-in, it works again.
- The key always expires. An API key expires in 90 days or less, and a public key in 365 days or less.
- A session from such a key cannot make keys, passwords or invitations.

Make the key:

1. Sign in at `https://home.<instance>.<parent domain>` through the provider.
2. Open the organization that your account made.
3. Open Credentials. Select **Add a sign-in key for me**.
4. Choose **Make a key now**. Copy the key. The console shows it one time.
5. On the computer of the job, log in with the key. The CLI asks for it:

   ```bash
   statefs login --api-key --directory https://directory.<instance>.<parent domain>
   ```

The design is [RFC-0034](../rfcs/cluster/RFC-0034-sponsored-credentials-for-identity-provider-sessions.md).

## 8. Check that it works

### 8.1 Check the web addresses

```bash
curl -fsS https://directory.<instance>.<parent domain>/api/v1/version
```

With an identity provider, also check the providers list. It shows the issuer and the client id:

```bash
curl -fsS https://directory.<instance>.<parent domain>/auth/providers
```

### 8.2 A statefs round trip

1. Sign in as `alice` from section 7.4. The CLI uses the password one time and registers a key pair in its place:

   ```bash
   statefs login --password --username alice --tenant acme --directory https://directory.<instance>.<parent domain>
   statefs whoami
   ```

2. Make a namespace. The command shows its id:

   ```bash
   statefs create -s team=smoke
   ```

3. Write three rows and read them back:

   ```bash
   printf 'id,name\n1,one\n2,two\n3,three\n' > rows.csv
   statefs load -n <namespace id> rows.csv
   statefs export -n <namespace id>
   ```

The export shows the three rows.

### 8.3 Check the browser sign-in

Skip this section without an identity provider.

1. Open the browser's developer tools. Open the network tab.
2. Open `https://home.<instance>.<parent domain>`. Select the sign-in button.
3. Sign in at the provider.
4. Make sure that the browser comes back to `/sso/callback` and then shows your account.
5. In the network tab, find `POST /auth/oidc/code`. It answers 200.
6. Make sure that the browser made no request to the provider's token endpoint.

### 8.4 Check a CLI sign-in through the provider

1. Sign in with `statefs`:

   ```bash
   statefs login --directory https://directory.<instance>.<parent domain>
   statefs auth status
   statefs org list
   ```

2. Sign in with `parley` (optional):

   ```bash
   parley profile create demo --directory https://directory.<instance>.<parent domain> --auth oidc --flow device --use
   parley login
   parley whoami
   ```

   parley reads the issuer and the client id from the directory, as `statefs` does.

## 9. Troubleshooting

### 9.1 Infrastructure problems

#### The certificate stays pending

Browsers show a certificate warning, or `READY` is `False`.

1. Look at the certificate and its challenges:

   ```bash
   kubectl --kubeconfig kubeconfig -n statefs describe certificate statefs-wildcard-tls
   kubectl --kubeconfig kubeconfig get challenges -A
   kubectl --kubeconfig kubeconfig -n cert-manager logs deploy/cert-manager
   ```

2. Check the scopes of `TF_VAR_dns01_token` (section 1.1). To give a new token, export it and raise `dns01_token_revision` by one. Then run `terraform apply`.
3. Check the delegation again (section 1.3). Let's Encrypt reads the public DNS.
4. If Let's Encrypt refuses with a rate limit, wait. For trial runs, set `letsencrypt_staging = true`.

#### The DNS name does not resolve

1. Check the record:

   ```bash
   dig +short directory.<instance>.<parent domain>
   ```

2. If the result is empty, check the delegation (section 1.3).
3. Compare the result with `terraform output ingress_ip`.
4. Your resolver can keep an old answer. Wait for the TTL (300 seconds), or use `dig @1.1.1.1`.

#### The directory cannot reach the database

The directory pods restart, and their log shows a connection timeout.

1. Look at the log:

   ```bash
   kubectl --kubeconfig kubeconfig -n statefs logs deploy/directory
   ```

2. For a managed database: open the database. Under Settings, Trusted sources must show the cluster `statefs-<instance>`. Run `terraform apply` again. It puts back a firewall rule that someone removed.
3. For a database that you have: check its firewall (section 6.2), its host, its port and `sslmode`. Check `terraform output database_dsn_redacted`.
4. With a Secret (3.2, B): check that the Secret and its key exist:

   ```bash
   kubectl --kubeconfig kubeconfig -n statefs get secret statefs-external-db
   ```

#### The directory cannot make its tables

The log shows `permission denied for schema public`. Make the user the owner of the database, or give it `CREATE` on the `public` schema (section 3.2, step 3).

#### The pods do not start

1. Look at the pods:

   ```bash
   kubectl --kubeconfig kubeconfig -n statefs get pods
   kubectl --kubeconfig kubeconfig -n statefs describe pod <name>
   ```

2. `ImagePullBackOff` means that the cluster cannot pull an image. Check `image_registry`, `image_tag`, `registry_integration` and section 4.
3. `Pending` on a member means that it has no node. Each member needs its own node: keep `node_count` at least `members`.

### 9.2 Sign-in problems

| What you see | Cause | Fix |
|---|---|---|
| The provider's page shows `invalid_redirect_uri` for every redirect. | The redirect URI is on another client. With WorkOS: on the environment, not on the Connect OAuth application. | Add `https://home.<instance>.<parent domain>/sso/callback` to the client whose id is `oidc.client_id`. |
| The provider's page shows `application_not_found`, or a similar "unknown client" error. | `oidc.client_id` is wrong, or it is from another environment. | Copy the client id again from the same environment as the issuer. |
| The console shows "this console's sign-in is misconfigured (issuer_not_trusted)". | The discovery document's `issuer` is not exactly `oidc.issuer`, for example a trailing `/`. | Set `oidc.issuer` to the exact `issuer` field (section 2.3, step 3). Run `terraform apply`. |
| The console shows "this console's sign-in is misconfigured (redirect_uri_not_allowed)". | The console's address is not `https://home.<instance>.<parent domain>`. | Open the console at that address. |
| The console shows "the identity provider refused the sign-in (invalid_grant)". | The code was used or it expired. | Start the sign-in again. |
| The console shows "the identity provider refused the sign-in (invalid_client)", or another provider error. | The client at the provider asks for a client secret. The directory sends none. | Make the client public: token endpoint authentication `none`, PKCE `S256`. |
| The console shows "the identity provider is unavailable". The directory log shows `oidc code: provider unavailable`. | The directory cannot reach the token endpoint, the provider answered 5xx, or the answer had no id_token. | Check that the cluster can reach the provider. Check that the scope includes `openid`. |
| The browser console shows a CORS error on `/.well-known/openid-configuration`. | The provider does not let the console's origin read its discovery document. | With WorkOS: add the home address to Allowed web origins (section 2.3, step 9). Other providers: add the origin to the client's allowed origins. |
| The browser console shows a CORS error on the provider's token endpoint. | An old console image that exchanged the code in the browser. | Build and push the images from this checkout. This console sends the code to the directory. |
| The console shows "SSO needs a secure context". | The console is not on `https`. | Open `https://home.<instance>.<parent domain>`. |
| After the sign-in, 403 `signup_closed`. | `signup` is `invite` or `closed`, and the person has no account. | Send the person an invitation link (section 7.5). |
| 403 `application_tenant` when an admin makes an invitation. | The organization was made by an application. It takes no person invitations. | Invite the person into an organization that the operator or an account made. |
| 403 `invitation_email_mismatch`. | The invitation is for another email, or the id_token has no verified email. | Make an invitation without an email. Or keep `email` in `oidc.console_scope` (section 2.4) and turn on email verification in the provider. |
| 403 `identity_provider_session` when a person makes a key. | The organization was made by the operator, not by an account. | Use `statefs login --directory` (section 7.6), or make the key in an organization that your account made. |
| 403 `sponsor_inactive` when a job uses a key. | The person who made the key did not sign in through the provider for 7 days. | The person signs in again. The key then works again. |
| `statefs login --directory` says the directory lists no sign-in provider. | `oidc` is not set. | Set `oidc` (section 2). Run `terraform apply`. |
| `statefs login --directory` fails at the device step. | The client does not allow the device grant. | Turn on the device grant, or use `--flow pkce_loopback`. |
| `statefs` asks you to sign in again after a short time ("the provider issued no refresh token"). | `oidc.cli_scope` has no `offline_access`, or the provider does not give refresh tokens to this client. | Keep `offline_access` in `oidc.cli_scope` (section 2.4). Turn on refresh tokens for the client in the provider. Run `terraform apply`. |

## 10. Remove the instance

> **Warning:** These steps delete the managed database and the bucket. All tenants, identities, keys and data go away. You cannot undo this. The database and the bucket have `prevent_destroy`, so a plain `terraform destroy` stops with an error. A database that you have (section 3.2) is not deleted.

1. Make a copy of the data that you want to keep.
2. Empty the bucket in the Spaces console. A bucket with objects does not delete.
3. Open `deploy/terraform/modules/database/digitalocean/main.tf`. Change `prevent_destroy = true` to `prevent_destroy = false`. Skip this step for a database that you have.
4. Open `deploy/terraform/modules/storage/digitalocean/main.tf`. Make the same change.
5. Delete the instance:

   ```bash
   terraform destroy
   ```

   With the guided setup (5.1), run `bin/statefs-clusters destroy <name>`. It uses only the folder of the instance. Then delete the folder: it holds the state and, with `--save-secrets`, your tokens.

6. Undo the changes of steps 3 and 4 in your checkout.
7. Look for resources that remain:
   - Volumes of the members, in Volumes.
   - Load balancers, in Networking, Load Balancers.

## 11. Cost

Each resource below costs money while it exists. Prices change, so this guide does not show them. Read the pricing page of each one.

- Kubernetes (DOKS) control plane, and HA if you turn it on: <https://www.digitalocean.com/pricing/kubernetes>
- The nodes (Droplets): <https://www.digitalocean.com/pricing/droplets>
- Managed PostgreSQL (with `database_source = "managed"`): <https://www.digitalocean.com/pricing/managed-databases>
- Spaces (the bucket): <https://www.digitalocean.com/pricing/spaces-object-storage>
- The load balancer: <https://www.digitalocean.com/pricing/load-balancers>
- The member volumes (Volumes Block Storage): <https://www.digitalocean.com/pricing/volumes>
- The Container Registry: <https://www.digitalocean.com/pricing/container-registry>
- DNS records: no charge.
