// The bench verb: measure how fast a namespace takes writes, from the
// caller's own seat. `statefs bench write` runs a ladder of target rates
// against ONE namespace through the client SDK (cli/internal/benchwrite
// is the engine), prints a table per step, and stops at once when the
// server refuses or slows past a limit. It writes rows and deletes
// nothing: the namespace and its rows stay, and the report names it.
//
// It refuses to run against anything but a local or kind directory
// unless --yes is given, after it has printed what it is about to do.
package verbs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/quantumwake/statefs/cli/internal/benchwrite"
	"github.com/quantumwake/statefs/client"
)

// Exit codes of `statefs bench write` beyond 0 (ran, or stopped at a row
// or time limit) and 1 (could not start).
const (
	benchExitRefusedTarget = 2   // not a local directory and no --yes
	benchExitSafetyStop    = 3   // the error-rate or p99 rule stopped the run
	benchExitInterrupted   = 130 // Ctrl-C
)

// NewBenchCmd is the parent of the bench verbs.
func NewBenchCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "bench",
		Short: "Measure statefs from your seat (bench write)",
	}

	cmd.AddCommand(newBenchWriteCmd())
	return cmd
}

// benchWriteFlags are the flags of `bench write`.
type benchWriteFlags struct {
	namespace   string
	create      bool
	rates       string
	step        time.Duration
	batch       int
	concurrency int
	rowBytes    int
	syncPct     int
	closedLoop  bool
	maxErrorPct float64
	maxP99      time.Duration
	maxRows     int64
	maxDuration time.Duration
	timeout     time.Duration
	jsonPath    string
	yes         bool
	anyNS       bool
}

