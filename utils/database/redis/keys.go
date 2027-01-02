package redis

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
)

const (
	KeyPrefixHaruki = "haruki"

	KeyModuleEmail   = "email"
	KeyActionVerify  = "verify"
	KeyActionAttempt = "attempt"
	KeyActionSend    = "send"
	KeyDimensionIP   = "ip"
	KeyDimensionUser = "target"

	KeyActionRecovery = "recovery"
	// KeyActionAddress is about the address of an account. KeyActionVerify under
	// KeyModuleEmail is about the QQ mailboxes that somebody links.
	KeyActionAddress = "address"

	KeyModuleGameAccount = "game-account"

	KeyModuleSocial      = "social"
	KeyActionStatusToken = "status-token"
	KeyActionUserID      = "user-id"

	KeyModuleConfig  = "config"
	KeyActionRuntime = "runtime"

	KeyModuleUpload     = "upload"
	KeyActionIOS        = "ios"
	KeyActionChunkMeta  = "chunk-meta"
	KeyActionChunkIndex = "chunk-index"
	KeyActionChunkPart  = "chunk-part"
	KeyActionChunkClaim = "chunk-claim"

	KeyModuleRateLimit         = "rate-limit"
	KeyActionUploadIngress     = "upload-ingress"
	KeyActionBotSecurityIngest = "bot-security-ingest"
	KeyActionInternalUpload    = "internal-upload"
	KeyActionOAuth2Logout      = "oauth2-logout"
	KeyActionMailCodeMiss      = "mail-code-miss"

	KeyModulePublicAPI = "public-api"
	KeyActionCache     = "cache"

	KeyModuleBot      = "bot"
	KeyActionRegister = "register"

	// KeyModuleOAuth2Login holds the first sight of Hydra login requests.
	KeyModuleOAuth2Login = "oauth2-login"
	// KeyModuleOAuth2Consent holds when consents were withdrawn.
	KeyModuleOAuth2Consent = "oauth2-consent"
	// KeyModuleOAuth2Device holds RFC 8628 device flows; KeyActionOAuth2Device is
	// the device-flow namespace under KeyModuleRateLimit.
	KeyModuleOAuth2Device = "oauth2-device"
	KeyActionOAuth2Device = "oauth2-device"

	KeyModuleSekaiAPI = "sekai-api"
	KeyActionProfile  = "profile"

	KeyModuleMysekaiBirthday = "mysekai-birthday"
	KeyActionMonitor         = "monitor"
	KeyActionSubscription    = "subscription"
	KeyActionEvent           = "event"
)

// KeyBuilder owns the startup secret used to pseudonymize sensitive
// identifiers in Redis keys. The zero value intentionally uses the historical
// SHA-256 fallback so tests and standalone utilities remain deterministic.
type KeyBuilder struct {
	identifierHashSecret string
}

// BuildAfdianOAuthStateKey keeps the raw OAuth state out of keys and logs.
func (b KeyBuilder) BuildAfdianOAuthStateKey(state string) string {
	return "afdian:oauth:state:" + b.hashExactIdentifier("afdian-state", state)
}

func (b KeyBuilder) BuildAfdianOAuthRateKey(userID string) string {
	return "afdian:oauth:rate:" + b.hashExactIdentifier("afdian-user", userID)
}

func (b KeyBuilder) BuildAfdianOrderRateKey(scope, userID string) string {
	return "afdian:order:rate:" + scope + ":" + b.hashExactIdentifier("afdian-order-user", userID)
}

func NewKeyBuilder(identifierHashSecret string) KeyBuilder {
	return KeyBuilder{identifierHashSecret: identifierHashSecret}
}

func (b KeyBuilder) BuildBotVerifyCodeKey(actorID, qq string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleBot, KeyActionVerify, b.hashExactIdentifier("bot-verify-owner", actorID), b.hashNormalizedIdentifier(qq))
}

func (b KeyBuilder) BuildBotVerifyAttemptKey(challengeID string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleBot, KeyActionVerify, KeyActionAttempt, b.hashExactIdentifier("bot-verify-challenge", challengeID))
}

