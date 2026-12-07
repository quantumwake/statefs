// Filter is the optional index narrowing a query request carries
// (RFC-0018 §4): the request names the filter it wants (a SQL parser that
// derives one from WHERE is a later addition), the service resolves it to
// positions on the namespace's member, and prunes/joins the bound `rows`
// view to exactly those positions.
package query

import (
	"context"
	"fmt"

	"github.com/quantumwake/statefs/client"
)

// Filter narrows a query to the rows one index names. Exactly one shape
// applies: a point lookup (Key), a range (Low and/or High — either bound
// may be absent), or a vector search (Vector, K, Model).
type Filter struct {
	Index string `json:"index"`

	// Lookup.
	Key any `json:"key,omitempty"`

	// Range — either bound may be nil (open).
	Low  any `json:"low,omitempty"`
	High any `json:"high,omitempty"`

	// Vector search.
	Vector []float32 `json:"vector,omitempty"`
	K      int       `json:"k,omitempty"`
	Model  string    `json:"model,omitempty"`
}

// filterShape names which of the three forms a filter fills in.
type filterShape int

const (
	shapeNone filterShape = iota
	shapeLookup
	shapeRange
	shapeVector
	shapeAmbiguous // more than one form filled in
)

// shape answers the one form this filter fills in — none when it fills in
// none, ambiguous when it fills in more than one. validate and resolve
// both read it, so the form that is CHECKED is always the form that RUNS:
// a filter carrying both a key and a vector cannot be refused as
// ambiguous and then resolved as a lookup.
func (f *Filter) shape() filterShape {
	filled := make([]filterShape, 0, 3)
	if f.Key != nil {
		filled = append(filled, shapeLookup)
	}

	if f.Low != nil || f.High != nil {
		filled = append(filled, shapeRange)
	}

	if len(f.Vector) > 0 || f.K != 0 || f.Model != "" {
		filled = append(filled, shapeVector)
	}

	switch len(filled) {
	case 0:
		return shapeNone
	case 1:
		return filled[0]
	default:
		return shapeAmbiguous
	}
}

// validate rejects a malformed filter BEFORE any network call: it must
// name an index and fill in exactly one of the three shapes, with every
// field that shape requires. The refusal is the request's own fault, so
// the caller answers it 400 with this reason.
func (f *Filter) validate() error {
	if f.Index == "" {
		return fmt.Errorf("filter: index is required")
	}

	switch f.shape() {
	case shapeLookup, shapeRange:
		return nil
	case shapeVector:
		return f.validateVector()
	default:
		return fmt.Errorf("filter: name exactly one of key, low/high, or vector+k+model")
	}
}

// validateVector checks the three fields a vector search needs together.
// Any one of them present is what makes the filter a vector search, so
// the other two missing is a malformed request, not another shape.
func (f *Filter) validateVector() error {
	if len(f.Vector) == 0 {
		return fmt.Errorf("filter: vector is required for a vector search")
	}

	if f.K <= 0 {
		return fmt.Errorf("filter: k must be positive for a vector search")
	}

	if f.Model == "" {
		return fmt.Errorf("filter: model is required for a vector search")
	}

	return nil
}

// resolve turns a validated filter into the positions it names, calling
// the member the namespace routes to through sdk — which must ALREADY be
// acting as the caller (its bearer carries the caller's read ticket,
// RFC-0011), so a filter can never read postings the caller could not
// read for itself.
//
// Range's low/high pass through as-is: the SDK reads a nil bound as open,
// which is exactly this filter's "either bound optional" shape.
func (f *Filter) resolve(ctx context.Context, sdk *client.Client, namespace string) ([]int64, error) {
	switch f.shape() {
	case shapeLookup:
		positions, err := sdk.Lookup(ctx, namespace, f.Index, f.Key)
		if err != nil {
			return nil, fmt.Errorf("lookup on %s: %w", f.Index, err)
		}

		return positions, nil
	case shapeRange:
		positions, err := sdk.Range(ctx, namespace, f.Index, f.Low, f.High)
		if err != nil {
			return nil, fmt.Errorf("range on %s: %w", f.Index, err)
		}

		return positions, nil
	case shapeVector:
		return f.resolveVector(ctx, sdk, namespace)
	default:
		// Unreachable through the HTTP path (validate runs first); a
		// refusal rather than a wrong shape if a caller ever skips it.
		return nil, fmt.Errorf("filter on %s: no single shape to resolve", f.Index)
	}
}

// resolveVector asks the member's vector index for its k nearest hits and
// keeps only their positions — the score is the index's own ranking and
// has no place in the row-grain join, which is a set membership test.
func (f *Filter) resolveVector(ctx context.Context, sdk *client.Client, namespace string) ([]int64, error) {
	hits, err := sdk.Search(ctx, namespace, f.Index, f.Model, f.Vector, f.K, nil)
	if err != nil {
		return nil, fmt.Errorf("search on %s: %w", f.Index, err)
	}

	positions := make([]int64, len(hits))
	for i, hit := range hits {
		positions[i] = hit.Position
	}

	return positions, nil
}
