// Command client uses the Go client against a running statefs: it signs
// in, creates a namespace, appends rows, reads them back, then follows the
// namespace while it appends more. The credential comes from the
// environment, in this order: STATEFS_ID_TOKEN, STATEFS_ID_TOKEN_COMMAND,
// STATEFS_API_KEY, STATEFS_KEY_FILE, STATEFS_PRIVATE_KEY, then the
// identity file ~/.statefs/identity (client.CredentialsFromEnv).
//
//	export STATEFS_API_KEY=sk_...
//	go run ./client -directory http://directory.statefs.localhost -ingress 127.0.0.1:80
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/quantumwake/statefs/client"
	"github.com/quantumwake/statefs/pkg/types"
)

func main() {
	directory := flag.String("directory", os.Getenv("DIRECTORY_URL"), "the directory URL")
	ingress := flag.String("ingress", "", "host:port that serves every *.<domain> host (the kind demo: 127.0.0.1:80)")
	domain := flag.String("domain", "statefs.localhost", "the host name suffix the ingress serves")
	flag.Parse()

	if *directory == "" {
		log.Fatal("give -directory or DIRECTORY_URL")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	if err := run(ctx, *directory, *ingress, *domain); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, directory, ingress, domain string) error {
	// On the kind demo the host names resolve only through the ingress.
	var hc *http.Client
	if ingress != "" {
		hc = client.NewIngressHTTPClient(domain, ingress, 0)
	}

	c := client.New(directory, "", hc)
	c.Credentials = client.CredentialsFromEnv()
	if !c.Credentials.Configured() {
		return errors.New("no credential: set STATEFS_API_KEY, STATEFS_KEY_FILE or STATEFS_ID_TOKEN_COMMAND")
	}

	me, err := c.Whoami(ctx)
	if err != nil {
		return fmt.Errorf("sign in: %w", err)
	}
	fmt.Printf("signed in to tenant %s\n", me.Tenant)

	// An empty name asks the directory to mint the id (a UUID). The scope
	// is free-form labels that FindNamespaces searches later.
	ns, err := c.CreateNamespace(ctx, "", map[string]any{"example": "go-client"})
	if err != nil {
		return fmt.Errorf("create namespace: %w", err)
	}
	fmt.Printf("created namespace %s\n", ns)

	app, err := c.Appender(ctx, ns)
	if err != nil {
		return fmt.Errorf("open appender: %w", err)
	}

	res, err := app.Append(ctx, []types.Record{
		{"sym": "AAPL", "px": 191.2},
		{"sym": "MSFT", "px": 415.0},
	})
	if err != nil {
		return fmt.Errorf("append: %w", err)
	}
	fmt.Printf("appended rows %d..%d\n", res.RowStart, res.RowEnd)

	// Reads go to a member of the namespace's group. Route asks the
	// directory which one; ReadURL is the primary.
	target, err := c.Route(ctx, ns)
	if err != nil {
		return fmt.Errorf("route: %w", err)
	}
	member := target.ReadURL()

	_, err = c.Scan(ctx, member, ns, client.ScanOptions{}, func(offset int64, records []types.Record) error {
		for i, rec := range records {
			fmt.Printf("row %d: %v\n", offset+int64(i), rec)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("scan: %w", err)
	}

	head, err := c.Head(ctx, member, ns)
	if err != nil {
		return fmt.Errorf("head: %w", err)
	}

	return follow(ctx, c, app, member, ns, head)
}

// follow appends three more rows and receives them from the live tail,
// starting at from. The stream delivers every row from that position,
// so rows appended before it opens are not missed. A member without the live tail answers
// ErrEventsUnsupported; then the example polls Head and Scans instead.
func follow(ctx context.Context, c *client.Client, app *client.Appender, member, ns string, from int64) error {
	const more = 3

	go func() {
		for i := 0; i < more; i++ {
			if _, err := app.Append(ctx, []types.Record{{"sym": "TICK", "seq": int64(i)}}); err != nil {
				log.Printf("append: %v", err)
				return
			}
		}
	}()

	want := from + more
	tailCtx, stop := context.WithCancel(ctx)
	defer stop()

	errStop := errors.New("got every row")
	pos, err := c.Events(tailCtx, member, ns, client.EventsOptions{From: from}, func(offset int64, records []types.Record) error {
		for i, rec := range records {
			fmt.Printf("followed row %d: %v\n", offset+int64(i), rec)
		}
		if offset+int64(len(records)) >= want {
			return errStop
		}
		return nil
	})

	switch {
	case errors.Is(err, errStop):
		fmt.Printf("followed to position %d over the live tail\n", want)
		return nil
	case errors.Is(err, client.ErrEventsUnsupported):
		fmt.Println("this member has no live tail; polling instead")
		return poll(ctx, c, member, ns, from, want)
	case err != nil:
		return fmt.Errorf("follow: %w", err)
	}

	// The stream ended cleanly (its ticket expired): continue from pos.
	return poll(ctx, c, member, ns, pos, want)
}

// poll is the fallback follower: ask for the head, scan what is new,
// remember the position, wait, repeat.
func poll(ctx context.Context, c *client.Client, member, ns string, from, want int64) error {
	for from < want {
		head, err := c.Head(ctx, member, ns)
		if err != nil {
			return fmt.Errorf("head: %w", err)
		}

		if head > from {
			_, err := c.Scan(ctx, member, ns, client.ScanOptions{Start: from, End: head}, func(offset int64, records []types.Record) error {
				for i, rec := range records {
					fmt.Printf("polled row %d: %v\n", offset+int64(i), rec)
				}
				return nil
			})
			if err != nil {
				return fmt.Errorf("scan: %w", err)
			}
			from = head
			continue
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}

	fmt.Printf("followed to position %d by polling\n", want)
	return nil
}
