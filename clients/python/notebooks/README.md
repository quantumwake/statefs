# statefs Python notebooks

Six notebooks that walk through the Python client, in the order a developer
needs it. Each runs top to bottom on its own.

| Notebook | What it shows |
|---|---|
| [`01_connect_and_store.ipynb`](01_connect_and_store.ipynb) | connect and authenticate, create a namespace, append one batch and many, sync durability, read back, delete |
| [`02_bulk_loading.ipynb`](02_bulk_loading.ipynb) | 50,000 wide rows in batches, splitting a batch the member refuses as too large, verifying with `head` and SQL |
| [`03_fetching_data.ipynb`](03_fetching_data.ipynb) | find namespaces by scope and name, `head`, `scan` slices, paged reads with your own cursor, `read_df`, indexes (`lookup`, `range`, `rows`) |
| [`04_querying.ipynb`](04_querying.ipynb) | server-side SQL (`query`, `query_df`): aggregates, filters, window functions, JSON columns, an index filter |
| [`05_following_new_rows.ipynb`](05_following_new_rows.ipynb) | follow a namespace with the live tail (`events`), with a saved cursor that survives a restart |
| [`06_market_timeseries.ipynb`](06_market_timeseries.ipynb) | many namespaces found by scope, analytics server-side, charts |

Notebooks 03 and 04 read the dataset notebook 02 loads, and load a small one
if it isn't there.

## Configure

Every notebook reads its configuration from the environment:

```sh
export STATEFS_DIRECTORY=https://directory.example     # your statefs directory
export STATEFS_KEY_FILE=/path/to/identity               # an enrolled keypair identity file
# or: export STATEFS_API_KEY=sk_...                     # an API key
# optional: export STATEFS_TENANT=<slug>                # when the identity is in several tenants
```

With neither `STATEFS_KEY_FILE` nor `STATEFS_API_KEY` set, the client uses
`~/.statefs/identity`, the file `statefs enroll` writes.

The first cell of each notebook installs the client from this checkout
(`%pip install -e ..`). Without a checkout, install version 0.6 or later from
PyPI: `%pip install "statefs-client[pandas,keypair]>=0.6"`.

## Run against a local statefs

[`local_stack.sh`](local_stack.sh) runs a throwaway statefs that clients reach at 127.0.0.1: Postgres 16 in a
docker container, the directory, one member and the query service, built
from this repository with `go build`. Data-plane tickets are on, as in a real
deployment.

```sh
cd clients/python/notebooks
./local_stack.sh up                     # needs go, docker, openssl, curl
./local_stack.sh enrol notebook-dev     # needs a python3 with statefs-client[keypair]
# paste the two export lines it prints, then:
jupyter lab
```

`./local_stack.sh down` stops everything and removes the container and the
state folder (`.local-stack/`, which holds the generated secrets).

On one member there is no replica, so a `sync=True` append in notebook 01
reports `DurabilityNotConfirmed`; the notebook shows how to handle that.

To check every notebook end to end:

```sh
for f in 0*.ipynb; do jupyter nbconvert --to notebook --execute --output-dir /tmp/executed "$f"; done
```
