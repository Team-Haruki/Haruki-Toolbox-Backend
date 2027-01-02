package adminagent

import (
	"slices"
	"strings"
	"testing"
)

func TestTokenForm(t *testing.T) {
	first, firstHash := newToken()
	second, secondHash := newToken()
	if first == second || firstHash == secondHash {
		t.Fatal("two tokens are the same")
	}
	if !hasTokenForm(first) || !hasTokenForm(second) {
		t.Fatalf("a new token is refused: %q", first)
	}
	if len(firstHash) != 64 || strings.Contains(firstHash, first) || hashToken(first) != firstHash {
		t.Fatalf("stored hash = %q", firstHash)
	}

	encoded := strings.TrimPrefix(first, tokenPrefix)
	for _, token := range []string{
		"", tokenPrefix, encoded, "htb_" + encoded, "HTA_" + encoded, " " + first, first + " ",
		first[:len(first)-1], first + "A", first + "=",
		tokenPrefix + strings.Repeat("+", len(encoded)),
		tokenPrefix + strings.Repeat("\n", len(encoded)),
		// The last character of 32 bytes carries two bits that must be zero.
		tokenPrefix + strings.Repeat("A", len(encoded)-1) + "B",
	} {
		if hasTokenForm(token) {
			t.Errorf("%q passes as a token", token)
		}
	}
}

func TestChosenScopes(t *testing.T) {
	got, ok := chosenScopes([]string{"users:diagnose", "tickets:read", "users:diagnose"})
	if !ok || !slices.Equal(got, []Scope{ScopeTicketsRead, ScopeUsersDiagnose}) {
		t.Fatalf("chosen = %v, %v", got, ok)
	}
	for _, raw := range [][]string{nil, {}, {""}, {"tickets:write"}, {"tickets:read", "*"}, {"Tickets:Read"}} {
		if got, ok := chosenScopes(raw); ok {
			t.Errorf("%q gives %v", raw, got)
		}
	}
}

func TestParseConfig(t *testing.T) {
	off, err := ParseConfig(Settings{AllowedUserIDs: []string{"root"}})
	if err != nil || off.Enabled() || off.allows("root") {
		t.Fatalf("disabled: %+v, %v", off, err)
	}
	on, err := ParseConfig(Settings{Enabled: true, AllowedUserIDs: []string{" root ", "second", "root"}})
	if err != nil || !on.Enabled() || !on.allows("root") || !on.allows("second") || on.allows("third") || on.allows("") {
		t.Fatalf("enabled: %+v, %v", on, err)
	}
	if bot, err := ParseConfig(Settings{Enabled: true, AllowedUserIDs: []string{"root"}, OfficialBotQQ: []string{"bot"}}); err == nil || bot.Enabled() {
		t.Errorf("a bot that is no QQ number: %+v, %v", bot, err)
	}
	for _, ids := range [][]string{nil, {}, {""}, {"root", " "}, {"a b"}, {"a\x00"}} {
		config, err := ParseConfig(Settings{Enabled: true, AllowedUserIDs: ids})
		if err == nil || config.Enabled() || !strings.Contains(err.Error(), "admin_agent.allowed_user_ids") {
			t.Errorf("%q: %+v, %v", ids, config, err)
		}
	}
}