func BuildBotSendMailRateLimitIPKey(clientIP string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleBot, KeyActionSend, KeyDimensionIP, clientIP)
}

func (b KeyBuilder) BuildBotSendMailRateLimitTargetKey(qq string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleBot, KeyActionSend, KeyDimensionUser, b.hashNormalizedIdentifier(qq))
}

func (b KeyBuilder) BuildBotSendMailRateLimitActorKey(actorID string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleBot, KeyActionSend, "actor", b.hashExactIdentifier("bot-mail-actor", actorID))
}

// BuildBotSendMailRateLimitPairKey counts the mails of one user to one QQ.
func (b KeyBuilder) BuildBotSendMailRateLimitPairKey(actorID, qq string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleBot, KeyActionSend, "pair", b.hashExactIdentifier("bot-mail-actor", actorID), b.hashNormalizedIdentifier(qq))
}

func (b KeyBuilder) BuildBotRegisterRateLimitUserKey(actorID string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleBot, KeyActionRegister, KeyActionAttempt, b.hashExactIdentifier("bot-register-actor", actorID))
}

// BuildOAuth2LoginSeenKey keeps when a Hydra login request was first seen. The
// challenge is a credential and enters the key only as a hash.
func (b KeyBuilder) BuildOAuth2LoginSeenKey(loginChallenge string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleOAuth2Login, "seen", b.hashExactIdentifier("login-challenge", loginChallenge))
}

func (b KeyBuilder) BuildOwnedEmailVerifyKey(ownerID, email string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleEmail, KeyActionVerify, b.hashExactIdentifier("email-verify-owner", ownerID), b.hashNormalizedIdentifier(email))
}

func (b KeyBuilder) BuildOwnedEmailAttemptKey(generation string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleEmail, KeyActionAttempt, b.hashExactIdentifier("email-verify-generation", generation))
}

// BuildRecoveryKey keeps whose recovery the backend began. The flow ID is a
// credential and enters the key only as a hash.
func (b KeyBuilder) BuildRecoveryKey(flowID string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleEmail, KeyActionRecovery, "flow", b.hashExactIdentifier("recovery-flow", flowID))
}

// RecoveryAddressHash stands for the address in what the backend keeps about a
// recovery.
func (b KeyBuilder) RecoveryAddressHash(email string) string {
	return b.hashNormalizedIdentifier(email)
}

func BuildRecoveryMailRateLimitIPKey(clientIP string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleEmail, KeyActionRecovery, KeyActionSend, KeyDimensionIP, clientIP)
}

func (b KeyBuilder) BuildRecoveryMailRateLimitTargetKey(email string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleEmail, KeyActionRecovery, KeyActionSend, KeyDimensionUser, b.hashNormalizedIdentifier(email))
}

// BuildAddressCodesKey keeps the digests of the codes that were mailed to a
// signed-in identity to verify its address.
func (b KeyBuilder) BuildAddressCodesKey(identityID string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleEmail, KeyActionAddress, "codes", b.hashExactIdentifier("address-codes", identityID))
}

// AddressCodeDigest stands for a code that is good for this identity with this
// address, and for nothing else.
func (b KeyBuilder) AddressCodeDigest(identityID, email, code string) string {
	return b.hashExactIdentifier("address-code", identityID+"\x00"+strings.ToLower(strings.TrimSpace(email))+"\x00"+code)
}

// BuildAddressTriesKey counts the codes that were entered for an address.
func (b KeyBuilder) BuildAddressTriesKey(email string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleEmail, KeyActionAddress, KeyActionAttempt, b.hashNormalizedIdentifier(email))
}

func BuildAddressMailRateLimitIPKey(clientIP string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleEmail, KeyActionAddress, KeyActionSend, KeyDimensionIP, clientIP)
}

func (b KeyBuilder) BuildAddressMailRateLimitTargetKey(email string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleEmail, KeyActionAddress, KeyActionSend, KeyDimensionUser, b.hashNormalizedIdentifier(email))
}

