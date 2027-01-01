package redis

import "testing"

// What one user has proven or used up must not count for another.
func TestKeysOfBotAppsAreForOneUser(t *testing.T) {
	for name, build := range map[string]func(KeyBuilder, string) string{
		"proof": KeyBuilder.BuildBotOwnerProofKey,
		"limit": KeyBuilder.BuildBotAppRateLimitUserKey,
	} {
		b := KeyBuilder{}
		if build(b, "alice") == build(b, "bob") {
			t.Errorf("%s: %q, %q", name, build(b, "alice"), build(b, "bob"))
		}
	}
	if b := (KeyBuilder{}); b.BuildBotOwnerProofKey("alice") == b.BuildBotAppRateLimitUserKey("alice") {
		t.Error("the proof and the limit share a key")
	}
}
