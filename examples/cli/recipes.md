# CLI recipes

Short tasks with the `statefs` CLI. Each recipe ran against the kind demo. The full reference is [cli/cmd/statefs/README.md](../../cli/cmd/statefs/README.md).

## Install the CLI and sign in

From the repository root:

```bash
make install-cli          # statefs and statefs-admin into ~/.local/bin, built from this checkout
make install-cli-release  # or the latest GitHub release, checksum-verified
statefs version
```

Sign in to the kind demo. The CLI shows a code: open http://idp.statefs.localhost/device, type the code, and sign in as `check` (the password is `IDP_CHECK_PASSWORD` in `.statefs/statefs-demo/secrets.env`).

```bash
statefs login --directory http://directory.statefs.localhost --ingress 127.0.0.1:80 --domain statefs.localhost
statefs whoami
```

The context remembers `--ingress` and `--domain`, so later commands do not need them. To sign in with an API key instead, add `--api-key`. The CLI reads the key from a hidden prompt, or from stdin when stdin is not a terminal. It never reads the key from the command line.

## Create a namespace and load a CSV

```bash
printf 'sym,px,qty\nAAPL,191.2,100\nMSFT,415,50\nAAPL,192.8,25\n' > trades.csv
ns=$(statefs create -s example=cli-recipes -s team=fx)   # prints the new id (a UUID)
statefs load -n "$ns" trades.csv
```

```text
trades.csv: 3 rows
loaded into 82b2b25d-0d28-4201-a31d-9dad9063eb52: 3 rows (52 B read) in 4ms, 750 rows/s
```

`load` takes CSV and Parquet files, or directories of them. A CSV cell becomes the tightest type that fits (an integer before a float). A cell that starts with `{` or `[` becomes JSON. An empty cell is left out of its row.

While a large load runs, a line on stderr shows its progress. The line is drawn again in place about five times a second:

```text
 58.1%  116.2 MB / 200.0 MB  1,796,800 rows  345,527 rows/s  22.3 MB/s  ETA 4s
```

The percentage and the ETA come from the file size. When the size is not known (a pipe, such as `/dev/stdin`), the line shows only the bytes, the rows and the rates. The line is drawn only when stderr is a terminal. Use `--progress always` to also get a plain line every 10 seconds when stderr is not a terminal, or `--progress never` to turn the line off. The summary line is always printed.

When a load fails or you stop it with Ctrl-C, the summary tells you where it stopped:

```text
load into 82b2b25d-0d28-4201-a31d-9dad9063eb52 failed: 4,000 rows (301.1 KB read) in 12ms, 324,451 rows/s
stopped in rows.csv: batch #5 (lines 4,002-5,001) failed; the last good batch #4 ended with the row at line 4,001
```

The rows up to that line are in the namespace. To continue, load the rows that come after it. If the error was a timeout, a lost connection or Ctrl-C, the failed batch can also be in the namespace. Check the namespace before you load that batch again.

## Export to CSV or Parquet

```bash
statefs export -n "$ns"                      # CSV to stdout
statefs export -n "$ns" -o trades.parquet    # Parquet
```

```text
_by,px,qty,sym
admin,191.2,100,AAPL
admin,415,50,MSFT
admin,192.8,25,AAPL
```

The export stops at the head it saw when it started, so it ends even while writers append. The columns come from the first page of rows: a key that first shows up later is not in the file. The member adds `_by` (the username of the writer) to each row.

## Find namespaces by scope or by name

```bash
statefs find -s example=cli-recipes          # every namespace whose scope holds example=cli-recipes
statefs find --name 82b2                     # an id prefix or a display name
statefs scope -n "$ns"                       # one namespace's record
statefs scope -n "$ns" -s owner=desk-7       # add a key to its scope
```

```text
82b2b25d-0d28-4201-a31d-9dad9063eb52  group=default.group-a  scope={"example":"cli-recipes","team":"fx","tenant":"demo"}
```

A scope match is containment: a namespace with the scope `{"team":"fx","example":"cli-recipes"}` matches `-s team=fx`.

## Share a namespace you own

```bash
statefs grant -n "$ns" --to demo.check --access read    # read, write, or none
statefs grants                                          # grants on what you own; an admin sees the tenant's
statefs revoke -n "$ns" --from demo.check
```

```text
demo.check may now read 82b2b25d-0d28-4201-a31d-9dad9063eb52
NAMESPACE                             MEMBER      ACCESS
82b2b25d-0d28-4201-a31d-9dad9063eb52  demo.check  read
demo.check no longer has access to 82b2b25d-0d28-4201-a31d-9dad9063eb52
```

`--to` takes the username of a member of your tenant. The tenant console lists the members on its **Members** page.

## Ask for sync durability

```bash
statefs durability -n "$ns" --mode sync      # the namespace's floor: every append waits for a replica
ns2=$(statefs create -s team=fx --durability sync)
```

## Copy a namespace

```bash
ns2=$(statefs create -s example=cli-recipes -s copy=yes)
statefs clone --from "$ns" --to "$ns2"
```

## Where a namespace lives

```bash
statefs route -n "$ns"
```

```text
namespace  82b2b25d-0d28-4201-a31d-9dad9063eb52
group      default.group-a
leader     http://group-a-1.statefs.localhost
group URL  http://group-a-1.statefs.localhost
```

## The engine on a data directory (no server)

`statefs local` runs the engine in the CLI process. It needs no sign-in. It does not run on Windows.

```bash
echo '[{"sym":"AAPL","px":191.2},{"sym":"MSFT","px":415.0}]' | statefs local append trades
statefs local read trades
statefs local schema trades
statefs local read -d /tmp/elsewhere trades   # another data directory (default ./data)
```

```text
{"namespace":"trades","row_start":0,"row_end":1,"row_count":2,"block_id":"c3727271-62b5-4b78-84c2-36cd6e54ee41"}
{"records":[{"px":191.2,"sym":"AAPL"},{"px":415,"sym":"MSFT"}],"total_rows":2,"has_more":false,"next_offset":2}
{"namespace":"trades","columns":[{"name":"px","type":"float64","nullable":true},{"name":"sym","type":"string","nullable":true}]}
```

The engine writes its log lines to stderr.
