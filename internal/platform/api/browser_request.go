package api

import (
	"net/url"
	"slices"
	"strings"

	"github.com/gofiber/fiber/v3"
)

// TrustedBrowserOrigin returns the origin for an HTTP(S) URL with no userinfo.
func TrustedBrowserOrigin(frontendURL string) string {
	frontend, err := url.Parse(strings.TrimSpace(frontendURL))
	allowed := ""
	if err == nil && frontend.Hostname() != "" && frontend.User == nil && (frontend.Scheme == "https" || frontend.Scheme == "http") {
		allowed = frontend.Scheme + "://" + strings.ToLower(frontend.Host)
		if frontend.Scheme == "https" && frontend.Port() == "443" {
			allowed = strings.TrimSuffix(allowed, ":443")
		}
		if frontend.Scheme == "http" && frontend.Port() == "80" {
			allowed = strings.TrimSuffix(allowed, ":80")
		}
	}
	return allowed
}

// ConfigureTrustedBrowserOrigins sets the origins whose pages may change state
// with the browser session. Values that are not HTTP(S) URLs are dropped.
func (s *SessionHandler) ConfigureTrustedBrowserOrigins(urls ...string) {
	s.trustedBrowserOrigins = nil
	for _, raw := range urls {
		if origin := TrustedBrowserOrigin(raw); origin != "" {
			s.trustedBrowserOrigins = append(s.trustedBrowserOrigins, origin)
		}
	}
}

// TrustsBrowserOrigin reports whether pages of the origin, as a browser names it
// in the Origin header, may change state with the browser session.
func (s *SessionHandler) TrustsBrowserOrigin(origin string) bool {
	return slices.Contains(s.trustedBrowserOrigins, origin)
}

// checkBrowserMutation rejects a state-changing request that another site's
// page could have made with the visitor's session cookie. SameSite=Lax does not
// cover sibling subdomains, and a form or a "simple" fetch needs no preflight.
//
// A WebSocket upgrade counts as one: it is a GET, but the socket acts for the
// visitor and neither preflight nor CORS keeps a foreign page from opening it.
//
// Browsers always send Origin with these requests, so a request without one
// comes from another kind of client and is let through.
func (s *SessionHandler) checkBrowserMutation(c fiber.Ctx) *fiber.Error {
	switch c.Method() {
	case fiber.MethodGet, fiber.MethodHead, fiber.MethodOptions:
		if c.Get(fiber.HeaderUpgrade) == "" {
			return nil
		}
	}
	origins := c.Request().Header.PeekAll(fiber.HeaderOrigin)
	if len(origins) > 1 || (len(origins) == 1 && !s.TrustsBrowserOrigin(string(origins[0]))) {
		return fiber.NewError(fiber.StatusForbidden, "untrusted request origin")
	}
	if len(c.Request().Body()) > 0 && isFormMediaType(c.Get(fiber.HeaderContentType)) {
		return fiber.NewError(fiber.StatusUnsupportedMediaType, "unsupported content type")
	}
	return nil
}

// isFormMediaType reports the body types a plain HTML form can submit. No
// browser-session endpoint expects them. The manual upload reads its raw body
// whatever the type is, so a script with a session cookie has to name another
// one there; curl --data-binary sends a form type by default.
func isFormMediaType(contentType string) bool {
	mediaType, _, _ := strings.Cut(contentType, ";")
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case fiber.MIMEApplicationForm, fiber.MIMEMultipartForm, fiber.MIMETextPlain:
		return true
	}
	return false
}