// BuildSettingsMailRateLimitKey counts the mails of one kind about what a person
// has changed in the settings.
func (b KeyBuilder) BuildSettingsMailRateLimitKey(kind, identityID string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleEmail, "settings", KeyActionSend, kind, b.hashExactIdentifier("settings-mail", identityID))
}

func BuildGameAccountVerifyKey(userID, server, gameUserID string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleGameAccount, KeyActionVerify, userID, server, gameUserID)
}

func (b KeyBuilder) BuildGameAccountVerifyAttemptKey(userID, server, gameUserID, code string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleGameAccount, "verify-attempt", userID, server, gameUserID, b.hashExactIdentifier("game-account-code", code))
}

func BuildGameAccountVerificationIssueKey(userID string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleGameAccount, "verify-issue-user", userID)
}

func BuildGameAccountVerificationTargetIssueKey(server, gameUserID string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleGameAccount, "verify-issue-target", server, gameUserID)
}

func (b KeyBuilder) BuildGameAccountProfileCheckUserKey(userID string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleGameAccount, "profile-check-user", b.hashExactIdentifier("game-profile-check-user", userID))
}

func BuildGameAccountProfileCheckTargetKey(server, gameUserID string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleGameAccount, "profile-check-target", server, gameUserID)
}

func BuildGameDataDeletedKey(server string, gameUserID int64) string {
	return buildKey(KeyPrefixHaruki, KeyModuleGameAccount, "data-deleted", server, strconv.FormatInt(gameUserID, 10))
}

func (b KeyBuilder) BuildTicketNotificationRateKey(userID string) string {
	return buildKey(KeyPrefixHaruki, "rate-limit", "ticket-notifications", b.hashExactIdentifier("ticket-notification-user", userID))
}

func (b KeyBuilder) BuildPlaylistWriteRateKey(userID string) string {
	return buildKey(KeyPrefixHaruki, "rate-limit", "playlist-write", b.hashExactIdentifier("playlist-write-user", userID))
}

func BuildIOSUploadChunkBudgetKey() string {
	return buildKey(KeyPrefixHaruki, "ios", "chunk-budget")
}

func BuildIOSUploadChunkBudgetExpiryKey() string {
	return buildKey(KeyPrefixHaruki, "ios", "chunk-budget-expiry")
}

// BuildSocialVerificationChallengeKey names the challenge that one user asked
// for on a platform account, so that nobody else can replace it.
func (b KeyBuilder) BuildSocialVerificationChallengeKey(platform, platformUserID, ownerID string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleSocial, "challenge", platform, b.hashExactIdentifier("social-platform-id", platformUserID), b.hashExactIdentifier("social-challenge-owner", ownerID))
}

// BuildSocialVerificationOwnersKey names the set of users with a challenge on
// a platform account.
func (b KeyBuilder) BuildSocialVerificationOwnersKey(platform, platformUserID string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleSocial, "challenge-owners", platform, b.hashExactIdentifier("social-platform-id", platformUserID))
}

func (b KeyBuilder) BuildSocialVerificationChallengeAttemptKey(generation string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleSocial, "challenge", KeyActionAttempt, b.hashExactIdentifier("social-challenge-attempt", generation))
}

func (b KeyBuilder) SocialVerificationCodeDigest(generation, code string) string {
	return b.hashExactIdentifier("social-challenge-code", generation+"\x00"+code)
}

func BuildSocialPlatformVerifyKey(platform, platformUserID string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleSocial, KeyActionVerify, platform, platformUserID)
}

func BuildSocialPlatformVerifyAttemptKey(platform, platformUserID string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleSocial, KeyActionVerify, KeyActionAttempt, platform, platformUserID)
}

func BuildSocialPlatformUserIDKey(platform, platformUserID string) string {
	return buildKey(
		KeyPrefixHaruki,
		KeyModuleSocial,
		KeyActionVerify,
		platform,
		platformUserID,
		KeyActionUserID,
	)
}

