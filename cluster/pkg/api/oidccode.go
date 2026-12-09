// oidccode.go is POST /auth/oidc/code: the directory redeems a browser
// console's OpenID Connect authorization code at the provider's token
// endpoint, server to server, and exchanges the id_token it gets back
// exactly as POST /auth/token exchanges a presented one.
//
// Why it exists: the console is a public PKCE client and used to redeem
// the code in the browser. A provider whose token endpoint answers no
// Access-Control-Allow-Origin (some hosted providers' endpoints do not)
// makes that answer unreadable to the browser, so sign-in cannot finish.
// The standard fix is the backend code exchange: the browser
// hands the code and its PKCE verifier to its own backend, which is the
// directory. The provider's access and refresh tokens never reach the
// browser.
//
// The request (unauthenticated, like /auth/token; the volumetric limiter
// covers it as it covers every route):
//
//	{"issuer": "<trusted issuer>", "client_id": "<a registered audience>",
//	 "code": "...", "code_verifier": "<43-128 chars>",
//	 "redirect_uri": "https://<console>/sso/callback",
//	 "nonce": "<optional: the authorization request's nonce>",
//	 "tenant": "<optional: as /auth/token>"}
//
// The order:
//
//  1. auth.OIDC.RedeemCode: the issuer must be trusted, client_id one of
//     its registered audiences, redirect_uri on its redirect_uris list
//     when the trust file has one; then the form POST to the token
//     endpoint (discovered or configured) with no client secret.
//  2. The id_token is verified exactly as the exchange verifies one
//     (VerifyAccount: signature, iss, aud/azp, exp, iat/max_age, the
//     mapping), and must name the issuer the request named. A nonce in
//     the request must equal the token's (the console always sends one;
//     PKCE already binds the code to the verifier, so a client that used
//     no nonce may omit it).
//  3. exchangeCredential — the SAME function /auth/token runs — with
//     {"id_token", "tenant"}: seating, sign-up policy (open, invite,
//     closed), the hard bound, the application-tenant rule, the TTL cap,
//     the session log.
//
// The answer is exactly /auth/token's for that id_token (200 {token,
// expires_in, tenant, memberships, claims}; 400 choose a tenant; 403
// no_seat or signup_closed; 401), with one field added to every answer
// under 500: "id_token", the verified id_token itself. The console's
// account plane (RFC-0031: POST /api/v1/account, create an organization,
// redeem an invitation, switch organization) takes the id_token as its
// bearer, as it did before this route, and a code is single-use, so the
// console cannot get it any other way. The provider's access_token and
// refresh_token are dropped in auth.RedeemCode and never answered or
// logged. Recorded future work (phase 2): an HttpOnly session cookie with
// server-side refresh, after which no provider token reaches the browser
// at all.
//
// Refusals before the exchange:
//
//	400 invalid_request            a field missing or malformed
//	400 client_not_registered      client_id is not a registered audience
//	400 redirect_uri_not_allowed   redirect_uri not on the issuer's redirect_uris
//	401 issuer_not_trusted         no such issuer in the trust file (or none configured)
//	401 oidc_code_rejected         the provider refused the code (4xx); provider_error
//	                               carries its OAuth error code (invalid_grant), never its body
//	401 invalid credentials        the id_token did not verify, named another issuer, or
//	                               carried another nonce (the uniform refusal; reason logged)
//	502 oidc_provider_unavailable  the token endpoint failed (5xx), was unreachable, or
//	                               answered no id_token
//
// Nothing here logs the code, the verifier or any token.
package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
)

// oidcCodeBodyCap bounds the request: a code, a verifier, a redirect URI
// and a few short fields.
const oidcCodeBodyCap = 16 << 10

// oidcCodeRequest is POST /auth/oidc/code's body.
type oidcCodeRequest struct {
	Issuer       string `json:"issuer"`
	ClientID     string `json:"client_id"`
	Code         string `json:"code"`
	CodeVerifier string `json:"code_verifier"`
	RedirectURI  string `json:"redirect_uri"`
	Nonce        string `json:"nonce"`
	Tenant       string `json:"tenant"`
}

