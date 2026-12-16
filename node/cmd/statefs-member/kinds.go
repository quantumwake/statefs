package main

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/quantumwake/statefs/pkg/ticket"
	"github.com/quantumwake/statefs/pkg/types"
)

// The allowed kinds (RFC-0035). The directory puts the kinds that an
// account may write in its ticket, and the member compares each row with
// that list. The member keeps no rules of its own. A ticket with no list
// has no limit, and so does a member with tickets off.

// fieldKind is the field that says what a row is.
const fieldKind = "kind"

// maxKindInAnswer limits how much of a refused kind the answer repeats. A
// client can send a kind of any size, and no allowed kind is longer.
const maxKindInAnswer = 64

// kindRefusal is the first row of an append that the ticket does not allow.
type kindRefusal struct {
	Row    int
	Kind   string // "" when the row has no readable kind
	Reason string
}

// refuseKinds answers the first row that the ticket does not allow, or nil.
func refuseKinds(records []types.Record, p ticket.Payload) *kindRefusal {
	if p.Kinds == nil {
		return nil
	}

	for i, rec := range records {
		kind, reason := kindOf(rec)
		if reason != "" {
			return &kindRefusal{Row: i, Reason: reason}
		}

		if !p.AllowsKind(kind) {
			kind = cutKind(kind)
			return &kindRefusal{Row: i, Kind: kind, Reason: fmt.Sprintf("the kind %q is not allowed for this account", kind)}
		}
	}

	return nil
}

// kindOf reads the kind of a row. A reason means that the member cannot
// say what the row is, so the row is refused.
//
// A second field such as "Kind" is refused too. Many readers match field
// names without letter case (Go's JSON decoder, SQL engines). Such a
// reader could take "Kind": "post.decision" for the kind of a row that
// passed this check with "kind": "post.comment".
func kindOf(rec types.Record) (kind, reason string) {
	for name := range rec {
		if name != fieldKind && strings.EqualFold(name, fieldKind) {
			return "", "a field has the name \"kind\" in another letter case"
		}
	}

	value, ok := rec[fieldKind]
	if !ok {
		return "", "the row has no kind"
	}

	kind, ok = value.(string)
	if !ok {
		return "", "the kind is not a string"
	}

	return kind, ""
}

// cutKind shortens a kind for the answer, at a character boundary.
func cutKind(kind string) string {
	if len(kind) <= maxKindInAnswer {
		return kind
	}

	return strings.ToValidUTF8(kind[:maxKindInAnswer], "") + "..."
}

// writeKindRefusal answers 403 kind_not_allowed with the position of the
// row and its kind. The code is what a client branches on.
// It is the first field (the encoder sorts the keys), because a client can
// cut a long error body: statefs/client keeps 256 bytes.
func writeKindRefusal(w http.ResponseWriter, refusal *kindRefusal) {
	writeJSON(w, http.StatusForbidden, map[string]any{
		"error": fmt.Sprintf("record %d: %s; nothing was stored", refusal.Row, refusal.Reason),
		"code":  "kind_not_allowed",
		"row":   refusal.Row,
		"kind":  refusal.Kind,
	})
}
