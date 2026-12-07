// The namespace trash, client side (the directory's cluster/pkg/api/trash.go).
//
// A delete moves a namespace to the trash: writes are refused, the
// namespace is hidden from every listing, and its owner or a tenant admin
// can restore it until its purge date. After that date the directory
// purges it. A directory with no trash store (the in-memory development
// directory) removes the namespace at once instead.
//
//	DeleteNamespaceResult  DELETE /api/v1/cluster/namespaces/{ns}
//	Trash                  GET    /api/v1/cluster/namespaces?deleted=true
//	RestoreNamespace       POST   /api/v1/cluster/namespaces/{ns}/restore
//
// Purge now (an admin's irreversible removal of a namespace already in
// the trash) is not in the SDK; the sweep purges on the purge date.
package client

import (
	"context"
	"net/http"
	"net/url"
	"time"
)

// NamespaceDeletion is the directory's answer to a delete.
//
// With a trash store, Trashed is true and DeletedAt, PurgeAfter and
// DaysLeft say how long a restore stays possible. Already is true when
// the namespace was in the trash before this call (the dates are the
// original ones).
//
// Without a trash store, Trashed is false: the namespace was removed at
// once. Complete is false when some members still owe the delete
// (Pending names them; they apply it when they return).
type NamespaceDeletion struct {
	Namespace  string            `json:"namespace"`
	Trashed    bool              `json:"-"`
	DeletedAt  time.Time         `json:"deleted_at"`
	PurgeAfter time.Time         `json:"purge_after"`
	DaysLeft   int               `json:"days_left"`
	Already    bool              `json:"already"`
	Complete   bool              `json:"complete"`
	Pending    []string          `json:"pending,omitempty"`
	Members    map[string]string `json:"members"`

	// Deleted is the namespace named by an immediate removal (no trash).
	Deleted string `json:"deleted"`
}

// TrashedNamespace is one namespace in the trash.
type TrashedNamespace struct {
	Namespace             string    `json:"namespace"`
	DisplayName           string    `json:"display_name"`
	DeletedAt             time.Time `json:"deleted_at"`
	DeletedBy             *string   `json:"deleted_by"`
	PurgeAfter            time.Time `json:"purge_after"`
	DaysLeft              int       `json:"days_left"`
	OwnerMembershipID     *string   `json:"owner_membership_id"`
	CreatedByMembershipID *string   `json:"created_by_membership_id"`
	PurgeStarted          bool      `json:"purge_started"`
}

// NamespaceRestore is the directory's answer to a restore. Cordoned is
// the write freeze the namespace had before its delete, now back in
// force.
type NamespaceRestore struct {
	Namespace string            `json:"namespace"`
	Restored  bool              `json:"restored"`
	Cordoned  bool              `json:"cordoned"`
	Members   map[string]string `json:"members"`
}

// DeleteNamespaceResult deletes a namespace and answers the directory's
// full answer. Who may delete: the operator, the namespace's owner
// (capability own), a tenant admin (capability manage), or the owner's
// sponsor. Anyone else is refused (403, or 404 outside the tenant).
//
// The client's cached route and tickets for the namespace are dropped,
// so a stale handle cannot reach the old leader after the delete.
func (c *Client) DeleteNamespaceResult(ctx context.Context, namespace string) (NamespaceDeletion, error) {
	var out NamespaceDeletion
	err := c.doJSON(ctx, http.MethodDelete, "/api/v1/cluster/namespaces/"+url.PathEscape(namespace), nil, &out)
	c.dropRoute(namespace)
	c.dropTicket(namespace)
	if err != nil {
		return NamespaceDeletion{}, err
	}

	if out.Namespace == "" {
		out.Namespace = out.Deleted
	}

	out.Trashed = !out.PurgeAfter.IsZero()
	return out, nil
}

// Trash lists the namespaces in the trash that the caller may see,
// soonest purge first: a tenant admin sees the tenant's whole trash, any
// other seat what it owns or sponsors. The operator names the tenant
// (?tenant=, which statefs-admin adds).
func (c *Client) Trash(ctx context.Context) ([]TrashedNamespace, error) {
	var out struct {
		Namespaces []TrashedNamespace `json:"namespaces"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/cluster/namespaces?deleted=true", nil, &out); err != nil {
		return nil, err
	}

	return out.Namespaces, nil
}

// RestoreNamespace takes a namespace out of the trash, before its purge
// date. Who may restore is who may delete. A namespace the caller may not
// see in the trash, or one that is not there, answers 404; one whose
// purge date has passed answers 410.
func (c *Client) RestoreNamespace(ctx context.Context, namespace string) (NamespaceRestore, error) {
	var out NamespaceRestore
	err := c.doJSON(ctx, http.MethodPost, "/api/v1/cluster/namespaces/"+url.PathEscape(namespace)+"/restore", nil, &out)
	if err != nil {
		return NamespaceRestore{}, err
	}

	return out, nil
}
