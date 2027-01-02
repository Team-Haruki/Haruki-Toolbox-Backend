package redis

import (
	"strings"
	"testing"
)

func TestAfdianProofAndRateKeysAreOpaqueAndScoped(t *testing.T) {
	keys := NewKeyBuilder("test-key-secret")
	raw := "Sensitive-Identity-Or-State"
	values := []string{keys.BuildAfdianOAuthStateKey(raw), keys.BuildAfdianOAuthRateKey(raw), keys.BuildAfdianOrderRateKey("user-short", raw), keys.BuildAfdianOrderRateKey("user-day", raw)}
	seen := map[string]bool{}
	for _, key := range values {
		if strings.Contains(key, raw) || strings.Contains(key, "test-key-secret") || seen[key] {
			t.Fatal("proof leakage or rate-domain collision")
		}
		seen[key] = true
	}
	if keys.BuildAfdianOAuthStateKey(raw) == keys.BuildAfdianOAuthStateKey(strings.ToLower(raw)) {
		t.Fatal("case-sensitive OAuth states collided")
	}
	if keys.BuildAfdianOrderRateKey("user-short", raw) == keys.BuildAfdianOrderRateKey("user-short", "another-user") {
		t.Fatal("different users share rate buckets")
	}
	if keys.BuildAfdianOAuthStateKey(raw) == NewKeyBuilder("another-secret").BuildAfdianOAuthStateKey(raw) {
		t.Fatal("state fingerprint ignores deployment secret")
	}
}

func TestResourceBudgetKeysScopeActorsTargetsAndEndpoints(t *testing.T) {
	keys := NewKeyBuilder("fixture-key")
	const subject = "fixture-account"
	unique := map[string]bool{}
	for _, key := range []string{
		keys.BuildGameAccountProfileCheckUserKey(subject),
		BuildGameAccountProfileCheckTargetKey("jp", "42"),
		BuildGameAccountProfileCheckTargetKey("en", "42"),
		keys.BuildTicketNotificationRateKey(subject),
		keys.BuildPlaylistWriteRateKey(subject),
	} {
		if unique[key] || strings.Contains(key, subject) {
			t.Fatal("request budgets collided or exposed the opaque actor")
		}
		unique[key] = true
	}
}

