// transfermembers.go — the HTTP adapter of cluster.TransferMembers: the
// directory's calls to the member admin routes of a transfer (RFC-0036 step
// 2: prepare, import, release; and the cordon push). It uses the cluster
// credential, as the cordon and durability fan-outs do.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/pkg/clustercred"
)

// Timeouts per call. Import must wait out the member's own 10 minute bound
// (node/cmd/statefs-member/transfer_routes.go transferImportTimeout), so the
// directory's is above it: a timeout here would cut a copy that is fine.
const (
	transferPrepareTimeout = 2 * time.Minute
	transferImportTimeout  = 12 * time.Minute
	transferReleaseTimeout = 30 * time.Second
)

type httpTransferMembers struct {
	cred   clustercred.Credential
	client *http.Client
}

// NewHTTPTransferMembers calls members over their control URL.
func NewHTTPTransferMembers(cred clustercred.Credential) cluster.TransferMembers {
	return &httpTransferMembers{cred: cred, client: http.DefaultClient}
}

// call posts body to the member admin route and decodes a 200 answer into
// out. Any other status is a *cluster.MemberStatusError.
func (h *httpTransferMembers) call(ctx context.Context, timeout time.Duration, m cluster.Instance, verb, ns string, body, out any) error {
	if m.ControlURL == "" {
		return fmt.Errorf("member %s has no control url", m.ID)
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, memberAdminURL(m.ControlURL, verb, ns), bytes.NewReader(b))
	if err != nil {
		return err
	}

	req.Header.Set("Content-Type", "application/json")
	h.cred.Attach(req)
	resp, err := h.client.Do(req)
	if err != nil {
		return err
	}

	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		return &cluster.MemberStatusError{Status: resp.StatusCode, Message: e.Error}
	}

	if out == nil {
		return nil
	}

	return json.Unmarshal(raw, out)
}

func (h *httpTransferMembers) Prepare(ctx context.Context, m cluster.Instance, ns, kind string) (cluster.TransferPrepared, error) {
	var out cluster.TransferPrepared
	err := h.call(ctx, transferPrepareTimeout, m, "transfer/prepare", ns, map[string]string{"kind": kind}, &out)
	return out, err
}

func (h *httpTransferMembers) Import(ctx context.Context, m cluster.Instance, ns, source string, head int64) (cluster.TransferImported, error) {
	var out cluster.TransferImported
	err := h.call(ctx, transferImportTimeout, m, "transfer/import", ns, map[string]any{"source": source, "head": head}, &out)
	return out, err
}

func (h *httpTransferMembers) Release(ctx context.Context, m cluster.Instance, ns string) error {
	return h.call(ctx, transferReleaseTimeout, m, "transfer/release", ns, map[string]string{}, nil)
}

func (h *httpTransferMembers) Cordon(ctx context.Context, m cluster.Instance, ns string, cordoned bool) error {
	return h.call(ctx, transferReleaseTimeout, m, "cordon", ns, map[string]bool{"cordoned": cordoned}, nil)
}
