package architecture

import (
	"strings"
	"testing"
)

// Playlists are private to the signed-in user. GET and POST under /api/user
// are explicit allowlists, so every playlist route the backend registers must
// be listed there, behind cookie_session and the trusted identity headers.
func TestOathkeeperPlaylistRules(t *testing.T) {
	rules := loadCompiledOathkeeperRules(t)
	const prefix = "/api/user/:toolbox_user_id/playlists"

	registered := 0
	for _, route := range registeredRoutes(t) {
		if !strings.HasPrefix(route.path, prefix) {
			continue
		}
		registered++
		for _, base := range oathkeeperProbeBases {
			for _, suffix := range []string{"", "/"} {
				url := base + fillRouteParams(route.path) + suffix
				got := matchingOathkeeperRules(rules, route.method, url)
				if len(got) != 1 {
					t.Errorf("%s %s: expected exactly one Oathkeeper rule, matched %v", route.method, url, oathkeeperRuleIDs(got))
					continue
				}
				assertBackendUpstream(t, got[0])
				assertCookieSessionWithHeaders(t, got[0])
			}
		}
	}
	if registered != 9 {
		t.Fatalf("route manifest lists %d playlist routes, want 9", registered)
	}

	const base = "https://toolbox.example.com/api/user/1234567890/playlists"
	for _, tc := range []struct{ method, path, want string }{
		{"GET", "", protectedUserGetRuleID},
		{"GET", "/favorites", protectedUserGetRuleID},
		{"POST", "", "haruki-protected-user-post"},
		{"POST", "/favorites/items", "haruki-protected-user-post"},
		{"PUT", "/favorites/items/order", protectedUserRuleID},
		{"PATCH", "/favorites/items/123", protectedUserRuleID},
		{"DELETE", "/favorites/items/123", protectedUserRuleID},
		// Not routes: the allowlists must not open them.
		{"GET", "/favorites/items", ""},
		{"GET", "/favorites/items/123", ""},
		{"POST", "/favorites", ""},
		{"POST", "/favorites/items/order", ""},
		{"POST", "/favorites/items/123", ""},
	} {
		got := matchingOathkeeperRules(rules, tc.method, base+tc.path)
		switch {
		case tc.want == "" && len(got) != 0:
			t.Errorf("%s %s: expected no rule, matched %v", tc.method, tc.path, oathkeeperRuleIDs(got))
		case tc.want != "" && (len(got) != 1 || got[0].ID != tc.want):
			t.Errorf("%s %s: expected exactly %q, matched %v", tc.method, tc.path, tc.want, oathkeeperRuleIDs(got))
		}
	}
	for _, method := range oathkeeperProbeMethods {
		for _, path := range []string{"", "/favorites", "/favorites/items", "/favorites/items/123", "/favorites/items/order"} {
			for _, matched := range matchingOathkeeperRules(rules, method, base+path) {
				if isAnonymousRule(matched) {
					t.Errorf("%s %s is anonymous through rule %q", method, path, matched.ID)
				}
			}
		}
	}
}
