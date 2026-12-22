package upload

import "testing"

func TestSameWebhookOrigin(t *testing.T) {
	const base = "https://bot.example.test/callback"
	for other, want := range map[string]bool{
		"https://bot.example.test/other?x=1":     true,
		"https://BOT.example.test:443/":          true,
		" https://bot.example.test/callback ":    true,
		"http://bot.example.test/callback":       false,
		"https://bot.example.test:8443/callback": false,
		"https://bot.example.test.evil.test/":    false,
		"https://evil.test/?bot.example.test":    false,
		"https://sub.bot.example.test/callback":  false,
		"":                                       false,
		"::":                                     false,
	} {
		if SameWebhookOrigin(base, other) != want || SameWebhookOrigin(other, base) != want {
			t.Errorf("%q: want %v", other, want)
		}
	}
	if SameWebhookOrigin("", "") {
		t.Error("two addresses without an origin are the same")
	}
}