func BuildSocialPlatformStatusTokenKey(platform, platformUserID string) string {
	return buildKey(
		KeyPrefixHaruki,
		KeyModuleSocial,
		KeyActionVerify,
		platform,
		platformUserID,
		KeyActionStatusToken,
	)
}

func BuildQQMailSendRateLimitUserKey(userID string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleSocial, "qq-mail", KeyActionSend, "user", strings.TrimSpace(userID))
}

func (b KeyBuilder) BuildQQMailSendRateLimitTargetKey(qq string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleSocial, "qq-mail", KeyActionSend, KeyDimensionUser, b.hashNormalizedIdentifier(qq))
}

func BuildStatusTokenKey(token string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleSocial, KeyActionStatusToken, token)
}

// BuildMailCodeMissKey counts the wrong guesses of all users at mailed codes.
func (b KeyBuilder) BuildMailCodeMissKey() string {
	return buildKey(KeyPrefixHaruki, KeyModuleRateLimit, KeyActionMailCodeMiss)
}

func (b KeyBuilder) BuildMailCodeMissUserKey(userID string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleRateLimit, KeyActionMailCodeMiss, b.hashExactIdentifier("mail-code-user", userID))
}

func BuildOTPVerifyAttemptIPKey(clientIP string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleEmail, KeyActionVerify, KeyActionAttempt, KeyDimensionIP, clientIP)
}

func BuildAfdianCallbackRateLimitIPKey(clientIP string) string {
	return buildKey(KeyPrefixHaruki, "sponsor", "afdian", "callback", KeyDimensionIP, clientIP)
}

func BuildEmailVerifySendRateLimitIPKey(clientIP string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleEmail, KeyActionVerify, KeyActionSend, KeyDimensionIP, clientIP)
}

func (b KeyBuilder) BuildEmailVerifySendRateLimitTargetKey(email string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleEmail, KeyActionVerify, KeyActionSend, KeyDimensionUser, b.hashNormalizedIdentifier(email))
}

// BuildEmailVerifySendRateLimitPairKey counts the mails of one user to one address.
func (b KeyBuilder) BuildEmailVerifySendRateLimitPairKey(ownerID, email string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleEmail, KeyActionVerify, KeyActionSend, "pair", b.hashExactIdentifier("email-send-owner", ownerID), b.hashNormalizedIdentifier(email))
}

func BuildEmailVerifySendReservationKey(id string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleEmail, KeyActionVerify, KeyActionSend, "reservation", id)
}

func (b KeyBuilder) BuildAdminAccessDeniedAuditKey(userID, reason string) string {
	return buildKey(KeyPrefixHaruki, "audit", "admin-denied", reason, b.hashExactIdentifier("admin-denied-actor", userID))
}

// BuildAdminReauthAttemptKey counts the wrong passwords of an administrator who
// confirms a sensitive operation.
func (b KeyBuilder) BuildAdminReauthAttemptKey(userID string) string {
	return buildKey(KeyPrefixHaruki, "admin", "reauth", "attempt", b.hashExactIdentifier("admin-reauth-actor", userID))
}

// BuildAdminAgentRefusalKey counts how often one token of the support agent was
// refused. It takes the ID of the token, which is no secret.
func (b KeyBuilder) BuildAdminAgentRefusalKey(tokenID string) string {
	return buildKey(KeyPrefixHaruki, "admin", "agent", "refused", tokenID)
}

// BuildAdminAgentReadKey counts what the support agent reads for one
// administrator.
func (b KeyBuilder) BuildAdminAgentReadKey(userID string) string {
	return buildKey(KeyPrefixHaruki, "admin", "agent", "read", b.hashExactIdentifier("admin-agent-owner", userID))
}

// BuildAdminAgentRequestKey counts the changes that the support agent proposes to
// one administrator.
func (b KeyBuilder) BuildAdminAgentRequestKey(userID string) string {
	return buildKey(KeyPrefixHaruki, "admin", "agent", "request", b.hashExactIdentifier("admin-agent-owner", userID))
}

