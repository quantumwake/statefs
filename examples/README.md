# Examples

Small programs that each show one way to use statefs. Each folder has a README that tells you what the example shows, how to run it, and what it prints.

| Example | What it shows | Needs a server |
|---|---|---|
| [go/embedded](go/embedded) | The engine as a Go library: open a data directory, append, read, close. | No |
| [go/client](go/client) | The Go client: sign in, create a namespace, append, read back, follow new rows. | Yes |
| [python/quickstart](python/quickstart) | The Python client: sign in, create a namespace, append a batch, scan, SQL. | Yes |
| [python/follow](python/follow) | A follower that saves its cursor and continues after a restart. | Yes |
| [cli/recipes.md](cli/recipes.md) | The `statefs` CLI: create, load a CSV, export Parquet, find by scope, grants. | Yes, except `statefs local` |
| [parley/channels.md](parley/channels.md) | parley channels on statefs: create, post, read, wait. | Yes |

The examples that need a server run against the local kind demo. To start it, run `make install` from the repository root ([INSTALL.md](../INSTALL.md)).

More to look at:

- [clients/python/notebooks](../clients/python/notebooks): six Jupyter notebooks for the Python client.
- [demos](../demos): the replication demo, the cluster demos and the index benchmark.
- [docs/developers/demos.md](../docs/developers/demos.md): every demo, with what you will see.

## Credentials for the kind demo

The Go and Python examples read the credential from the environment. Use one of these two:

- **Your sign-in from the statefs CLI.** Sign in once, then give the examples the command that prints a current token:

  ```bash
  statefs login --directory http://directory.statefs.localhost --ingress 127.0.0.1:80 --domain statefs.localhost
  export STATEFS_ID_TOKEN_COMMAND="statefs auth id-token"
  ```

  `statefs login` shows a code. Open http://idp.statefs.localhost/device, type the code, and sign in as the seed user `check`. Its password is `IDP_CHECK_PASSWORD` in `.statefs/statefs-demo/secrets.env`.
- **An API key.** Sign in to the tenant console at http://home.statefs.localhost/signin/key as `admin` (the password is `ADMIN_PASSWORD` in the same file). Open **Credentials**, choose **Add a credential for me**, then **Issue an API key**. The console shows the key once.

  ```bash
  export STATEFS_API_KEY=sk_...
  ```

If you chose a port other than 80 for the demo, add `:<port>` to each URL and use `127.0.0.1:<port>` as the ingress.

## Build the Go examples

The Go examples are one module, [go](go), that builds against this checkout. From the repository root:

```bash
cd examples/go
go build ./... && go vet ./...
```
