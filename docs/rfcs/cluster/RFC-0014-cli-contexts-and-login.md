# RFC-0014 — CLI contexts and login

- **Status:** Draft 2026-09-07 (problem: the tenant CLI must log in with
  an existing identity or a new one, and hold several identity profiles). Builds on
  [RFC-0011](RFC-0011-identity-model.md) (identities, enrollment) and
  [RFC-0013](RFC-0013-operator-vs-user-tooling.md) (the `statefs` /
  `sfsctl` split). Ships with RFC-0013 step 2.

## 1. Today, as built

| Piece | Where | State |
|---|---|---|
| identity file | `~/.statefs/identity` (`pkg/identityfile`) | exactly one; `keygen` writes it, `enroll` adds `directory` |
| credential ladder | `client/credentials.go`, `clients/python/.../credentials.py` | explicit fields → `STATEFS_API_KEY` / `STATEFS_KEY_FILE` / `STATEFS_PRIVATE_KEY` + `STATEFS_TENANT` → the one file |
| directory URL | `--directory` / `DIRECTORY_URL` | defaults to the kind rig |
| who am I | — | no verb shows the active identity, tenant, or caps |
| several installations | — | the identity file names its `directory`, nothing selects between files |

Consequences: a second installation (kind next to a hosted one, or a
second tenant seat) means juggling env vars; a password can only be used
per call; the operator's `CLUSTER_TOKEN` sits in the same environment.

## 2. Contexts

A **context** is one way of acting: an installation, a tenant, a
credential. `~/.statefs/config` holds them; one is current.

```json
{
  "current": "example.com/alice",
  "contexts": {
    "example.com/alice": { "directory": "https://directory.example.com", "tenant": "demo", "identity": "identities/example.com/alice" },
    "kind/etl":         { "directory": "http://directory.statefs.localhost", "tenant": "demo", "api_key_ref": "keyring:statefs/kind/etl" }
  }
}
```

- **Naming.** `<installation>/<username>`, where the installation is the
  host of the enrollment URL (RFC-0011: the URL names the installation).
  The user may rename; the default needs no thought.
- **Identity files** live under `~/.statefs/identities/<installation>/<username>`,
  one per context, unchanged in format. `~/.statefs/identity` keeps
  working as the implicit context `default` (no migration step).
- **Credentials per context**: an identity file (the norm), or an api key
  stored in the OS keyring when one exists, else in the config file with
  mode 0600 and a warning. Passwords are **never stored** (§4).
- **Selection**, first hit wins: `--context`, `STATEFS_CONTEXT`, the
  config's `current`, then the legacy single file. Explicit
  `--directory` / `STATEFS_API_KEY` / `STATEFS_KEY_FILE` still override
  per field, so CI needs no config file.
- **Both SDKs** read the same file (Go `client`, Python
  `statefs_client`): a context set by the CLI is the SDK's default too.
  The shape is one JSON document, like the identity file.

## 3. Verbs (user CLI `statefs`)

| Verb | Does |
|---|---|
| `login <enroll-url>` | new identity: `keygen` + `enroll` in one step; creates and selects the context `<host>/<username>` |
| `login --identity <file>` | existing identity: registers the file as a context (reads `directory` and `username` from it) |
| `login --api-key` | prompts (never argv); stores the key for a context named `<host>/<label>` |
| `login --password` | prompts; see §4 — used once, a keypair is registered, the password is discarded |
| `context list` / `context use <name>` / `context rm <name>` | manage; `list` marks current |
| `whoami` | context, directory, tenant, identity kind and label, capabilities of the current acting token; `--json` |
| `logout [name]` | removes the context and its local credential; the server-side authenticator stays unless `--revoke` |

`keygen` and `enroll` stay as the two halves for scripted fleets.

## 4. Password login registers a key

A password is a person's authenticator; the CLI should not become a
password store. `login --password`:

1. exchanges username + password once at `/auth/token`;
2. generates a keypair locally and registers the public half through
   the existing self-service `POST /api/v1/tenant/authenticators`
   (`selfOrAdmin`: a member may add their own), label `cli@<hostname>`;
3. writes the identity file and the context; forgets the password.

Daily use is then the keypair, exactly like an enrolled identity. This
is the same shape an application can use for an external sign-in: sign
in once, self-register a key, never present the primary credential again.

## 5. `sfsctl` does not log in — superseded

Superseded by [RFC-0015](RFC-0015-operator-identity.md) §5: operators are
identities with a cluster seat, so `statefsops` / `statefsadm` use a context like any
other client; the two tools differ by which seat the context names. The
text below is kept for the record.

The operator tool's authority is kube access: its "profiles" are kube
contexts (`--kube-context`, `-n`), and the cluster token comes from the
`statefs-secrets` Secret, not from a user's environment or a context
file. Giving `sfsctl` identity files would put tenant credentials and
cluster control in one tool again — the risk RFC-0013 removes. If an
operator needs to act inside a tenant as a person, they use `statefs`
with a context.

## 6. Delivery

1. `pkg/statefsconfig` (name open): load/select/save; the ladder in both
   SDKs gains the context rung. Python and Go read byte-identical files.
2. `statefs login|context|whoami|logout`; `keygen`/`enroll` write into
   the identities directory and register a context.
3. Docs: the command-line guide, `docs/cluster/ENROLLMENT.md` (the URL
   now lands in a context), the CLI README.
4. Housekeeping: the mixed binary at `~/.local/bin/statefs` (built by the
   `make install-cli` test on 2026-09-06, defaults to the kind rig) is
   replaced by the split's installer.

## 7. Not doing

- Storing passwords, in any form.
- A context for `sfsctl` (§5).
- Per-namespace or per-verb credentials: a context is the unit.