func TestBuildKeys(t *testing.T) {
	t.Parallel()
	keys := NewKeyBuilder("")

	tests := []struct {
		name string
		got  string
		want string
	}{
		{
			name: "bot security ingest rate limit",
			got:  BuildBotSecurityIngestRateLimitKey(29000000, "10.0.0.1"),
			want: "haruki:rate-limit:bot-security-ingest:29000000:ip:10.0.0.1",
		},
		{
			name: "internal upload rate limit",
			got:  BuildInternalUploadRateLimitKey(29000000, "10.0.0.1"),
			want: "haruki:rate-limit:internal-upload:29000000:ip:10.0.0.1",
		},
		{
			name: "agent token refusals",
			got:  keys.BuildAdminAgentRefusalKey("token-id"),
			want: "haruki:admin:agent:refused:token-id",
		},
		{
			name: "agent reads",
			got:  keys.BuildAdminAgentReadKey("1234567890"),
			want: "haruki:admin:agent:read:" + keys.hashExactIdentifier("admin-agent-owner", "1234567890"),
		},
		{
			name: "agent requests",
			got:  keys.BuildAdminAgentRequestKey("1234567890"),
			want: "haruki:admin:agent:request:" + keys.hashExactIdentifier("admin-agent-owner", "1234567890"),
		},
		{
			name: "agent replies",
			got:  keys.BuildAdminAgentReplyKey("hour", "1234567890"),
			want: "haruki:admin:agent:reply:hour:" + keys.hashExactIdentifier("admin-agent-owner", "1234567890"),
		},
		{
			name: "agent batch",
			got:  keys.BuildAdminAgentBatchKey("token-id", "check-id"),
			want: "haruki:admin:agent:batch:token-id:" + keys.hashExactIdentifier("admin-agent-check", "check-id"),
		},
		{
			name: "game account verify",
			got:  BuildGameAccountVerifyKey("u1", "jp", "123"),
			want: "haruki:game-account:verify:u1:jp:123",
		},
		{
			name: "game account verify attempt",
			got:  keys.BuildGameAccountVerifyAttemptKey("u1", "jp", "123", "fixture-code"),
			want: "haruki:game-account:verify-attempt:u1:jp:123:" + keys.hashExactIdentifier("game-account-code", "fixture-code"),
		},
		{
			name: "game account target issuance budget",
			got:  BuildGameAccountVerificationTargetIssueKey("jp", "123"),
			want: "haruki:game-account:verify-issue-target:jp:123",
		},
		{
			name: "social platform verify",
			got:  BuildSocialPlatformVerifyKey("discord", "42"),
			want: "haruki:social:verify:discord:42",
		},
		{
			name: "social platform user id",
			got:  BuildSocialPlatformUserIDKey("discord", "42"),
			want: "haruki:social:verify:discord:42:user-id",
		},
		{
			name: "social platform status token",
			got:  BuildSocialPlatformStatusTokenKey("discord", "42"),
			want: "haruki:social:verify:discord:42:status-token",
		},
		{
			name: "qq mail send rate limit user",
			got:  BuildQQMailSendRateLimitUserKey("u1"),
			want: "haruki:social:qq-mail:send:user:u1",
		},
		{
			name: "qq mail send rate limit target",
			got:  keys.BuildQQMailSendRateLimitTargetKey(" 123456 "),
			want: "haruki:social:qq-mail:send:target:" + keys.hashNormalizedIdentifier(" 123456 "),
		},
		{
			name: "status token",
			got:  BuildStatusTokenKey("token-abc"),
			want: "haruki:social:status-token:token-abc",
		},
		{
			name: "email verify send rate limit ip",
			got:  BuildEmailVerifySendRateLimitIPKey("127.0.0.1"),
			want: "haruki:email:verify:send:ip:127.0.0.1",
		},
		{
			name: "email verify send rate limit target",
			got:  keys.BuildEmailVerifySendRateLimitTargetKey(" A@Example.Com "),
			want: "haruki:email:verify:send:target:" + keys.hashNormalizedIdentifier(" A@Example.Com "),
		},
		{
			name: "upload ingress rate limit",
			got:  BuildUploadIngressRateLimitKey(1700000000, "127.0.0.1|POST|/api/inherit/:server/:upload_type"),
			want: "haruki:rate-limit:upload-ingress:1700000000:127.0.0.1|POST|/api/inherit/:server/:upload_type",
		},
		{
			name: "refused upload",
			got:  BuildUploadRefusalKey("cn_mysekai", "manual", "1000000001", "cn", "123456", "mysekai"),
			want: "haruki:upload:refused:cn_mysekai:manual:1000000001:cn:123456:mysekai",
		},
		{
			name: "ios upload chunk meta",
			got:  BuildIOSUploadChunkMetaKey("toolbox-user|jp|123456|upload-id"),
			want: "haruki:upload:ios:chunk-meta:toolbox-user|jp|123456|upload-id",
		},
		{
			name: "ios upload chunk index",
			got:  BuildIOSUploadChunkIndexKey("toolbox-user|jp|123456|upload-id"),
			want: "haruki:upload:ios:chunk-index:toolbox-user|jp|123456|upload-id",
		},
		{
			name: "ios upload chunk part",
			got:  BuildIOSUploadChunkPartKey("toolbox-user|jp|123456|upload-id", 7),
			want: "haruki:upload:ios:chunk-part:toolbox-user|jp|123456|upload-id:7",
		},
		{
			name: "sekai api profile cache",
			got:  BuildSekaiAPIProfileCacheKey("tw", "123456"),
			want: "haruki:sekai-api:profile:tw:123456",
		},
		{
			name: "ios upload chunk claim",
			got:  BuildIOSUploadChunkClaimKey("toolbox-user|jp|123456|upload-id"),
			want: "haruki:upload:ios:chunk-claim:toolbox-user|jp|123456|upload-id",
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if tc.got != tc.want {
				t.Fatalf("%s key = %q, want %q", tc.name, tc.got, tc.want)
			}
		})
	}
}

