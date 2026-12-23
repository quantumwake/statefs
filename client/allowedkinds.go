// Allowed kinds (RFC-0035): a namespace can limit which values of a row's
// "kind" field an account writes. The directory puts the account's list in
// its ticket, and the member refuses a row whose kind is not in the list.
package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"

	"github.com/quantumwake/statefs/pkg/ticket"
)

// AllowedKinds is the rules of one namespace: the kinds that each account
// with write may write, and the kinds that need a grant. Two empty lists
// mean that no row is accepted.
type AllowedKinds struct {
	Everyone []string `json:"everyone"`
	ByGrant  []string `json:"by_grant"`
}

// WriteKinds answers the kinds that this account may write in namespace,
// from the answer of its write ticket (GET /auth/ticket). limited false
// means that there are no rules. limited true with no kinds means that the
// account may write no row.
//
// It uses the cached ticket when there is one, so the answer is as old as
// that ticket. A client that sends no ticket (no credential, or a directory
// that mints none) gets limited false. An account that cannot write gets
// the directory's refusal.
func (c *Client) WriteKinds(ctx context.Context, namespace string) (kinds []string, limited bool, err error) {
	if !c.hasCustomerCredential() || c.Directory == "" {
		return nil, false, nil
	}

	t, err := c.liveTicket(ctx, namespace, ticket.VerbWrite, true)
	if err != nil || t.kinds == nil {
		return nil, false, err
	}

	return slices.Clone(t.kinds), true, nil
}

// AllowedKinds answers the rules of namespace from its identity record
// (GET /api/v1/cluster/namespaces/{ns}). nil means that there are no rules.
func (c *Client) AllowedKinds(ctx context.Context, namespace string) (*AllowedKinds, error) {
	var out NamespaceMeta
	if err := c.getJSON(ctx, c.Directory+allowedKindsRecordPath(namespace), &out); err != nil {
		return nil, err
	}

	return out.AllowedKinds, nil
}

// ErrKindListMissing is SetAllowedKinds's own refusal of a nil list. The
// directory refuses a missing list too, because it is more likely a
// mistake than a wish to refuse rows; give []string{} for an empty list.
var ErrKindListMissing = errors.New("client: allowed kinds need both lists (everyone and by_grant); give []string{} for an empty one")

// SetAllowedKinds replaces the rules of namespace
// (PUT /api/v1/cluster/namespaces/{ns}/allowed-kinds). Both lists are
// required: give []string{} for an empty one. A nil list is refused here
// with ErrKindListMissing, and nothing is sent. Only a tenant admin or the
// operator may set rules; the owner of the namespace may not.
func (c *Client) SetAllowedKinds(ctx context.Context, namespace string, rules AllowedKinds) error {
	if rules.Everyone == nil || rules.ByGrant == nil {
		return ErrKindListMissing
	}

	return c.doJSON(ctx, http.MethodPut, allowedKindsRecordPath(namespace)+"/allowed-kinds", rules, nil)
}

// ClearAllowedKinds removes the rules of namespace, so it accepts all rows
// again (DELETE /api/v1/cluster/namespaces/{ns}/allowed-kinds). It is not
// an error when there are none.
func (c *Client) ClearAllowedKinds(ctx context.Context, namespace string) error {
	return c.doJSON(ctx, http.MethodDelete, allowedKindsRecordPath(namespace)+"/allowed-kinds", nil, nil)
}

// kindsField is a list of kinds as a request sends it: never null. The
// directory reads a null as no field, which keeps the kinds of a grant,
// and a caller who gives a list means to set them.
func kindsField(kinds []string) []string {
	if kinds == nil {
		return []string{}
	}

	return kinds
}

func allowedKindsRecordPath(namespace string) string {
	return "/api/v1/cluster/namespaces/" + url.PathEscape(namespace)
}

// kindNotAllowedCode is the member's code for a refused row.
const kindNotAllowedCode = "kind_not_allowed"

// KindNotAllowedError is the member's 403 with code "kind_not_allowed": a
// row of an append has a kind that the ticket does not allow. Nothing of
// the append was stored.
type KindNotAllowedError struct {
	Err  error  // the "HTTP 403: ..." text every refusal in this package carries
	Row  int    // the position of the refused row in the append, from 0
	Kind string // its kind as the member sent it; "" when the row has none
}

func (e *KindNotAllowedError) Error() string { return e.Err.Error() }
func (e *KindNotAllowedError) Unwrap() error { return e.Err }

// IsKindNotAllowed reports whether err is a *KindNotAllowedError. Use
// errors.As to read the row and the kind.
func IsKindNotAllowed(err error) bool {
	var refused *KindNotAllowedError
	return errors.As(err, &refused)
}

// wrapIfKindNotAllowed answers err unchanged unless status is 403 and body
// carries the code, in which case it wraps err as a *KindNotAllowedError.
func wrapIfKindNotAllowed(err error, status int, body []byte) error {
	if status != http.StatusForbidden || parseCapCode(body) != kindNotAllowedCode {
		return err
	}

	var refused struct {
		Row  int    `json:"row"`
		Kind string `json:"kind"`
	}
	_ = json.Unmarshal(body, &refused) // the body parsed for its code

	return &KindNotAllowedError{Err: err, Row: refused.Row, Kind: refused.Kind}
}
