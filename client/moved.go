// moved.go: a namespace that moved to another node group (RFC-0036). A ticket
// names the group that owns the namespace, and a member of another group
// answers 421 with the code wrong_group. Nothing was read or stored there, so
// it is safe to ask the directory again and to send the request once more.
package client

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"

	"github.com/quantumwake/statefs/pkg/ticket"
)

// forgetOwner drops what this client remembers about who serves a namespace:
// the route, and the tickets, which name the old group.
func (c *Client) forgetOwner(namespace string) {
	c.dropRoute(namespace)
	c.dropTicket(namespace)
}

// movedURL answers the same request at the group that owns the namespace now.
// ok is false when the answer is not "wrong_group", or when the directory
// gives no other address; the caller then reports the refusal, so the body of
// resp can still be read.
func (c *Client) movedURL(ctx context.Context, resp *http.Response, requestURL, namespace string) (next string, ok bool) {
	if resp.StatusCode != http.StatusMisdirectedRequest {
		return "", false
	}

	raw, _ := readRefusalBody(resp.Body)
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	if parseCapCode(raw) != ticket.CodeWrongGroup {
		return "", false
	}

	c.forgetOwner(namespace)
	path := strings.Index(requestURL, "/api/v1/")
	if path < 0 || c.Directory == "" {
		return "", false
	}

	t, err := c.Route(ctx, namespace)
	if err != nil {
		return "", false
	}

	owner := c.leaderURL(t)
	if owner == "" {
		return "", false
	}

	return strings.TrimRight(owner, "/") + requestURL[path:], true
}