func TestAdminAccessDeniedAuditKeysSeparateActorsAndReasons(t *testing.T) {
	b := NewKeyBuilder("fixture-secret")
	const userID = "canonical-fixture-user"
	const reason = "insufficient_permissions"
	key := b.BuildAdminAccessDeniedAuditKey(userID, reason)
	if strings.Contains(key, userID) || key != b.BuildAdminAccessDeniedAuditKey(userID, reason) ||
		key == b.BuildAdminAccessDeniedAuditKey(userID, "banned_user_denied") || key == b.BuildAdminAccessDeniedAuditKey("another-actor", reason) {
		t.Fatal("audit admission key was not stable, opaque and scoped")
	}
}

func TestBuildKeyHelper(t *testing.T) {
	t.Parallel()

	if got := buildKey("a", "b", "c"); got != "a:b:c" {
		t.Fatalf("buildKey() = %q, want %q", got, "a:b:c")
	}
	if got := buildKey("single"); got != "single" {
		t.Fatalf("buildKey(single) = %q, want %q", got, "single")
	}
}

func TestHashNormalizedIdentifier(t *testing.T) {
	t.Parallel()

	keys := NewKeyBuilder("")
	a := keys.hashNormalizedIdentifier(" A@Example.Com ")
	b := keys.hashNormalizedIdentifier("a@example.com")
	if a == "" {
		t.Fatalf("hashNormalizedIdentifier should not return empty string")
	}
	if a != b {
		t.Fatalf("hashNormalizedIdentifier should be case/space insensitive: %q != %q", a, b)
	}
	if len(a) != 64 {
		t.Fatalf("hashNormalizedIdentifier length = %d, want 64", len(a))
	}
}

func TestHashNormalizedIdentifierUsesSecret(t *testing.T) {
	a := NewKeyBuilder("secret-a").hashNormalizedIdentifier("sensitive@example.com")
	b := NewKeyBuilder("secret-b").hashNormalizedIdentifier("sensitive@example.com")
	if want := "804980c27f960e34d6bc09706c2e176c1f0d00824ed82bad3247506c82aa58f4"; a != want {
		t.Fatalf("secret-a hash = %q, want historical HMAC-SHA256 %q", a, want)
	}
	if a == b {
		t.Fatalf("hash should differ when session_sign_token changes")
	}
}

func TestKeyBuilderKeepsSecretsInstanceScoped(t *testing.T) {
	t.Parallel()

	first := NewKeyBuilder("secret-a")
	second := NewKeyBuilder("secret-b")
	firstKey := first.BuildEmailVerifySendRateLimitTargetKey(" Sensitive@Example.com ")
	secondKey := second.BuildEmailVerifySendRateLimitTargetKey(" Sensitive@Example.com ")
	if firstKey == secondKey {
		t.Fatalf("keys should differ across independently configured builders")
	}
	if got := first.BuildEmailVerifySendRateLimitTargetKey("sensitive@example.COM"); got != firstKey {
		t.Fatalf("normalization changed: %q != %q", got, firstKey)
	}
}

