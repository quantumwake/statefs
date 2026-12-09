# Design note: one click launches a test instance

**Status: not built.** This note records the design for later work. Today, `statefs-clusters` ([guide](../guides/cluster-folders.md)) makes a folder per instance and runs `plan` and `apply` from the command line. Its local page only reads.

## The problem

To launch a test instance today, a person edits a tfvars file, exports four or more secrets, and runs `plan` and `apply`. Most values are the same for every test instance: the cloud account, the parent domain, the image registry, the identity provider. The goal: register these values once, then launch an instance from the local page with a name and one click.

## Example

This example is hypothetical: nothing in it is built.

1. Once: you register a launch profile `do-test`. It names your DigitalOcean account, the parent domain `inst.example.com`, your registry, and the OIDC client of your identity provider.
2. On the page, you type `demo`, pick `do-test`, and click **Launch**.
3. The page shows the plan: 21 resources to add. You click **Apply**.
4. The page streams the Terraform log. After about 15 minutes, `demo` shows its links, all green.

## C0: one picture

```mermaid
flowchart LR
  you["You"] -->|"name + profile, one click"| page["Local page"]
  page -->|"the values you registered once"| tf["Terraform"]
  tf -->|"makes"| inst["A new test instance in your cloud"]
```

## C1: the parts and what they trust

```mermaid
flowchart TB
  you["Developer"] --> page["Local page<br/>127.0.0.1 only"]
  page --> profiles["Launch profiles<br/>non-secret values"]
  page --> secrets["Secret store<br/>keychain or a password manager CLI"]
  page --> tf["Terraform<br/>deploy/terraform/&lt;cloud&gt;"]
  tf --> cloud["Cloud account<br/>DigitalOcean or AWS"]
  tf --> dns["DNS zone<br/>the delegated parent domain"]
  inst["New instance"] --> idp["Identity provider<br/>OIDC client registered once"]
  tf --> inst
```

## What must be registered beforehand

| Value | Secret? | Notes |
|---|---|---|
| Cloud and region | no | `digitalocean` or `aws`, and a region with object storage. |
| Cloud credentials | yes | DigitalOcean: an API token and a Spaces key. AWS: a profile or a role to assume. Prefer short-lived credentials. |
| Parent domain | no | Already delegated to the cloud's DNS. |
| DNS-01 token (DigitalOcean) | yes | Domain scopes only. AWS uses a pod identity instead. |
| Image registry and tag | no | A tag, or a channel that resolves to the newest tag. |
| Registry pull password | yes | Only for a registry that is not the cloud's own. |
| OIDC issuer and client id | no | One public client (PKCE) for the tenant console. |
| Let's Encrypt email, staging flag | no | Staging for trial runs. |
| Sizes | no | Node size and count, database size. The defaults are the smallest that run 3 members. |

### The redirect URI problem

The tenant console's redirect URI depends on the instance name: `https://home.<instance>.<parent>/sso/callback`. Most identity providers do not accept a wildcard redirect URI. A one-click launch must solve this in one of three ways:

- **A. A pool of names.** Register the redirect URIs of a fixed set of names (`test-1` to `test-9`) once. The page offers only free names from the pool. This needs no new code at the identity provider. It is the first choice.
- **B. Register at launch.** The launcher calls the identity provider's admin API to add the redirect URI, and removes it on destroy. This needs an admin credential for the identity provider.
- **C. No OIDC.** Launch with passwords and key pairs only (`oidc` unset). This works today.

## Where the values live

- **Non-secret values:** `statefs-clusters/.profiles/<profile>.tfvars`. Git ignores it, as it ignores the rest of `statefs-clusters/`. `new <name> --profile <profile>` would copy it in and set `instance`.
- **Secrets:** not in a file of the tool. A profile names each secret by reference, for example a keychain item or `op://vault/item/field`. At launch, the tool reads the reference and passes the value to the Terraform process in its environment only. Nothing writes the value to disk.
- **The tfvars of each instance** stays in its folder, as today. A launch writes the same files that `new` writes, so the command line and the page stay interchangeable.

A hosted launcher, for a team instead of one laptop, belongs to a composition on top of the core (for example a hosted console). It is not part of this tool.

## What the page would call

All routes stay on 127.0.0.1. The routes that change something need a per-session token in a header, because a loopback address alone does not stop a request from another page in the same browser.

| Route | Does |
|---|---|
| `GET /api/profiles` | Lists the profiles: names and non-secret values. |
| `POST /api/launch {name, profile}` | Checks the name (rule, free, in the pool when A). Runs `new`, then `plan`. Returns a plan summary and a plan id. |
| `POST /api/apply {name, plan_id}` | Runs `apply` on that saved plan only. One run per folder: a lock file in the folder. |
| `GET /api/runs/<name>` | Streams the Terraform log (server-sent events). Secret values never appear: Terraform masks sensitive values. |
| `POST /api/destroy {name, confirm}` | Needs the name typed again. Stops at `prevent_destroy` as today. |

The plan file holds secrets. It stays in the folder (mode 0600), and the tool deletes it after `apply`.

## C2: inside the tool

```mermaid
flowchart LR
  page["Page (embedded HTML)"] --> api["HTTP routes<br/>loopback, Host check, session token"]
  api --> reader["State reader<br/>whitelist, no sensitive outputs"]
  api --> launcher["Launcher<br/>profile + name -> folder"]
  launcher --> secrets["Secret references<br/>resolved into the child env only"]
  launcher --> runner["Runner<br/>terraform init, plan -out, apply plan"]
  runner --> log["Run log stream"]
```

## Not decided

- Name pool (A) or admin API (B) for the redirect URIs.
- Which secret stores to support first: the macOS keychain, `op`, `pass`.
- Whether a launch builds and pushes images first, or only uses a tag that exists.
