// Package directory is the node's typed client for the cluster directory
// API — the control-plane half of every conversation a member has with the
// referee: announce the group, announce itself, heartbeat (and read the
// D4-12 lease receipt in the ack), read the group view, fetch a term's
// fork record for the rejoin gate, and request a manual promotion
// (switchover step 3).
//
// The client is deliberately dumb: it translates HTTP into the cluster
// vocabulary and typed errors, and NOTHING else. Retry cadence, lease
// bookkeeping, seq counters, and role reactions belong to the node's
// conductor — a transport client that secretly retries would blur the
// very timing the lease measures.
//
// Depends on the cluster module's domain types only (no engine, no
// replication, no postgres).
package directory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/quantumwake/statefs/pkg/clustercred"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// Sentinel errors — the directory's answers a conductor must react to by
// NAME, not by status-code archaeology.
var (
	// ErrMustReregister: the directory does not know this instance, or knows
	// it as DEAD. Heartbeats cannot revive the DEAD (their role may have
	// changed while gone); re-register, then resume heartbeating.
	ErrMustReregister = errors.New("directory: unknown or dead instance — re-register")

	// ErrPromotionRefused: the promote CAS rejected the candidate (not a
	// live ACTIVE replica, or lost a race). A failed switchover degrades to
	// "nothing happened" — reopen the door.
	ErrPromotionRefused = errors.New("directory: promotion refused")

	// ErrNotFound: the requested record does not exist (e.g. no ledger row
	// at that term).
	ErrNotFound = errors.New("directory: not found")
)

// GroupView is the directory's picture of one replication group — the
// route/{id} superset a member actually needs: the term (fencing token)
// and every instance with role/status/marks.
type GroupView struct {
	NodeID    string             `json:"node_id"`
	Term      int64              `json:"term"`
	Instances []cluster.Instance `json:"instances"`
}

// Primary returns the group's current live PRIMARY, if any (DEAD excluded —
// the same rule the directory's own router applies).
func (v GroupView) Primary() (cluster.Instance, bool) {
	for _, in := range v.Instances {
		if in.Role == cluster.RolePrimary && in.Status != cluster.InstanceDead {
			return in, true
		}
	}

	return cluster.Instance{}, false
}

// Client talks to one directory service. Safe for concurrent use.
type Client struct {
	base string // .../api/v1/cluster
	cred clustercred.Credential
	hc   *http.Client
}

// New builds a client for one directory service.
//
//	baseURL the directory's address, with or without the /api/v1/cluster
//	        suffix (it is appended when missing).
//	token   the X-Cluster-Token for control endpoints; empty = open
//	        deployment (dev mode).
//	hc      may be nil — a 10s-timeout client is used (heartbeat cadence
//	        and lease TTLs are far coarser than that).
func New(
	baseURL, token string,
	// --
	hc *http.Client) *Client {
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}

	base := strings.TrimRight(baseURL, "/")
	if !strings.HasSuffix(base, "/api/v1/cluster") {
		base += "/api/v1/cluster"
	}

	return &Client{base: base, cred: clustercred.NewStatic(token), hc: hc}
}

// RegisterGroup upserts the replication group (the node_id row terms hang
// off). Idempotent; call before the first RegisterInstance.
func (c *Client) RegisterGroup(ctx context.Context, nodeID, baseURL string) error {
	return c.do(ctx, http.MethodPost, "/register",
		map[string]string{"node_id": nodeID, "base_url": baseURL}, nil)
}

// HeartbeatGroup refreshes the GROUP row's liveness in the legacy node
// registry (the console lists groups from it). The node has its leader
// call this: a group is "alive" exactly when it has a live leader.
func (c *Client) HeartbeatGroup(ctx context.Context, nodeID string) error {
	return c.do(ctx, http.MethodPost, "/heartbeat", map[string]string{"node_id": nodeID}, nil)
}

// RegisterInstance announces (or re-announces) this member. Registration is
// ALSO the rejoin entry point and the heartbeat-seq epoch boundary: a DEAD
// instance must pass through here before heartbeats count again.
func (c *Client) RegisterInstance(ctx context.Context, in cluster.Instance) error {
	return c.do(ctx, http.MethodPost, "/instances/register", in, nil)
}