func TestBuildOAuth2DeviceKeys(t *testing.T) {
	t.Parallel()

	b := NewKeyBuilder("device-flow-test-secret")
	hx := b.hashExactIdentifier
	const (
		fid    = "0123456789abcdef0123456789abcdef"
		hdc    = "hdc_AbCdEfGhIjKlMnOpQrStUvWxYz0123456789-_AbCdEf"
		code   = "BCDFGHJK"
		handle = "dfh_AbCdEfGhIjKlMnOpQrStUvWxYz0123456789-_AbCdEf"
		cid    = "haruki-client"
		uid    = "12345"
	)
	cases := []struct {
		name string
		got  string
		want string
		raw  string
	}{
		{"flow", b.BuildOAuth2DeviceFlowKey(fid), "haruki:oauth2-device:flow:" + fid, ""},
		{"dc", b.BuildOAuth2DeviceCodeIndexKey(hdc), "haruki:oauth2-device:dc:" + hx("dc", hdc), hdc},
		{"uc", b.BuildOAuth2DeviceUserCodeIndexKey(code), "haruki:oauth2-device:uc:" + hx("uc", code), code},
		{"fh", b.BuildOAuth2DeviceFlowHandleIndexKey(handle), "haruki:oauth2-device:fh:" + hx("fh", handle), handle},
		{"unredeemed", b.BuildOAuth2DeviceUnredeemedKey(), "haruki:oauth2-device:unredeemed", ""},
		{"crid", b.BuildOAuth2DeviceConsentRequestKey(fid), "haruki:oauth2-device:crid:" + fid, ""},
		{"auth-attempt unknown", b.BuildOAuth2DeviceAuthAttemptUnknownClientKey(), "haruki:rate-limit:oauth2-device:auth-attempt:unknown-client", ""},
		{"auth-attempt client", b.BuildOAuth2DeviceAuthAttemptClientKey(cid), "haruki:rate-limit:oauth2-device:auth-attempt:client:" + hx("cid", cid), cid},
		{"auth-issued public", b.BuildOAuth2DeviceAuthIssuedPoolKey("public"), "haruki:rate-limit:oauth2-device:auth-issued:global:public", ""},
		{"auth-issued confidential", b.BuildOAuth2DeviceAuthIssuedPoolKey("confidential"), "haruki:rate-limit:oauth2-device:auth-issued:global:confidential", ""},
		{"auth-issued client", b.BuildOAuth2DeviceAuthIssuedClientKey(cid), "haruki:rate-limit:oauth2-device:auth-issued:client:" + hx("cid", cid), cid},
		{"lookup user", b.BuildOAuth2DeviceLookupUserKey(uid), "haruki:rate-limit:oauth2-device:lookup:user:" + hx("uid", uid), ""},
		{"lookup-fail user", b.BuildOAuth2DeviceLookupFailUserKey(uid), "haruki:rate-limit:oauth2-device:lookup-fail:user:" + hx("uid", uid), ""},
		{"lookup-fail user-day", b.BuildOAuth2DeviceLookupFailUserDayKey(uid), "haruki:rate-limit:oauth2-device:lookup-fail:user-day:" + hx("uid", uid), ""},
		{"lookup-fail global", b.BuildOAuth2DeviceLookupFailGlobalKey(), "haruki:rate-limit:oauth2-device:lookup-fail:global", ""},
		{"decision user-day", b.BuildOAuth2DeviceDecisionUserDayKey(uid), "haruki:rate-limit:oauth2-device:decision:user-day:" + hx("uid", uid), ""},
	}
	for _, tc := range cases {
		if tc.got != tc.want {
			t.Errorf("%s key = %q, want %q", tc.name, tc.got, tc.want)
		}
		if tc.raw != "" && strings.Contains(tc.got, tc.raw) {
			t.Errorf("%s key %q contains the raw identifier", tc.name, tc.got)
		}
	}
}

func TestHashExactIdentifierKeepsCaseAndWhitespace(t *testing.T) {
	t.Parallel()

	for _, b := range []KeyBuilder{{}, NewKeyBuilder("device-flow-test-secret")} {
		if b.hashExactIdentifier("dc", "AbC") == b.hashExactIdentifier("dc", "abc") {
			t.Fatal("hashExactIdentifier must be case-sensitive")
		}
		if b.hashExactIdentifier("dc", " abc") == b.hashExactIdentifier("dc", "abc") {
			t.Fatal("hashExactIdentifier must not trim")
		}
		if b.hashExactIdentifier("dc", "abc") == b.hashExactIdentifier("uc", "abc") {
			t.Fatal("hashExactIdentifier must separate domains")
		}
		if b.HashOAuth2DeviceIdentifier("uc", "BCDFGHJK") != b.hashExactIdentifier("uc", "BCDFGHJK") {
			t.Fatal("HashOAuth2DeviceIdentifier must equal hashExactIdentifier")
		}
	}
	if NewKeyBuilder("secret-a-0123456789").hashExactIdentifier("dc", "abc") == NewKeyBuilder("secret-b-0123456789").hashExactIdentifier("dc", "abc") {
		t.Fatal("hashExactIdentifier must depend on the secret")
	}
}

