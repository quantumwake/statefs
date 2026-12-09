package verbs

import (
	"bytes"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
)

// htmlGuard is the transport under every client the CLI builds
// (ClientTimeout). The statefs API answers JSON, an event stream or file
// bytes, never an HTML page. An HTML page means something else answered:
// a web console at the URL a context names, or an ingress or proxy error
// page (404, 413, 502). Every error path in the client SDK quotes the
// response body, so before this guard such a page reached the terminal
// as raw markup.
//
// The guard keeps the status and replaces the page with one plain line:
// the page title, the host and path, and a hint. A call site still
// prints its own "HTTP <status>: <body>" error, and the retry logic
// still sees the real status (an ingress 503 while a member restarts is
// still retried). A 2xx HTML page cannot be a statefs answer, so it
// becomes an error at once, not a JSON decode error about '<'.
type htmlGuard struct {
	next http.RoundTripper
}

// htmlSniffBytes is how much of an untyped error body is read to look
// for an HTML page; htmlTitleBytes is how much is read to find its title.
const (
	htmlSniffBytes = 512
	htmlTitleBytes = 8 << 10
)

func (g htmlGuard) RoundTrip(req *http.Request) (*http.Response, error) {
	next := g.next
	if next == nil {
		next = http.DefaultTransport
	}

	resp, err := next.RoundTrip(req)
	if err != nil {
		return resp, err
	}

	if !isHTMLResponse(resp) {
		return resp, nil
	}

	title := pageTitle(io.LimitReader(resp.Body, htmlTitleBytes))
	resp.Body.Close()
	msg := htmlRefusal(resp.StatusCode, req.URL, title)
	if resp.StatusCode < 300 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, msg)
	}

	resp.Body = io.NopCloser(strings.NewReader(msg))
	resp.ContentLength = int64(len(msg))
	resp.Header.Del("Content-Length")
	resp.Header.Set("Content-Type", "text/plain; charset=utf-8")
	return resp, nil
}

// isHTMLResponse reports whether resp carries an HTML page: by its
// Content-Type, or, for an error with no Content-Type, by its first
// bytes (put back for the caller when they are not HTML). A 2xx with no
// Content-Type is never sniffed: it can be a stream, and a peek would
// wait for its first bytes.
func isHTMLResponse(resp *http.Response) bool {
	ct := resp.Header.Get("Content-Type")
	if ct != "" {
		mt, _, _ := mime.ParseMediaType(ct)
		return mt == "text/html" || mt == "application/xhtml+xml"
	}

	if resp.StatusCode < 400 || resp.Body == nil {
		return false
	}

	head := make([]byte, htmlSniffBytes)
	n, _ := io.ReadFull(resp.Body, head)
	head = head[:n]
	resp.Body = readCloser{Reader: io.MultiReader(bytes.NewReader(head), resp.Body), Closer: resp.Body}
	return looksLikeHTML(head)
}

// readCloser pairs a reader with the original body's Close.
type readCloser struct {
	io.Reader
	io.Closer
}

// looksLikeHTML reports whether b starts like an HTML document.
func looksLikeHTML(b []byte) bool {
	s := strings.ToLower(strings.TrimSpace(string(b)))
	return strings.HasPrefix(s, "<!doctype html") || strings.HasPrefix(s, "<html")
}

// pageTitle answers an HTML page's <title>, whitespace collapsed and cut
// to 80 characters; "" when it has none.
func pageTitle(r io.Reader) string {
	b, _ := io.ReadAll(r)
	lower := strings.ToLower(string(b))
	start := strings.Index(lower, "<title>")
	if start < 0 {
		return ""
	}

	start += len("<title>")
	end := strings.Index(lower[start:], "</title>")
	if end < 0 {
		return ""
	}

	title := strings.Join(strings.Fields(string(b[start:start+end])), " ")
	if len(title) > 80 {
		title = title[:80] + "..."
	}

	return title
}

// htmlRefusal is the one line that replaces an HTML page: what answered,
// where, and what to check.
func htmlRefusal(status int, u *url.URL, title string) string {
	page := "an HTML page"
	if title != "" {
		page = fmt.Sprintf("an HTML page (%q)", title)
	}

	return fmt.Sprintf("%s from %s%s, not a statefs answer; %s", page, u.Host, u.Path, htmlHint(status))
}

// htmlHint names the likely cause for an HTML answer with this status.
func htmlHint(status int) string {
	switch status {
	case http.StatusRequestEntityTooLarge:
		return "a proxy in front of statefs refused the request as too large (for load, lower --batch)"
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return "a proxy in front of statefs answered for it; the server behind it may be down or restarting"
	}

	return "check the directory URL of this context (statefs context current, or --directory)"
}
