package oidcauth

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
)

// Flow is how a login gets the person's consent.
type Flow string

const (
	// FlowPKCELoopback is the authorization code flow with PKCE S256 and a
	// redirect to a listener on 127.0.0.1 (RFC 8252 §7.3). For a desktop
	// with a browser.
	FlowPKCELoopback Flow = "pkce_loopback"

	// FlowDevice is the device authorization grant (RFC 8628). For SSH,
	// containers and headless starts: the person approves on another device.
	FlowDevice Flow = "device"
)

// Config is a context's (or a parley profile's) `oidc` auth block. It carries only public values:
// an issuer URL and a public client_id. A client secret is refused.
type Config struct {
	Issuer       string   `json:"issuer"`
	ClientID     string   `json:"client_id"`
	Scopes       []string `json:"scopes,omitempty"`        // "openid" is always sent
	Flow         Flow     `json:"flow,omitempty"`          // default pkce_loopback
	RedirectPort int      `json:"redirect_port,omitempty"` // 0 = any free port
}

// ErrClientSecret is a config that carries a client secret. A CLI is a
// public client: whatever ships in the binary or sits on the user's disk is
// readable by every process running as that user.
var ErrClientSecret = errors.New("oidcauth: a client secret is not allowed: a command-line tool is a public client (PKCE or device grant, no secret)")

// secretKeys are field names that mean somebody tried to configure a secret.
var secretKeys = []string{"client_secret", "secret", "client_assertion", "private_key"}

// ParseConfig reads an `oidc` auth block. It refuses a secret by name and
// any field it does not know, so a typo cannot silently fall back to a
// default.
func ParseConfig(raw []byte) (Config, error) {
	var loose map[string]json.RawMessage
	if err := json.Unmarshal(raw, &loose); err != nil {
		return Config{}, fmt.Errorf("oidcauth: config: %v", err)
	}

	for _, k := range secretKeys {
		if _, ok := loose[k]; ok {
			return Config{}, ErrClientSecret
		}
	}

	// The auth block names its kind; that field belongs to the
	// caller, not to this package.
	delete(loose, "kind")
	trimmed, err := json.Marshal(loose)
	if err != nil {
		return Config{}, fmt.Errorf("oidcauth: config: %v", err)
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	var cfg Config
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("oidcauth: config: %v", err)
	}

	return cfg, cfg.Validate()
}

// Validate checks the config and fills nothing in; see scopes and flow for
// the defaults applied when the config is used.
func (c Config) Validate() error {
	if c.ClientID == "" {
		return errors.New("oidcauth: config: client_id is required")
	}

	if err := checkEndpointURL("issuer", c.Issuer); err != nil {
		return err
	}

	if u, _ := url.Parse(c.Issuer); u.RawQuery != "" || u.Fragment != "" {
		return errors.New("oidcauth: config: issuer must not carry a query or fragment")
	}

	if c.Flow != "" && c.Flow != FlowPKCELoopback && c.Flow != FlowDevice {
		return fmt.Errorf("oidcauth: config: flow %q is not one of %s, %s", c.Flow, FlowPKCELoopback, FlowDevice)
	}

	if c.RedirectPort < 0 || c.RedirectPort > 65535 {
		return fmt.Errorf("oidcauth: config: redirect_port %d is out of range", c.RedirectPort)
	}

	for _, s := range c.Scopes {
		if s == "" || strings.ContainsAny(s, " \t\r\n") {
			return fmt.Errorf("oidcauth: config: scope %q must be one non-empty word", s)
		}
	}

	return nil
}

// flow answers the configured flow, defaulting to the loopback code flow.
func (c Config) flow() Flow {
	if c.Flow == "" {
		return FlowPKCELoopback
	}

	return c.Flow
}

// scope answers the space-separated scope parameter, "openid" first.
func (c Config) scope() string {
	out := []string{"openid"}
	for _, s := range c.Scopes {
		if s == "openid" {
			continue
		}

		out = append(out, s)
	}

	return strings.Join(out, " ")
}

// checkEndpointURL accepts an absolute https URL, or plain http only when
// the host is loopback (a local dev identity provider).
func checkEndpointURL(what, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("oidcauth: %s %q is not an absolute URL", what, raw)
	}

	if u.Scheme == "https" {
		return nil
	}

	if u.Scheme == "http" && isLoopbackHost(u.Hostname()) {
		return nil
	}

	return fmt.Errorf("oidcauth: %s %q must be https (plain http only on a loopback host)", what, raw)
}

// isLoopbackHost answers whether host is localhost, a name under
// .localhost, or a loopback address: the hosts plain http is allowed on.
// Names under .localhost are loopback by definition (RFC 6761 §6.3), and
// the kind demo's identity provider is http://idp.statefs.localhost:<port>.
// But a resolver may still send them to DNS (macOS does), so the name is
// only safe on a client that dials it at 127.0.0.1 itself: New refuses a
// plain-http .localhost URL unless the client is pinned (the default one
// is; the core's fenced client is, pkg/netfence, and says so with
// WithLoopbackPinned).
func isLoopbackHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}

	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
