// providers.go is GET /auth/providers: the sign-in providers this
// directory advertises, so a client that knows only the directory's URL
// can sign in (statefs login --directory, parley login, the console).
//
// Open, like GET /api/v1/version: no Authorization, nothing secret. The
// list comes from the trust file (AUTH_OIDC_CONFIG): each issuer carrying
// a "public" block, with its public client (auth/oidcproviders.go). A
// directory with no trust file, or no public block, answers an empty
// list. Listing adds no trust; every exchange still checks issuer,
// audience and redirect URI itself.
//
//	200 {"providers": [{"issuer": "https://idp.example",
//	                    "client_id": "client_...",
//	                    "label": "Sign in",
//	                    "scope": "openid profile email offline_access"}]}
//
// The trust file is read once at startup, so the answer is cacheable for
// the same five minutes as the version route.
package api

import (
	"net/http"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
)

// providersResponse is GET /auth/providers' body.
type providersResponse struct {
	Providers []auth.PublicProvider `json:"providers"`
}

// handleProviders: GET /auth/providers (see the file doc).
func (s *Server) handleProviders(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "public, max-age=300")
	writeJSON(w, http.StatusOK, providersResponse{Providers: s.oidc.PublicProviders()})
}