// BuildAdminAgentReplyKey counts the replies to tickets that the support agent
// sends for one administrator in one window.
func (b KeyBuilder) BuildAdminAgentReplyKey(window, userID string) string {
	return buildKey(KeyPrefixHaruki, "admin", "agent", "reply", window, b.hashExactIdentifier("admin-agent-owner", userID))
}

// BuildAdminAgentBatchKey holds what one token has checked under checkID, which
// may be anything that the support agent sends.
func (b KeyBuilder) BuildAdminAgentBatchKey(tokenID, checkID string) string {
	return buildKey(KeyPrefixHaruki, "admin", "agent", "batch", tokenID, b.hashExactIdentifier("admin-agent-check", checkID))
}

func BuildUploadIngressRateLimitKey(windowUnix int64, bucket string) string {
	return buildKey(
		KeyPrefixHaruki,
		KeyModuleRateLimit,
		KeyActionUploadIngress,
		strconv.FormatInt(windowUnix, 10),
		bucket,
	)
}

// BuildUploadRefusalKey counts the refused uploads of one kind, by one user (or
// "" where the entrance knows none) for one game account and data type.
func BuildUploadRefusalKey(kind, method, actorUserID, server, gameUserID, dataType string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleUpload, "refused", kind, method, actorUserID, server, gameUserID, dataType)
}

// BuildBotSecurityIngestRateLimitKey counts bot security alerts accepted
// from one caller address in one fixed window.
func BuildBotSecurityIngestRateLimitKey(windowUnix int64, clientIP string) string {
	return buildKey(
		KeyPrefixHaruki,
		KeyModuleRateLimit,
		KeyActionBotSecurityIngest,
		strconv.FormatInt(windowUnix, 10),
		KeyDimensionIP,
		clientIP,
	)
}

// BuildOAuth2LogoutRateLimitKey counts requests to the anonymous logout
// endpoints from one caller address in one fixed window.
func BuildOAuth2LogoutRateLimitKey(windowUnix int64, clientIP string) string {
	return buildKey(
		KeyPrefixHaruki,
		KeyModuleRateLimit,
		KeyActionOAuth2Logout,
		strconv.FormatInt(windowUnix, 10),
		KeyDimensionIP,
		clientIP,
	)
}

// BuildInternalUploadRateLimitKey counts internal uploads accepted from one
// caller address in one fixed window.
func BuildInternalUploadRateLimitKey(windowUnix int64, clientIP string) string {
	return buildKey(
		KeyPrefixHaruki,
		KeyModuleRateLimit,
		KeyActionInternalUpload,
		strconv.FormatInt(windowUnix, 10),
		KeyDimensionIP,
		clientIP,
	)
}

func BuildIOSUploadChunkMetaKey(uploadKey string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleUpload, KeyActionIOS, KeyActionChunkMeta, uploadKey)
}

// BuildIOSUploadChunkIndexKey addresses the hash of chunk index -> stored
// length for one chunked upload; the chunk bodies live under
// BuildIOSUploadChunkPartKey.
func BuildIOSUploadChunkIndexKey(uploadKey string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleUpload, KeyActionIOS, KeyActionChunkIndex, uploadKey)
}

// BuildIOSUploadChunkPartKey addresses one chunk body. The index is the last
// segment, so an upload ID containing ':' cannot collide with another chunk.
func BuildIOSUploadChunkPartKey(uploadKey string, chunkIndex int) string {
	return buildKey(KeyPrefixHaruki, KeyModuleUpload, KeyActionIOS, KeyActionChunkPart, uploadKey, strconv.Itoa(chunkIndex))
}

func BuildIOSUploadChunkClaimKey(uploadKey string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleUpload, KeyActionIOS, KeyActionChunkClaim, uploadKey)
}

