# Quickstart: a statefs instance on DigitalOcean

This guide is the shortest path to a running statefs instance on DigitalOcean. You run each step yourself and look at the result before the next step.

The quickstart makes:

- A new Kubernetes cluster, a VPC, a managed PostgreSQL and a Spaces bucket.
- The statefs services, with HTTPS certificates from Let's Encrypt.
- Sign-in with passwords and key pairs only. You can add an identity provider later.

[Run statefs on DigitalOcean](deploy-digitalocean.md) is the full guide: identity providers, an existing database, troubleshooting and removal. [Set up statefs cloud clusters](cluster-folders.md) is the reference for the `statefs-clusters` tool.

```mermaid
flowchart LR
  keys["1. Tokens and keys"] --> images["2. Images"]
  images --> setup["3. setup"]
  setup --> render["4. render, plan"]
  render --> apply["5. apply"]
  apply --> check["6. Check"]
```

> **Caution:** An instance costs money while it runs: three nodes, a managed database, a load balancer and a bucket. Read [section 11 of the full guide](deploy-digitalocean.md#11-cost). Remove the instance when you no longer need it (step 7).

## 0. What you need

| Item | Check |
|---|---|
| `terraform` 1.11 or newer | `terraform version` |
| `go` | `go version` |
| `kubectl`, `curl`, `dig` | `kubectl version --client` |
| `doctl`, logged in | `doctl account get` |
| A domain in DigitalOcean DNS (the **parent domain**) | `dig +short NS <parent domain>` shows `ns1.digitalocean.com.` and two more |

To put a domain in DigitalOcean DNS, read [section 1.3 of the full guide](deploy-digitalocean.md#13-a-domain-in-digitalocean-dns).

Do all steps from the root of this repository, in one terminal.

## 1. Make the tokens and keys

Make these four credentials. Keep each one in your password manager.

1. **DigitalOcean API token.** In the control panel, open API, then Tokens. Make a token with full access.
2. **DNS-01 token.** Make a second API token with the custom scopes `domain:create`, `domain:read`, `domain:update` and `domain:delete` only. cert-manager uses it for the certificates. For a first test, you can use the token of step 1.
3. **Spaces key.** Open Spaces Object Storage, then Access Keys. Make a key with full access.
4. **Registry token (only for private images).** The images are at `ghcr.io/quantumwake`. If they are public, you do not need this token. If they are private, make a GitHub personal access token (classic) with the `read:packages` scope only. The cluster uses it to pull the images.

> **Warning:** Do not put a token, a key or a password in a values file or in `terraform.tfvars`. Step 3 asks for each one and does not show what you type.

## 2. Make sure that the images exist

The setup uses the images of your checkout. The default tag is the checkout's release tag (`v*`). If HEAD has no release tag, the default tag is its 7-character commit. CI builds these images for each push to `main`, each `v*` tag and each pull request ([`images.yml`](../../.github/workflows/images.yml)).

1. Show the tag that the setup will use:

   ```bash
   git describe --tags --exact-match --match 'v*' HEAD 2>/dev/null || git rev-parse --short=7 HEAD
   ```

2. Make sure that CI finished for this commit:

   ```bash
   gh run list --workflow images.yml --commit "$(git rev-parse HEAD)"
   ```

   The status is `completed` and the result is `success`.

3. If there is no successful run, push your commit, or start a run for your branch:

   ```bash
   gh workflow run images.yml --ref "$(git branch --show-current)"
   ```

4. Or build and push the images from your computer. Log in to the registry first:

   ```bash
   docker login ghcr.io
   make -f deploy/clusters.mk images REGISTRY=ghcr.io/<your user>
   ```

> **Note:** The commit must be pushed and built. Uncommitted changes are not in the images.

## 3. Run the setup

1. Choose a name for the instance, for example `demo`. The name is also the instance label. Every address is under `<name>.<parent domain>`.
2. Start the setup:

   ```bash
   make -f deploy/clusters.mk cluster-setup NAME=demo ARGS=--save-secrets
   ```

3. Answer the questions. Press Enter to take the value in brackets.

   | Question | Answer |
   |---|---|
   | Cloud | `digitalocean` |
   | Region | a region with Spaces, for example `ams3` |
   | Parent domain | your parent domain |
   | Instance label | Enter (the name from step 1) |
   | Image registry | Enter |
   | Image tag | Enter (the tag from step 2) |
   | Pull from this account's DigitalOcean Container Registry | `n` |
   | Does the registry need a user name and a password | `n` for public images. `y` for private images. |
   | Registry host for the pull secret | Enter (`ghcr.io`) |
   | Registry user name | your GitHub user name |
   | Database | `managed` |
   | Sign-in | `none` |
   | Email for Let's Encrypt notices | your email |
   | Use the Let's Encrypt staging server | `n` |
   | Sizes | Enter for each |

4. The setup then asks for each secret that is not in your shell. Paste the credentials from step 1:

   | Secret | Credential |
   |---|---|
   | `DIGITALOCEAN_ACCESS_TOKEN` | the API token (1) |
   | `SPACES_ACCESS_KEY_ID`, `SPACES_SECRET_ACCESS_KEY` | the Spaces key (3) |
   | `TF_VAR_dns01_token` | the DNS-01 token (2) |
   | `TF_VAR_image_pull_password` | the registry token (4), only for private images |

   The setup writes them to `statefs-clusters/demo/secrets.env` (mode 0600). Only `plan`, `apply` and `destroy` read the file.

> **Warning:** `secrets.env` holds your tokens in plain text. Use `--save-secrets` only on a computer that only you use. Without it, export the secrets in your shell before each `plan`, `apply` and `destroy`.

To give the answers without prompts, use a values file. Read [the values file](cluster-folders.md#the-values-file).

## 4. Look at the values and the plan

1. Show the rendered values. Make sure that the image registry and the image tag are correct:

   ```bash
   make -f deploy/clusters.mk cluster-render NAME=demo
   ```

2. Show the plan:

   ```bash
   make -f deploy/clusters.mk cluster-plan NAME=demo
   ```

   The plan only creates resources. The last line is similar to `Plan: 21 to add, 0 to change, 0 to destroy.`

## 5. Make the instance

1. Apply the plan. This takes 15 to 30 minutes:

   ```bash
   make -f deploy/clusters.mk cluster-apply NAME=demo
   ```

2. If the apply stops with an error, read the error. For a timeout of Helm, of a load balancer or of a provider, run the same command again. It continues from where it stopped.
3. Get the kubeconfig. It goes to `statefs-clusters/demo/kubeconfig`. Your default kube context does not change:

   ```bash
   make -f deploy/clusters.mk cluster-kubeconfig NAME=demo
   ```

4. Make sure that the pods run:

   ```bash
   kubectl --kubeconfig statefs-clusters/demo/kubeconfig -n statefs get pods
   ```

   Every pod is `Running`. A pod in `ImagePullBackOff` cannot pull its image: read step 2 and the registry token.

## 6. Check that it works

In these commands, `<host>` is `<name>.<parent domain>`, for example `demo.inst.example.com`.

1. Check the directory:

   ```bash
   curl -fsS https://directory.<host>/api/v1/version
   ```

2. Show the password of the operator console:

   ```bash
   kubectl --kubeconfig statefs-clusters/demo/kubeconfig -n statefs get secret directory-console-basic-auth -o jsonpath='{.data.password}' | base64 --decode; echo
   ```

3. Open `https://console.<host>`. Sign in as `ops` with that password.
4. Make the first organization and its admin. Do [section 7.4 of the full guide](deploy-digitalocean.md#74-make-the-first-organization-and-its-admin).
5. Do a round trip with the statefs CLI. Do [section 8.2 of the full guide](deploy-digitalocean.md#82-a-statefs-round-trip).

## 7. Change or remove the instance

- To use new images, check out the new commit or tag, then run `make -f deploy/clusters.mk cluster-upgrade NAME=demo ARGS="--set image_tag=<tag>"`. Then run `cluster-apply`.
- To remove the instance, do [section 10 of the full guide](deploy-digitalocean.md#10-remove-the-instance). Use `make -f deploy/clusters.mk cluster-destroy NAME=demo`. Then delete the folder `statefs-clusters/demo/`.

## When a step fails

Copy the full error. Look for it in [troubleshooting](deploy-digitalocean.md#9-troubleshooting). If it is not there, open an issue with the error, the step, and the output of `cluster-render`. The output of `cluster-render` has no secret.