func TestVerificationKeysSeparateActorsTargetsAndChallenges(t *testing.T) {
	keys := NewKeyBuilder("fixture-secret")
	const account, generation, code = "platform-account", "generation-fixture", "code-fixture"
	challenge := keys.BuildSocialVerificationChallengeKey("qq", account, "owner")
	attempt := keys.BuildSocialVerificationChallengeAttemptKey(generation)
	digest := keys.SocialVerificationCodeDigest(generation, code)
	for _, check := range [][2]string{
		{challenge, account}, {attempt, generation}, {digest, code},
	} {
		if strings.Contains(check[0], check[1]) {
			t.Fatal("verification identifier was exposed in a Redis key or digest")
		}
	}
	for _, check := range [][2]string{
		{challenge, keys.BuildSocialVerificationChallengeKey("discord", account, "owner")},
		{challenge, keys.BuildSocialVerificationChallengeKey("qq", account, "another-owner")},
		{challenge, keys.BuildSocialVerificationOwnersKey("qq", account)},
		{keys.BuildSocialVerificationOwnersKey("qq", account), keys.BuildSocialVerificationOwnersKey("discord", account)},
		{attempt, keys.BuildSocialVerificationChallengeAttemptKey("another-generation")},
		{digest, keys.SocialVerificationCodeDigest("another-generation", code)},
		{digest, keys.SocialVerificationCodeDigest(generation, "another-code")},
		{BuildGameAccountVerificationIssueKey("user-1"), BuildGameAccountVerificationIssueKey("user-2")},
		{BuildGameAccountVerificationTargetIssueKey("jp", "123"), BuildGameAccountVerificationTargetIssueKey("en", "123")},
	} {
		if check[0] == check[1] {
			t.Fatal("different verification scopes collided")
		}
	}
}

func TestOwnedEmailAndBirthdayEventKeyScopes(t *testing.T) {
	keys := NewKeyBuilder("fixture-key")
	first := keys.BuildOwnedEmailVerifyKey("owner", "123456@qq.com")
	if first == keys.BuildOwnedEmailVerifyKey("other", "123456@qq.com") ||
		first != keys.BuildOwnedEmailVerifyKey("owner", " 123456@QQ.COM ") ||
		strings.Contains(first, "123456@qq.com") {
		t.Fatal("the email verification key ignores ownership, mailbox normalization, or privacy")
	}
	if keys.BuildOwnedEmailAttemptKey("generation-1") == keys.BuildOwnedEmailAttemptKey("generation-2") {
		t.Fatal("distinct challenge generations shared a verification attempt key")
	}
	got := BuildMysekaiBirthdayEventKey("monitor", "v2", "event")
	if want := MysekaiBirthdayEventPrefix() + "monitor:v2:event"; got != want {
		t.Fatalf("event key = %q, want %q", got, want)
	}
}

func TestAddressCodeKeysAndDigests(t *testing.T) {
	keys := NewKeyBuilder("fixture-secret")
	const identity, email, code = "identity-fixture", "a@example.com", "12345678"
	digest := keys.AddressCodeDigest(identity, email, code)
	if digest != keys.AddressCodeDigest(identity, " A@Example.com ", code) {
		t.Error("the digest depends on how the address is written")
	}
	for name, other := range map[string]string{
		"identity": keys.AddressCodeDigest("another", email, code),
		"address":  keys.AddressCodeDigest(identity, "b@example.com", code),
		"code":     keys.AddressCodeDigest(identity, email, "12345679"),
		"secret":   NewKeyBuilder("another-secret").AddressCodeDigest(identity, email, code),
	} {
		if digest == other {
			t.Errorf("the digest does not depend on the %s", name)
		}
	}
	seen := map[string]bool{}
	for _, key := range []string{
		keys.BuildAddressCodesKey(identity), keys.BuildAddressTriesKey(email), keys.BuildAddressMailRateLimitTargetKey(email),
		BuildAddressMailRateLimitIPKey("192.0.2.1"), BuildRecoveryMailRateLimitIPKey("192.0.2.1"), keys.BuildRecoveryMailRateLimitTargetKey(email),
		BuildEmailVerifySendRateLimitIPKey("192.0.2.1"), keys.BuildEmailVerifySendRateLimitTargetKey(email),
	} {
		if seen[key] || strings.Contains(key, identity) || strings.Contains(key, email) {
			t.Errorf("%s is in use already or names somebody", key)
		}
		seen[key] = true
	}
}
