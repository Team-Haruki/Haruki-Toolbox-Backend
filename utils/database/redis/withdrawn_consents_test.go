package redis

import (
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
)

func TestWithdrawnConsents(t *testing.T) {
	server := miniredis.RunT(t)
	client := goredis.NewClient(&goredis.Options{Addr: server.Addr()})
	defer client.Close()
	manager := &HarukiRedisManager{Redis: client}
	ctx := t.Context()
	start := time.UnixMilli(1_800_000_000_000)
	if err := manager.MarkConsentsWithdrawn(ctx, "", "", "", start); err == nil {
		t.Error("a withdrawal of nothing was recorded")
	}
	marks := []struct{ subject, client, consent string }{
		{"user-1", "", ""}, {"", "app-1", ""}, {"user-2", "app-2", ""}, {"", "", "consent-1"},
	}
	for i, m := range marks {
		if err := manager.MarkConsentsWithdrawn(ctx, m.subject, m.client, m.consent, start.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, subject, client, consent string
		want                           time.Time
	}{
		{"all of a user", "user-1", "app-9", "consent-9", start},
		{"all of an application", "user-9", "app-1", "consent-9", start.Add(time.Second)},
		{"a user's for one application", "user-2", "app-2", "consent-9", start.Add(2 * time.Second)},
		{"the same user, another application", "user-2", "app-9", "consent-9", time.Time{}},
		{"the same application, another user", "user-9", "app-2", "consent-9", time.Time{}},
		{"a single one", "user-9", "app-9", "consent-1", start.Add(3 * time.Second)},
		{"the latest of several", "user-1", "app-1", "consent-1", start.Add(3 * time.Second)},
		{"none is named", "", "", "", time.Time{}},
	} {
		if got, err := manager.ConsentsWithdrawnAt(ctx, tc.subject, tc.client, tc.consent); err != nil || !got.Equal(tc.want) {
			t.Errorf("%s: %v, %v; want %v", tc.name, got, err, tc.want)
		}
	}

	key := manager.KeyBuilder().BuildWithdrawnConsentKey("user-1", "", "")
	if ttl := server.TTL(key); ttl != withdrawnConsentTTL {
		t.Errorf("the record lasts %s, want %s", ttl, withdrawnConsentTTL)
	}
	if err := server.Set(key, "not a time"); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.ConsentsWithdrawnAt(ctx, "user-1", "", ""); err == nil {
		t.Error("an unreadable record passes for none")
	}
	server.Close()
	if _, err := manager.ConsentsWithdrawnAt(ctx, "user-2", "app-2", ""); err == nil {
		t.Error("a failed look passes for no withdrawal")
	}
}
