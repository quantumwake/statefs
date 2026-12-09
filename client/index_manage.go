// Index management one index at a time, through the directory
// (cluster/pkg/api/indexmanage.go): the detail of every declared index
// with each member's state and progress, add, drop, rebuild, and the
// namespace's columns. Every call needs the namespace lifecycle
// permission the wholesale SetIndexes needs (the owner, or a tenant
// admin), except the two reads, which need only read access to the
// namespace's record.
package client

import (
	"context"
	"net/http"
	"net/url"
)

// IndexDetail is GET /api/v1/cluster/namespaces/{ns}/indexes: every
// declared index and each group member's report for it. Head is the
// namespace's row count as the directory last recorded it; nil when it is
// not known.
type IndexDetail struct {
	Namespace string           `json:"namespace"`
	NodeID    string           `json:"node_id"`
	Head      *int64           `json:"head,omitempty"`
	Indexes   []IndexDetailRow `json:"indexes"`
}

// IndexDetailRow is one declared index and every member's report for it.
type IndexDetailRow struct {
	IndexDefinition
	Members []IndexMemberState `json:"members"`
}

// IndexMemberState is one member's report for one index. State is the
// member's own word ("ready" or "building") or "unreported" with Reason
// saying why. BuiltThrough is the last position indexed (positions start
// at 0); Behind is how many rows of the head it has not indexed yet. Both
// are nil when the member reported nothing.
type IndexMemberState struct {
	InstanceID   string `json:"instance_id"`
	Role         string `json:"role"`
	Status       string `json:"status"`
	State        string `json:"state"`
	Reason       string `json:"reason,omitempty"`
	BuiltThrough *int64 `json:"built_through,omitempty"`
	Behind       *int64 `json:"behind,omitempty"`
	Error        string `json:"error,omitempty"`
}

// Column is one column of a namespace as a member read it.
type Column struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// Columns is GET /api/v1/cluster/namespaces/{ns}/columns. Source is
// "block" (the newest sealed block's schema), "sample" (the newest rows;
// nothing has sealed yet) or "none" (no rows).
type Columns struct {
	Namespace string   `json:"namespace"`
	Source    string   `json:"source"`
	Columns   []Column `json:"columns"`
}

func indexesPath(namespace string) string {
	return "/api/v1/cluster/namespaces/" + url.PathEscape(namespace) + "/indexes"
}

// IndexDetail answers every declared index of namespace with each member's
// state and progress.
func (c *Client) IndexDetail(ctx context.Context, namespace string) (IndexDetail, error) {
	var out IndexDetail
	err := c.doJSON(ctx, http.MethodGet, indexesPath(namespace), nil, &out)
	return out, err
}

// AddIndex declares one more index on namespace. Members build it over the
// rows the namespace already holds; a large namespace builds in the
// background, and IndexDetail shows the progress.
func (c *Client) AddIndex(ctx context.Context, namespace string, definition IndexDefinition) error {
	return c.doJSON(ctx, http.MethodPost, indexesPath(namespace), definition, nil)
}

// DropIndex removes one index from namespace's declaration. The members
// delete its postings and files.
func (c *Client) DropIndex(ctx context.Context, namespace, name string) error {
	return c.doJSON(ctx, http.MethodDelete, indexesPath(namespace)+"/"+url.PathEscape(name), nil, nil)
}

// RebuildIndex makes every member drop one index and build it again from
// the first row.
func (c *Client) RebuildIndex(ctx context.Context, namespace, name string) error {
	return c.doJSON(ctx, http.MethodPost, indexesPath(namespace)+"/"+url.PathEscape(name)+"/rebuild", nil, nil)
}

// NamespaceColumns answers namespace's columns as a live member reads them.
func (c *Client) NamespaceColumns(ctx context.Context, namespace string) (Columns, error) {
	var out Columns
	err := c.doJSON(ctx, http.MethodGet, "/api/v1/cluster/namespaces/"+url.PathEscape(namespace)+"/columns", nil, &out)
	return out, err
}