// BuildSekaiAPIProfileCacheKey addresses the short-lived cache of one game
// account's Sekai API profile. It is keyed only by what the upstream call is
// keyed by (server + game UID): the profile is the same for every authorized
// viewer, so access must be checked before the cache is read.
func BuildSekaiAPIProfileCacheKey(server, gameUserID string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleSekaiAPI, KeyActionProfile, server, gameUserID)
}

func BuildRuntimeConfigKey() string {
	return buildKey(KeyPrefixHaruki, KeyModuleConfig, KeyActionRuntime)
}

// BuildRuntimeConfigVersionKey keeps the monotonic version when the runtime
// snapshot key is recreated.
func BuildRuntimeConfigVersionKey() string {
	return buildKey(KeyPrefixHaruki, KeyModuleConfig, KeyActionRuntime, "version")
}

func BuildMysekaiBirthdayMonitorKey(server, gameUserID string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleMysekaiBirthday, KeyActionMonitor, strings.TrimSpace(server), strings.TrimSpace(gameUserID))
}

func BuildMysekaiBirthdaySubscriptionKey(subscriptionID string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleMysekaiBirthday, KeyActionSubscription, strings.TrimSpace(subscriptionID))
}

func BuildMysekaiBirthdayEventKey(subscriptionID, subscriptionVersion, eventID string) string {
	return buildKey(
		KeyPrefixHaruki,
		KeyModuleMysekaiBirthday,
		KeyActionEvent,
		strings.TrimSpace(subscriptionID),
		strings.TrimSpace(subscriptionVersion),
		strings.TrimSpace(eventID),
	)
}

func MysekaiBirthdayEventPrefix() string {
	return buildKey(KeyPrefixHaruki, KeyModuleMysekaiBirthday, KeyActionEvent, "")
}

// Device-flow keys never carry a raw user code, wrapped device code or flow
// handle: each such value appears only as hashExactIdentifier(domain, value).
// The flow ID is a server-side random identifier and is used as is.

// BuildOAuth2DeviceFlowKey is the flow HASH haruki:oauth2-device:flow:{fid}.
func (b KeyBuilder) BuildOAuth2DeviceFlowKey(flowID string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleOAuth2Device, "flow", flowID)
}

// BuildOAuth2DeviceCodeIndexKey maps a wrapped device code (hdc_…) to its flow.
func (b KeyBuilder) BuildOAuth2DeviceCodeIndexKey(wrappedDeviceCode string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleOAuth2Device, "dc", b.hashExactIdentifier("dc", wrappedDeviceCode))
}

// BuildOAuth2DeviceUserCodeIndexKey maps a normalized user code to its flow.
func (b KeyBuilder) BuildOAuth2DeviceUserCodeIndexKey(normalizedUserCode string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleOAuth2Device, "uc", b.hashExactIdentifier("uc", normalizedUserCode))
}

// BuildOAuth2DeviceOwnedUserCodeIndexKey resolves only an account's prior claims.
func (b KeyBuilder) BuildOAuth2DeviceOwnedUserCodeIndexKey(userID, normalizedUserCode string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleOAuth2Device, "owned-uc", b.hashExactIdentifier("owned-uc", userID+"\x00"+normalizedUserCode))
}

// BuildOAuth2DeviceFlowHandleIndexKey maps a browser flow handle (dfh_…) to its flow.
func (b KeyBuilder) BuildOAuth2DeviceFlowHandleIndexKey(flowHandle string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleOAuth2Device, "fh", b.hashExactIdentifier("fh", flowHandle))
}

// BuildOAuth2DeviceUnredeemedKey is the ZSET of flows that recorded a consent
// request ID but have not handed out tokens (member fid, score exp in ms).
func (b KeyBuilder) BuildOAuth2DeviceUnredeemedKey() string {
	return buildKey(KeyPrefixHaruki, KeyModuleOAuth2Device, "unredeemed")
}

// BuildOAuth2DeviceConsentRequestKey keeps the consent request ID of an
// unredeemed flow (STRING haruki:oauth2-device:crid:{fid}) beyond the flow
// HASH, so the reaper can still revoke the consent after the flow expired.
func (b KeyBuilder) BuildOAuth2DeviceConsentRequestKey(flowID string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleOAuth2Device, "crid", flowID)
}

