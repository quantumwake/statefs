# go/client: the Go client against a cluster

This example uses the Go client, [`client`](../../../client), against a running statefs. The program:

1. Reads the credential from the environment and signs in.
2. Creates a namespace. The directory makes its id (a UUID). The scope `{"example": "go-client"}` is a label to find it by later.
3. Appends two rows with an `Appender`. An `Appender` follows the primary when it moves.
4. Asks the directory which member serves the namespace (`Route`), then reads every row back (`Scan`).
5. Follows the namespace with the live tail (`Events`) while it appends three more rows, and stops when it has them all.

If the member does not serve the live tail, `Events` returns `ErrEventsUnsupported`. The program then polls: it reads the head, scans the new rows, and waits one second. The code is [main.go](main.go).

## Run it against the kind demo

Start the demo with `make install` ([INSTALL.md](../../../INSTALL.md)). Set a credential as [the examples README](../../README.md#credentials-for-the-kind-demo) shows. Then, from the repository root:

```bash
cd examples/go
go run ./client -directory http://directory.statefs.localhost -ingress 127.0.0.1:80
```

`-ingress` sends every `*.statefs.localhost` host to the demo's ingress, so you do not need to edit `/etc/hosts`. Against a real installation, give only `-directory https://directory.<domain>`.

The client reads these environment variables, first match wins: `STATEFS_ID_TOKEN`, `STATEFS_ID_TOKEN_COMMAND`, `STATEFS_API_KEY`, `STATEFS_KEY_FILE`, `STATEFS_PRIVATE_KEY`. With none of them, it uses the identity file `~/.statefs/identity`. `STATEFS_TENANT` selects the tenant when the identity has seats in more than one.

## What it prints

The namespace id is different each time.

```text
signed in to tenant demo
created namespace 6e4cb49e-3b38-40ee-adbe-7d40acee3793
appended rows 0..1
row 0: map[_by:admin px:191.2 sym:AAPL]
row 1: map[_by:admin px:415 sym:MSFT]
followed row 2: map[_by:admin seq:0 sym:TICK]
followed row 3: map[_by:admin seq:1 sym:TICK]
followed row 4: map[_by:admin seq:2 sym:TICK]
followed to position 5 over the live tail
```

The member adds `_by` to each row. Its value is the username from the verified ticket of the writer (`admin` with the admin's API key, `demo.check` with the `check` sign-in). A client cannot set `_by` itself.

The kind demo turns the live tail on. The Helm chart turns it off until you set `group.limits.eventsMaxStreams`. With the tail off, the last line is `followed to position 5 by polling`.

## Next

- [python/follow](../../python/follow): the same follower in Python, with a cursor that survives a restart.
- The client API: the package documentation in [client.go](../../../client/client.go), [events.go](../../../client/events.go) and [index.go](../../../client/index.go).
- Allowed kinds ([RFC-0035](../../../docs/rfcs/cluster/RFC-0035-allowed-kinds.md)): `WriteKinds` says what this account may write in a namespace. An `Append` of another kind returns a `*KindNotAllowedError` with the row and the kind. The calls are in [allowedkinds.go](../../../client/allowedkinds.go).
