package redis

import (
	"context"
	"fmt"
	"strconv"
	"time"
)

// withdrawnConsentTTL is longer than a consent can be on its way: Hydra takes
// the last step of an authorization until 30 minutes after its start, and the
// code that it answers with for 10 minutes more.
const withdrawnConsentTTL = time.Hour

// BuildWithdrawnConsentKey names the consents of a subject, of a client, of
// both, or a single one by its request ID. The parts that do not matter are empty.
func (b KeyBuilder) BuildWithdrawnConsentKey(subject, clientID, consentRequestID string) string {
	return buildKey(KeyPrefixHaruki, KeyModuleOAuth2Consent, "withdrawn",
		b.hashExactIdentifier("withdrawn-consent", subject+"\x00"+clientID+"\x00"+consentRequestID))
}

// MarkConsentsWithdrawn records that the consents named by the parts that are
// not empty were withdrawn at this moment, for those whose code is still on its
// way to the client.
func (r *HarukiRedisManager) MarkConsentsWithdrawn(ctx context.Context, subject, clientID, consentRequestID string, at time.Time) error {
	if subject == "" && clientID == "" && consentRequestID == "" {
		return fmt.Errorf("no consent is named")
	}
	return r.Redis.Set(ctx, r.KeyBuilder().BuildWithdrawnConsentKey(subject, clientID, consentRequestID), at.UnixMilli(), withdrawnConsentTTL).Err()
}

// ConsentsWithdrawnAt returns the latest moment at which a consent like this one
// was withdrawn, on its own or with others, and the zero time if none was.
func (r *HarukiRedisManager) ConsentsWithdrawnAt(ctx context.Context, subject, clientID, consentRequestID string) (time.Time, error) {
	keys := r.KeyBuilder()
	names := make([]string, 0, 4)
	if subject != "" {
		names = append(names, keys.BuildWithdrawnConsentKey(subject, "", ""))
	}
	if clientID != "" {
		names = append(names, keys.BuildWithdrawnConsentKey("", clientID, ""))
	}
	if subject != "" && clientID != "" {
		names = append(names, keys.BuildWithdrawnConsentKey(subject, clientID, ""))
	}
	if consentRequestID != "" {
		names = append(names, keys.BuildWithdrawnConsentKey("", "", consentRequestID))
	}
	if len(names) == 0 {
		return time.Time{}, nil
	}
	values, err := r.Redis.MGet(ctx, names...).Result()
	if err != nil {
		return time.Time{}, err
	}
	latest := int64(0)
	for _, value := range values {
		text, ok := value.(string)
		if !ok {
			continue // no such mark
		}
		at, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return time.Time{}, fmt.Errorf("a withdrawn consent has no time: %w", err)
		}
		latest = max(latest, at)
	}
	if latest == 0 {
		return time.Time{}, nil
	}
	return time.UnixMilli(latest), nil
}