func (b KeyBuilder) BuildOAuth2DeviceAuthAttemptUnknownClientKey() string {
	return b.oauth2DeviceRateLimitKey("auth-attempt", "unknown-client")
}

func (b KeyBuilder) BuildOAuth2DeviceAuthAttemptClientKey(clientID string) string {
	return b.oauth2DeviceRateLimitKey("auth-attempt", "client", b.hashExactIdentifier("cid", clientID))
}

// BuildOAuth2DeviceAuthIssuedPoolKey is the global issuance pool of one client
// type ("public" or "confidential").
func (b KeyBuilder) BuildOAuth2DeviceAuthIssuedPoolKey(clientType string) string {
	return b.oauth2DeviceRateLimitKey("auth-issued", "global", clientType)
}

func (b KeyBuilder) BuildOAuth2DeviceAuthIssuedClientKey(clientID string) string {
	return b.oauth2DeviceRateLimitKey("auth-issued", "client", b.hashExactIdentifier("cid", clientID))
}

func (b KeyBuilder) BuildOAuth2DeviceLookupUserKey(userID string) string {
	return b.oauth2DeviceRateLimitKey("lookup", "user", b.hashExactIdentifier("uid", userID))
}

func (b KeyBuilder) BuildOAuth2DeviceLookupFailUserKey(userID string) string {
	return b.oauth2DeviceRateLimitKey("lookup-fail", "user", b.hashExactIdentifier("uid", userID))
}

func (b KeyBuilder) BuildOAuth2DeviceLookupFailUserDayKey(userID string) string {
	return b.oauth2DeviceRateLimitKey("lookup-fail", "user-day", b.hashExactIdentifier("uid", userID))
}

func (b KeyBuilder) BuildOAuth2DeviceLookupFailGlobalKey() string {
	return b.oauth2DeviceRateLimitKey("lookup-fail", "global")
}

func (b KeyBuilder) BuildOAuth2DeviceDecisionUserDayKey(userID string) string {
	return b.oauth2DeviceRateLimitKey("decision", "user-day", b.hashExactIdentifier("uid", userID))
}

// HashOAuth2DeviceIdentifier is hashExactIdentifier for values a device flow
// stores rather than keys on, such as the user-code hash kept in the flow.
func (b KeyBuilder) HashOAuth2DeviceIdentifier(domain, raw string) string {
	return b.hashExactIdentifier(domain, raw)
}

func (b KeyBuilder) oauth2DeviceRateLimitKey(parts ...string) string {
	return buildKey(append([]string{KeyPrefixHaruki, KeyModuleRateLimit, KeyActionOAuth2Device}, parts...)...)
}

func buildKey(parts ...string) string {
	return strings.Join(parts, ":")
}

func (b KeyBuilder) hashNormalizedIdentifier(raw string) string {
	normalized := strings.ToLower(strings.TrimSpace(raw))
	if secret := strings.TrimSpace(b.identifierHashSecret); secret != "" {
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = mac.Write([]byte(normalized))
		return hex.EncodeToString(mac.Sum(nil))
	}
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:])
}

// hashExactIdentifier is hex(HMAC-SHA256(secret, domain+"\x00"+raw)). Unlike
// hashNormalizedIdentifier it neither trims nor lowercases: wrapped device codes
// are case-sensitive. The domain separates identifier kinds that could
// otherwise share a value. The secret-less SHA-256 fallback only serves tests
// and tools; startup refuses an enabled device flow without a secret.
func (b KeyBuilder) hashExactIdentifier(domain, raw string) string {
	message := domain + "\x00" + raw
	if secret := strings.TrimSpace(b.identifierHashSecret); secret != "" {
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = mac.Write([]byte(message))
		return hex.EncodeToString(mac.Sum(nil))
	}
	sum := sha256.Sum256([]byte(message))
	return hex.EncodeToString(sum[:])
}