// Heartbeat reports liveness + marks and returns the D4-12 lease receipt.
// The conductor owns seq/sent_at stamping and lease renewal; this method
// only maps the answers:
//
//	200 -> ack {role, term}
//	409 -> cluster.ErrStaleHeartbeat (drop the report — NEVER retry it)
//	404 -> ErrMustReregister
func (c *Client) Heartbeat(ctx context.Context, instanceID string, hb cluster.Heartbeat) (cluster.HeartbeatAck, error) {
	var ack cluster.HeartbeatAck
	err := c.do(ctx, http.MethodPost, "/instances/"+instanceID+"/heartbeat", hb, &ack)
	return ack, err
}

// Group returns the group view: term + all instances.
func (c *Client) Group(ctx context.Context, nodeID string) (GroupView, error) {
	var v GroupView
	err := c.do(ctx, http.MethodGet, "/groups/"+nodeID+"/instances", nil, &v)
	return v, err
}

// GroupSettings fetches this group's settings pull (RFC-0018 §10.9.3):
// the group's settings_version, read before the rows by the directory,
// and one entry per namespace pinned to the group — cordon, durability
// floor, and index declaration. A 404 (an older directory with no
// settings route, S8) maps to ErrNotFound by statusErr's existing
// non-heartbeat-path rule, so a member can recognise it and stop
// re-pulling every heartbeat.
//
//	nodeID the group whose settings are being pulled.
func (c *Client) GroupSettings(ctx context.Context, nodeID string) (cluster.GroupSettings, error) {
	var settings cluster.GroupSettings
	err := c.do(ctx, http.MethodGet, "/groups/"+nodeID+"/settings", nil, &settings)
	return settings, err
}

// Promote requests a manual promotion (D4-11 switchover, step 3: the
// directory CAS — drain FIRST). forkPositions are the TRUE per-namespace
// heads the leader verified at drain completion — recorded in the ledger
// so rejoin gates compare against reality, not stale heartbeat marks.
// Returns the new term.
func (c *Client) Promote(ctx context.Context, nodeID, candidateID, reason string, forkPositions map[string]cluster.Marks) (int64, error) {
	var out struct {
		Term int64 `json:"term"`
	}

	// drained: true — the caller IS the leader and has already drained;
	// the directory must run the CAS directly, not call the leader back.
	body := map[string]any{
		"instance_id": candidateID, "reason": reason,
		"drained": true, "fork_positions": forkPositions,
	}
	if err := c.do(ctx, http.MethodPost, "/groups/"+nodeID+"/promote", body, &out); err != nil {
		return 0, err
	}

	return out.Term, nil
}

// TermRecord fetches the ledger's promotion event for one term — the fork
// point for the transition INTO that term. A rejoiner deposed out of term T
// reconciles against TermRecord(group, T+1)'s positions (S7).
func (c *Client) TermRecord(ctx context.Context, nodeID string, term int64) (cluster.TermRecord, error) {
	var rec cluster.TermRecord
	err := c.do(ctx, http.MethodGet, "/groups/"+nodeID+"/terms/"+strconv.FormatInt(term, 10), nil, &rec)
	return rec, err
}

// do runs one request: JSON in, JSON out, typed errors by status.
func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("directory: marshal %s: %w", path, err)
		}

		body = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return fmt.Errorf("directory: build %s: %w", path, err)
	}

	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	c.cred.Attach(req)

	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("directory: %s %s: %w", method, path, err)
	}

	defer resp.Body.Close()

	if err := statusErr(resp, path); err != nil {
		return err
	}

	if out == nil {
		return nil
	}

	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("directory: decode %s: %w", path, err)
	}

	return nil
}

// statusErr maps non-2xx answers to the typed sentinels the conductor
// switches on. The response body (the server's error message) is folded in
// for logs; the sentinel stays errors.Is-able.
func statusErr(resp *http.Response, path string) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}

	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))

	var base error
	switch resp.StatusCode {
	case http.StatusConflict:
		if strings.Contains(path, "/promote") {
			base = ErrPromotionRefused
		} else {
			base = cluster.ErrStaleHeartbeat
		}
	case http.StatusNotFound:
		if strings.Contains(path, "/heartbeat") {
			base = ErrMustReregister
		} else {
			base = ErrNotFound
		}
	default:
		return fmt.Errorf("directory: %s: HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(msg)))
	}

	return fmt.Errorf("%w (%s)", base, strings.TrimSpace(string(msg)))
}
