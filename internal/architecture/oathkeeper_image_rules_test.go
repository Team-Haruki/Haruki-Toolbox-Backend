package architecture

import "testing"

// Pictures are public. Their rule must not open anything beside them.
func TestOathkeeperImageRules(t *testing.T) {
	rules := loadCompiledOathkeeperRules(t)
	const rule = "haruki-public-images"
	for path, want := range map[string]string{
		"/avatars/0b9ad3a4-6f0c-4c52-9a56-3f3a3a1f7c11.png": rule,
		"/friend-links/friend.jpg":                          rule,
		"/sekai-toolbox/static_images/card/star.webp":       rule,
		"/avatars/":                     "",
		"/avatars/a/b.png":              "",
		"/friend-links/a/b.png":         "",
		"/sekai-toolbox/other.png":      "",
		"/x/avatars/a.png":              "",
		"/internal/avatars/a.png":       "",
		"/friend-links":                 "",
		"/sekai-toolbox/static_images/": "",
	} {
		for _, method := range oathkeeperProbeMethods {
			wanted := want
			if method != "GET" && method != "HEAD" {
				wanted = ""
			}
			got := matchingOathkeeperRules(rules, method, "https://images.example.com"+path)
			switch {
			case wanted == "" && len(got) != 0:
				t.Errorf("%s %s: matched %v", method, path, oathkeeperRuleIDs(got))
			case wanted != "" && (len(got) != 1 || got[0].ID != wanted):
				t.Errorf("%s %s: want only %q, matched %v", method, path, wanted, oathkeeperRuleIDs(got))
			case wanted != "":
				assertBackendUpstream(t, got[0])
			}
		}
	}
}