// handleOIDCCode: POST /auth/oidc/code (see the file doc).
func (s *Server) handleOIDCCode(w http.ResponseWriter, r *http.Request) {
	if !s.identityEnabled(w) {
		return
	}

	if s.minter == nil {
		writeError(w, http.StatusServiceUnavailable, "auth not enabled")
		return
	}

	var req oidcCodeRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, oidcCodeBodyCap)).Decode(&req); err != nil || req.Issuer == "" {
		writeErrorCode(w, http.StatusBadRequest, "invalid_request",
			"body must be {issuer, client_id, code, code_verifier, redirect_uri} (+ nonce?, tenant?)")
		return
	}

	if s.oidc == nil {
		s.log.Warn("oidc code refused: no trusted issuer configured (AUTH_OIDC_CONFIG)")
		writeErrorCode(w, http.StatusUnauthorized, "issuer_not_trusted", "the issuer is not trusted by this directory")
		return
	}

	idToken, err := s.oidc.RedeemCode(r.Context(), auth.CodeRedemption{Issuer: req.Issuer, ClientID: req.ClientID,
		Code: req.Code, CodeVerifier: req.CodeVerifier, RedirectURI: req.RedirectURI})
	if err != nil {
		s.writeRedeemRefusal(w, req, err)
		return
	}

	if !s.idTokenFitsRequest(r, req, idToken) {
		writeError(w, http.StatusUnauthorized, "invalid credentials")
		return
	}

	s.log.Info("oidc code redeemed", "iss", req.Issuer, "client_id", req.ClientID)
	answer := &answerRecorder{header: http.Header{}}
	s.exchangeCredential(answer, r, tokenExchangeRequest{IDToken: idToken, Tenant: req.Tenant})
	answer.replayWith(w, "id_token", idToken)
}

// writeRedeemRefusal maps a RedeemCode error to its answer (the file
// doc's table). The provider's own words stay in the log.
func (s *Server) writeRedeemRefusal(w http.ResponseWriter, req oidcCodeRequest, err error) {
	var rejected auth.ErrCodeRejected
	switch {
	case errors.Is(err, auth.ErrIssuerNotTrusted):
		s.log.Warn("oidc code refused: issuer not trusted", "iss", req.Issuer)
		writeErrorCode(w, http.StatusUnauthorized, "issuer_not_trusted", "the issuer is not trusted by this directory")
	case errors.Is(err, auth.ErrCodeRequestInvalid):
		writeErrorCode(w, http.StatusBadRequest, "invalid_request", err.Error())
	case errors.Is(err, auth.ErrClientNotRegistered):
		s.log.Warn("oidc code refused: client_id is not a registered audience", "iss", req.Issuer, "client_id", req.ClientID)
		writeErrorCode(w, http.StatusBadRequest, "client_not_registered", "client_id is not a registered audience of the issuer")
	case errors.Is(err, auth.ErrRedirectNotAllowed):
		s.log.Warn("oidc code refused: redirect_uri not allowed", "iss", req.Issuer, "redirect_uri", req.RedirectURI)
		writeErrorCode(w, http.StatusBadRequest, "redirect_uri_not_allowed", "redirect_uri is not one of the issuer's redirect_uris")
	case errors.As(err, &rejected):
		s.log.Info("oidc code rejected by the provider", "iss", req.Issuer, "provider_error", rejected.Code)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "the identity provider refused the code",
			"code": "oidc_code_rejected", "provider_error": rejected.Code})
	default:
		s.log.Warn("oidc code: provider unavailable", "iss", req.Issuer, "error", err)
		writeErrorCode(w, http.StatusBadGateway, "oidc_provider_unavailable", "the identity provider's token endpoint is unavailable")
	}
}

// idTokenFitsRequest verifies the redeemed id_token as the exchange will
// (VerifyAccount), and checks what only this route knows: the token names
// the issuer the request named, and carries the request's nonce when one
// was sent. false is the uniform 401; the reason is logged.
func (s *Server) idTokenFitsRequest(r *http.Request, req oidcCodeRequest, idToken string) bool {
	claims, err := s.oidc.VerifyAccount(r.Context(), idToken)
	if err != nil {
		return false // VerifyAccount logged why
	}

	if claims.Issuer != req.Issuer {
		s.log.Warn("oidc code refused: the id_token names another issuer", "iss", req.Issuer, "token_iss", claims.Issuer)
		return false
	}

	if req.Nonce != "" && claims.Nonce != req.Nonce {
		s.log.Warn("oidc code refused: the id_token's nonce is not the request's", "iss", req.Issuer)
		return false
	}

	return true
}

// answerRecorder holds an answer the exchange wrote so the route can add
// a field before it reaches the caller.
type answerRecorder struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (a *answerRecorder) Header() http.Header { return a.header }

func (a *answerRecorder) WriteHeader(status int) {
	if a.status == 0 {
		a.status = status
	}
}

func (a *answerRecorder) Write(b []byte) (int, error) {
	a.WriteHeader(http.StatusOK)
	return a.body.Write(b)
}

// replayWith writes the recorded answer to w with key set to value in its
// JSON object — on every answer under 500. A 5xx, or a body that is not a
// JSON object, is replayed untouched.
func (a *answerRecorder) replayWith(w http.ResponseWriter, key, value string) {
	status := a.status
	if status == 0 {
		status = http.StatusOK
	}

	var out map[string]json.RawMessage
	if status >= http.StatusInternalServerError || json.Unmarshal(a.body.Bytes(), &out) != nil || out == nil {
		for k, v := range a.header {
			w.Header()[k] = v
		}

		w.WriteHeader(status)
		_, _ = w.Write(a.body.Bytes())
		return
	}

	raw, _ := json.Marshal(value)
	out[key] = raw
	writeJSON(w, status, out)
}
