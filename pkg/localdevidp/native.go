// native.go is what a NATIVE public client (a command-line tool such as
// parley) gets beyond a browser client, still behind the MOCK labelling:
//
//   - Loopback redirects (RFC 8252 §7.3). A native client registers
//     http://127.0.0.1/<path> or http://[::1]/<path>; a request may name
//     the same host and path on ANY port, because the tool listens on
//     whatever port the operating system gives it. Everything else about
//     the URI (scheme, host, path, query) matches exactly, and a native
//     client's every other redirect stays exact-match.
//   - The device authorization grant (RFC 8628, device.go), for a machine
//     with no browser.
//   - No CORS: a native client is no web page, so its registration adds
//     no origin.
//
// http://localhost is refused, at registration and at request: RFC 8252
// §8.3 calls it NOT RECOMMENDED, because the name may resolve to a
// non-loopback interface or be shadowed by a firewall rule, while the IP
// literals cannot. A tool listens on 127.0.0.1 (or ::1) and says so in
// its redirect_uri.
package localdevidp

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// NativeDefaultRedirectURIs are what a native client registers when it
// names none: the loopback callback on either IP literal, any port.
var NativeDefaultRedirectURIs = []string{"http://127.0.0.1/callback", "http://[::1]/callback"}

// loopbackHosts are the loopback IP literals a native redirect may name.
var loopbackHosts = map[string]bool{"127.0.0.1": true, "::1": true}

// checkNativeRedirectURI holds a native client's registered URI to the
// loopback shape: http, a loopback IP literal, no user info, no fragment.
// A port in the registration is allowed and ignored.
func checkNativeRedirectURI(raw string) error {
	if strings.Contains(raw, "*") {
		return fmt.Errorf("redirect_uri %q: no wildcards", raw)
	}

	if _, err := parseLoopback(raw); err != nil {
		return fmt.Errorf("redirect_uri %q: a native client registers a loopback URI, http://127.0.0.1/<path> or http://[::1]/<path>: %w", raw, err)
	}

	return nil
}

// parseLoopback parses a loopback redirect URI, refusing anything that is
// not http to a loopback IP literal with an optional numeric port.
func parseLoopback(raw string) (*url.URL, error) {
	if strings.Contains(raw, "#") {
		return nil, fmt.Errorf("no fragment")
	}

	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("does not parse")
	}

	if u.Scheme != "http" || u.Opaque != "" || u.User != nil {
		return nil, fmt.Errorf("want http with no user info")
	}

	if !loopbackHosts[u.Hostname()] {
		return nil, fmt.Errorf("host %q is not a loopback IP literal (localhost is refused: RFC 8252 §8.3)", u.Hostname())
	}

	if strings.HasSuffix(u.Host, ":") {
		return nil, fmt.Errorf("an empty port")
	}

	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return nil, fmt.Errorf("port %q", port)
		}
	}

	return u, nil
}

// loopbackMatches answers whether requested is registered on another
// port (or none): the same host, path and query, exactly.
func loopbackMatches(registered, requested string) bool {
	reg, err := parseLoopback(registered)
	if err != nil {
		return false
	}

	req, err := parseLoopback(requested)
	if err != nil {
		return false
	}

	return req.Hostname() == reg.Hostname() && pathOf(req) == pathOf(reg) && req.RawQuery == reg.RawQuery
}

// pathOf answers the URL's path as sent ("/" for none).
func pathOf(u *url.URL) string {
	p := u.EscapedPath()
	if p == "" {
		return "/"
	}

	return p
}