func newBenchWriteCmd() *cobra.Command {
	var f benchWriteFlags
	cmd := &cobra.Command{
		Use:   "write",
		Short: "Write a ladder of target rates into one namespace and report throughput and latency",
		Long: `Write a ladder of target rates into one namespace and report, per step,
the rows/s and MB/s achieved, the batch latency (p50/p90/p99/max) and the
answers by class (200, 202, 307, 413, 429/503 refused, 5xx, 4xx, timeout).

Open loop (the default): batches arrive on a fixed schedule and latency is
measured from when each was due, so a slow server cannot hide behind a
slow client. --closed-loop sends back to back from --concurrency workers.

The run stops at once when a step's failed share passes --max-error-pct,
its p99 passes --max-p99, or --max-rows / --max-duration is reached.
Ctrl-C stops it cleanly; the table so far is printed. Refusals are counted,
never retried in a loop.

The tool deletes nothing. -n names the namespace by id or display name. It
must exist, or --create makes it (the name becomes its display name, and
the directory mints its id). An existing namespace that bench write did
not create is refused unless --any-namespace is given.
A directory that is not local (localhost, 127.0.0.1, *.localhost, with no
--ingress to another host) needs --yes.

Exit codes: 0 ran or reached a row/time limit; 2 refused (no --yes);
3 stopped by the error-rate or p99 rule; 130 interrupted.`,
		Example: `  statefs bench write -n bench-local --create
  statefs bench write -n bench-local --rates 100,500,1000 --step 20s --batch 1000 --sync-pct 100
  statefs bench write -n bench-write-2026-12-06 --create --rates 100,250,500,1000 --yes --json bench.json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runBenchWrite(cmd, f)
		},
	}

	fl := cmd.Flags()
	fl.StringVarP(&f.namespace, "namespace", "n", "", "the namespace to write into, by id or display name (required; never deleted)")
	fl.BoolVar(&f.create, "create", false, "create the namespace when it does not exist (otherwise the run refuses to start)")
	fl.StringVar(&f.rates, "rates", "100,500,1000,2500,5000,10000", "target rows/s, one step each (open loop)")
	fl.DurationVar(&f.step, "step", 30*time.Second, "how long each step lasts")
	fl.IntVar(&f.batch, "batch", 100, "rows per append")
	fl.IntVar(&f.concurrency, "concurrency", 8, "batches in flight at most")
	fl.IntVar(&f.rowBytes, "row-bytes", 512, "JSON size of one row (an event-shaped row padded with text)")
	fl.IntVar(&f.syncPct, "sync-pct", 0, "percent of batches that ask for sync (replica-confirmed) durability, 0-100")
	fl.BoolVar(&f.closedLoop, "closed-loop", false, "send back to back as fast as the server answers, one step of --step (ignores --rates)")
	fl.Float64Var(&f.maxErrorPct, "max-error-pct", 5, "stop when a step's failed or refused batches are above this percent")
	fl.DurationVar(&f.maxP99, "max-p99", 2*time.Second, "stop when a step's p99 batch latency is above this")
	fl.Int64Var(&f.maxRows, "max-rows", 2_000_000, "stop before sending more rows than this")
	fl.DurationVar(&f.maxDuration, "max-duration", 5*time.Minute, "stop after this much time in total")
	fl.DurationVar(&f.timeout, "timeout", 10*time.Second, "per-batch timeout, retries included (a batch with no answer by then is a timeout)")
	fl.StringVar(&f.jsonPath, "json", "", "also write the results to this JSON file")
	fl.BoolVar(&f.yes, "yes", false, "run against a directory that is not local (production): you have read the plan it prints")
	fl.BoolVar(&f.anyNS, "any-namespace", false, "write into an existing namespace that bench write did not create (default: refuse it)")
	return cmd
}

// benchConfig turns the flags into the engine's plan.
func benchConfig(f benchWriteFlags) (benchwrite.Config, error) {
	cfg := benchwrite.Config{
		Mode: benchwrite.Open, Step: f.step, Batch: f.batch, Concurrency: f.concurrency, SyncPct: f.syncPct,
		MaxErrorPct: f.maxErrorPct, MaxP99: f.maxP99, MaxRows: f.maxRows, MaxDuration: f.maxDuration,
		BatchTimeout: f.timeout,
	}

	if f.closedLoop {
		cfg.Mode = benchwrite.Closed
		return cfg, cfg.Validate()
	}

	rates, err := parseRates(f.rates)
	if err != nil {
		return cfg, err
	}

	cfg.Rates = rates
	return cfg, cfg.Validate()
}

// parseRates reads "100,500,1k" style lists (a k suffix is thousands).
func parseRates(s string) ([]int, error) {
	var out []int
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(strings.ToLower(part))
		if part == "" {
			continue
		}

		mult := 1
		if strings.HasSuffix(part, "k") {
			mult, part = 1000, strings.TrimSuffix(part, "k")
		}

		n, err := strconv.Atoi(part)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("--rates: %q is not a positive number of rows/s", part)
		}

		out = append(out, n*mult)
	}

	if len(out) == 0 {
		return nil, errors.New("--rates: give at least one rate")
	}

	return out, nil
}

// isLocalTarget reports whether the run stays on this machine or a kind
// rig: the directory URL names localhost, a loopback address or a
// *.localhost host, AND no ingress address sends those names elsewhere
// (--ingress dials every *.<domain> host through one address).
func isLocalTarget(directory, ingress string) bool {
	if !isLocalDirectory(directory) {
		return false
	}

	if ingress == "" {
		return true
	}

	host, _, err := net.SplitHostPort(ingress)
	if err != nil {
		host = ingress
	}

	return isLocalHost(host)
}

// isLocalDirectory reports whether a directory URL names this machine.
func isLocalDirectory(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return false
	}

	return isLocalHost(u.Hostname())
}

// isLocalHost reports localhost, a *.localhost name, or a loopback address.
func isLocalHost(host string) bool {
	host = strings.ToLower(host)
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}

	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func runBenchWrite(cmd *cobra.Command, f benchWriteFlags) error {
	if f.namespace == "" || strings.HasPrefix(f.namespace, "-") {
		return errors.New("--namespace (-n) is required: the namespace to write into")
	}

	if f.rowBytes <= 0 || f.timeout <= 0 {
		return errors.New("--row-bytes and --timeout must be above zero")
	}

	cfg, err := benchConfig(f)
	if err != nil {
		return err
	}

	out := cmd.OutOrStdout()
	local := isLocalTarget(Conn.Directory, Conn.Ingress)
	printBenchPlan(out, cfg, f, local)
	if !local && !f.yes {
		fmt.Fprintf(cmd.ErrOrStderr(), "refused: %s is not a local directory (or --ingress sends it elsewhere). Read the plan above, then run again with --yes.\n", Conn.Directory)
		return &ExitError{Code: benchExitRefusedTarget}
	}

	c := ClientTimeout(f.timeout)
	benchwrite.Instrument(c, cfg.Concurrency)
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	nsID, created, err := ensureBenchNamespace(ctx, c, f.namespace, f.create, f.anyNS)
	if err != nil {
		return err
	}

	t, err := c.Route(ctx, nsID)
	if err != nil {
		return fmt.Errorf("route %s: %w", nsID, err)
	}

	verb := "found"
	if created {
		verb = "created"
	}

	fmt.Fprintf(out, "  namespace id  %s (%s)\n", nsID, verb)
	fmt.Fprintf(out, "  group         %s, leader %s\n\n", t.NodeID, t.ReadURL())

	writers := make([]benchwrite.Writer, cfg.Concurrency)
	for i := range writers {
		w, err := benchwrite.NewClientWriter(ctx, c, nsID, cfg.SyncPct)
		if err != nil {
			return fmt.Errorf("open a write session: %w", err)
		}

		writers[i] = w
	}

	stop, reqCtx, release := benchSignals(ctx, cmd.ErrOrStderr())
	defer release()

	runID := fmt.Sprintf("bench-%d", time.Now().Unix())
	r := &benchwrite.Runner{Config: cfg, Writers: writers, Rows: benchwrite.NewRowMaker(runID, f.rowBytes)}
	// TODO(cli/internal/progress): once PR #14 (feat/load-progress) is on
	// main, draw this line with its reporter instead of by hand.
	live := term.IsTerminal(int(os.Stderr.Fd()))
	if live {
		steps := len(cfg.Steps())
		r.Progress = func(s benchwrite.Snapshot) {
			fmt.Fprintf(os.Stderr, "\r\033[K%s", benchwrite.ProgressLine(s, steps))
		}
	}

	rep := r.Run(stop, reqCtx)
	if live {
		fmt.Fprint(os.Stderr, "\r\033[K")
	}

	benchwrite.WriteTable(out, rep.Steps)
	fmt.Fprintln(out)
	benchwrite.WriteSummary(out, rep, f.namespace+" (id "+nsID+")")
	if f.jsonPath != "" {
		if err := writeBenchJSON(f.jsonPath, benchJSON{
			Tool: "statefs bench write", RunID: runID, Context: Conn.Context, Directory: Conn.Directory,
			Namespace: f.namespace, NamespaceID: nsID, Created: created, Group: t.NodeID, Leader: t.ReadURL(),
			RowBytes: f.rowBytes, Timeout: f.timeout, Config: cfg, Result: rep,
		}); err != nil {
			return err
		}

		fmt.Fprintf(out, "results       %s\n", f.jsonPath)
	}

	return benchExit(rep)
}

// benchExit maps how the run ended to the verb's exit code.
func benchExit(rep benchwrite.Report) error {
	switch {
	case rep.StoppedBy == benchwrite.ErrInterrupted.Error():
		return &ExitError{Code: benchExitInterrupted}
	case rep.SafetyStop():
		return &ExitError{Code: benchExitSafetyStop}
	}

	return nil
}

// printBenchPlan prints what the run is about to do, before it does it.
func printBenchPlan(w io.Writer, cfg benchwrite.Config, f benchWriteFlags, local bool) {
	where := "local"
	if !local {
		where = "NOT LOCAL: needs --yes"
	}

	ctxName := Conn.Context
	if ctxName == "" {
		ctxName = "(flags only)"
	}

	ladder := "closed loop, one step"
	if cfg.Mode == benchwrite.Open {
		parts := make([]string, len(cfg.Rates))
		for i, r := range cfg.Rates {
			parts[i] = strconv.Itoa(r)
		}

		ladder = "open loop, " + strings.Join(parts, ", ") + " rows/s"
	}

	rows := cfg.PlannedRows()
	create := "must exist"
	if f.create {
		create = "created if it does not exist"
	}

	fmt.Fprintln(w, "statefs bench write")
	fmt.Fprintf(w, "  context       %s\n", ctxName)
	fmt.Fprintf(w, "  directory     %s (%s)\n", Conn.Directory, where)
	fmt.Fprintf(w, "  namespace     %s (%s; never deleted)\n", f.namespace, create)
	fmt.Fprintf(w, "  ladder        %s, %s per step\n", ladder, cfg.Step)
	fmt.Fprintf(w, "  batches       %d rows of about %d bytes, %d in flight, %d%% sync\n", cfg.Batch, f.rowBytes, cfg.Concurrency, cfg.SyncPct)
	fmt.Fprintf(w, "  stop when     failed > %g%% | p99 > %s | %d rows | %s | Ctrl-C\n", cfg.MaxErrorPct, cfg.MaxP99, cfg.MaxRows, cfg.MaxDuration)
	fmt.Fprintf(w, "  writes        at most %d rows, about %.0f MB, kept in the namespace\n", rows, float64(rows)*float64(f.rowBytes)/1e6)
}

// ensureBenchNamespace finds the namespace the caller named, by id or by
// display name, and creates it (the name becomes its display name; the
// directory mints the id) only when create is set. It answers the id and
// whether it created it.
func ensureBenchNamespace(ctx context.Context, c *client.Client, name string, create, anyNS bool) (string, bool, error) {
	meta, found, err := findBenchNamespace(ctx, c, name)
	if err != nil {
		return "", false, err
	}

	if found && !anyNS && meta.Scope["purpose"] != benchPurpose {
		return "", false, fmt.Errorf("namespace %s (id %s) was not made by bench write (its scope has no purpose=%s); pick a new name, or pass --any-namespace to write into it", name, meta.Namespace, benchPurpose)
	}

	if found {
		return meta.Namespace, false, nil
	}

	if !create {
		return "", false, fmt.Errorf("namespace %s does not exist; pass --create to create it", name)
	}

	made, err := c.CreateNamespaceWith(ctx, client.CreateNamespaceOpts{
		DisplayName: name,
		Scope:       map[string]any{"purpose": benchPurpose, "tags": []string{"bench"}},
	})
	if err != nil {
		return "", false, fmt.Errorf("create namespace %s: %w", name, err)
	}

	return made.Namespace, true, nil
}

// benchPurpose is the scope mark of a namespace bench write created.
const benchPurpose = "bench-write"

// findBenchNamespace answers the namespace whose id or display name is
// name, and whether there is one.
func findBenchNamespace(ctx context.Context, c *client.Client, name string) (client.NamespaceMeta, bool, error) {
	meta, err := c.NamespaceMetaOf(ctx, name)
	if err == nil {
		return meta, true, nil
	}

	if !client.IsNotFound(err) && !isBadRequest(err) {
		return meta, false, fmt.Errorf("look up namespace %s: %w", name, err)
	}

	metas, err := c.FindNamespacesByName(ctx, name, 100)
	if err != nil {
		return meta, false, fmt.Errorf("look up namespace %s: %w", name, err)
	}

	for _, m := range metas {
		if m.DisplayName == name {
			return m, true, nil
		}
	}

	return client.NamespaceMeta{}, false, nil
}

// isBadRequest reports a directory 400: a name that is not an id shape.
func isBadRequest(err error) bool {
	return err != nil && strings.Contains(err.Error(), "HTTP 400")
}

// benchSignals answers the run's stop context (the first Ctrl-C or
// SIGTERM: no new batch starts, in-flight ones finish) and the requests'
// context (a second one abandons in-flight batches too).
func benchSignals(parent context.Context, errw io.Writer) (stop, req context.Context, release func()) {
	stop, stopRun := context.WithCancel(parent)
	req, abandon := context.WithCancel(parent)
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	done := make(chan struct{})
	go func() {
		select {
		case <-sigs:
		case <-done:
			return
		}

		fmt.Fprintln(errw, "\nstopping: no new batches; waiting for the ones in flight (Ctrl-C again to abandon them)")
		stopRun()
		select {
		case <-sigs:
			abandon()
		case <-done:
		}
	}()

	return stop, req, func() {
		signal.Stop(sigs)
		close(done)
		stopRun()
		abandon()
	}
}

// benchJSON is the --json results file.
type benchJSON struct {
	Tool        string            `json:"tool"`
	RunID       string            `json:"run_id"` // stamped on every row as "run"
	Context     string            `json:"context,omitempty"`
	Directory   string            `json:"directory"`
	Namespace   string            `json:"namespace"` // as the caller named it: an id or a display name
	NamespaceID string            `json:"namespace_id"`
	Created     bool              `json:"namespace_created"`
	Group       string            `json:"group"`
	Leader      string            `json:"leader"`
	RowBytes    int               `json:"row_bytes"`
	Timeout     time.Duration     `json:"timeout_ns"`
	Config      benchwrite.Config `json:"config"`
	Result      benchwrite.Report `json:"result"`
}

func writeBenchJSON(path string, v benchJSON) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}

	if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}

	return nil
}
