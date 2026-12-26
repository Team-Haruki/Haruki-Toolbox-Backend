package redis

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
)

func newTestRedisManager(t *testing.T) (*HarukiRedisManager, *miniredis.Miniredis) {
	t.Helper()

	srv, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis.Run() error: %v", err)
	}
	t.Cleanup(func() {
		srv.Close()
	})

	client := goredis.NewClient(&goredis.Options{Addr: srv.Addr(), PipelinePoolSize: -1})
	t.Cleanup(func() {
		_ = client.Close()
	})

	return &HarukiRedisManager{Redis: client}, srv
}

func TestIncrementWithTTL(t *testing.T) {
	t.Parallel()

	manager, srv := newTestRedisManager(t)
	ctx := context.Background()
	key := "rate-limit:test-key"

	count, err := manager.IncrementWithTTL(ctx, key, 2*time.Second)
	if err != nil {
		t.Fatalf("IncrementWithTTL first call error: %v", err)
	}
	if count != 1 {
		t.Fatalf("first count = %d, want 1", count)
	}

	srv.FastForward(1 * time.Second)
	count, err = manager.IncrementWithTTL(ctx, key, 10*time.Second)
	if err != nil {
		t.Fatalf("IncrementWithTTL second call error: %v", err)
	}
	if count != 2 {
		t.Fatalf("second count = %d, want 2", count)
	}

	ttl := srv.TTL(key)
	if ttl > 2*time.Second {
		t.Fatalf("ttl was unexpectedly extended, ttl = %v", ttl)
	}
	if ttl <= 0 {
		t.Fatalf("ttl should remain positive, ttl = %v", ttl)
	}
}

func TestGiveBack(t *testing.T) {
	t.Parallel()

	manager, srv := newTestRedisManager(t)
	ctx := t.Context()
	key := "rate-limit:give-back"
	for range 2 {
		if _, err := manager.IncrementWithTTL(ctx, key, 2*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	if err := manager.GiveBack(ctx, key); err != nil {
		t.Fatal(err)
	}
	if got, _ := srv.Get(key); got != "1" || srv.TTL(key) <= 0 {
		t.Fatalf("given back: %q, ttl %v", got, srv.TTL(key))
	}
	// A counter that is gone must not come back without an end, or below zero.
	srv.FastForward(3 * time.Second)
	if err := manager.GiveBack(ctx, key); err != nil {
		t.Fatal(err)
	}
	if srv.Exists(key) {
		t.Fatal("an ended counter was started again")
	}
}

func TestDeleteCacheIfValueMatches(t *testing.T) {
	t.Parallel()

	manager, _ := newTestRedisManager(t)
	ctx := context.Background()
	key := "oauth2:code:test"

	if err := manager.Redis.Set(ctx, key, "payload-v1", time.Minute).Err(); err != nil {
		t.Fatalf("seed redis value error: %v", err)
	}

	deleted, err := manager.DeleteCacheIfValueMatches(ctx, key, "payload-v2")
	if err != nil {
		t.Fatalf("DeleteCacheIfValueMatches mismatch error: %v", err)
	}
	if deleted {
		t.Fatalf("expected mismatch to not delete value")
	}

	val, err := manager.Redis.Get(ctx, key).Result()
	if err != nil {
		t.Fatalf("redis get after mismatch error: %v", err)
	}
	if val != "payload-v1" {
		t.Fatalf("value after mismatch = %q, want payload-v1", val)
	}

	deleted, err = manager.DeleteCacheIfValueMatches(ctx, key, "payload-v1")
	if err != nil {
		t.Fatalf("DeleteCacheIfValueMatches match error: %v", err)
	}
	if !deleted {
		t.Fatalf("expected exact match to delete value")
	}

	exists, err := manager.Redis.Exists(ctx, key).Result()
	if err != nil {
		t.Fatalf("redis exists check error: %v", err)
	}
	if exists != 0 {
		t.Fatalf("expected key to be removed, exists = %d", exists)
	}
}

func TestReplaceCacheStringIfValueMatchesKeepsOriginalExpiry(t *testing.T) {
	t.Parallel()
	manager, srv := newTestRedisManager(t)
	ctx := t.Context()
	const key = "fixture:claim"
	if err := manager.SetCache(ctx, key, "current", time.Minute); err != nil {
		t.Fatal(err)
	}
	srv.FastForward(45 * time.Second)
	if swapped, err := manager.ReplaceCacheStringIfValueMatches(ctx, key, "different", "pending"); err != nil || swapped {
		t.Fatalf("unexpected claim for different value: %t, %v", swapped, err)
	}
	if swapped, err := manager.ReplaceCacheStringIfValueMatches(ctx, key, "current", "pending"); err != nil || !swapped {
		t.Fatalf("exact value was not claimed: %t, %v", swapped, err)
	}
	if ttl := srv.TTL(key); ttl != 15*time.Second {
		t.Fatalf("remaining TTL = %v, want 15s", ttl)
	}
	srv.FastForward(15 * time.Second)
	if swapped, err := manager.ReplaceCacheStringIfValueMatches(ctx, key, "pending", "current"); err != nil || swapped {
		t.Fatalf("expired claim was restored: %t, %v", swapped, err)
	}
}

func TestGetRawCache(t *testing.T) {
	t.Parallel()

	manager, _ := newTestRedisManager(t)
	ctx := context.Background()
	key := "oauth2:code:raw"

	got, found, err := manager.GetRawCache(ctx, key)
	if err != nil {
		t.Fatalf("GetRawCache missing key error: %v", err)
	}
	if found {
		t.Fatalf("expected missing key to return found=false, got %q", got)
	}

	if err := manager.Redis.Set(ctx, key, `{"code":"abc"}`, time.Minute).Err(); err != nil {
		t.Fatalf("seed redis value error: %v", err)
	}

	got, found, err = manager.GetRawCache(ctx, key)
	if err != nil {
		t.Fatalf("GetRawCache existing key error: %v", err)
	}
	if !found {
		t.Fatalf("expected found=true for existing key")
	}
	if got != `{"code":"abc"}` {
		t.Fatalf("GetRawCache value = %q, want %q", got, `{"code":"abc"}`)
	}
}

func TestClearCacheRemovesAllGameDataQueryVariants(t *testing.T) {
	t.Parallel()

	manager, _ := newTestRedisManager(t)
	ctx := context.Background()

	// Same data address with different surfaces, query hashes and generations
	// should all be invalidated.
	keys := []string{
		BuildVersionedGameDataCacheKey("public", "jp", "suite", 123, "", 1),
		BuildVersionedGameDataCacheKey("public", "jp", "suite", 123, "upload_time", 1) + ":a=digest",
		BuildVersionedGameDataCacheKey("private", "jp", "suite", 123, "userProfile", 2),
		BuildVersionedGameDataCacheKey("oauth2", "jp", "suite", 123, "userProfile,userGamedata", 2, "cn-6.4.0"),
	}
	for _, key := range keys {
		if err := manager.SetGameDataBodyCache(ctx, "jp", "suite", 123, key, "v", time.Minute); err != nil {
			t.Fatalf("seed redis value error: %v", err)
		}
	}

	untouched := []struct {
		server, dataType string
		userID           int64
	}{{"jp", "suite", 999}, {"en", "suite", 123}, {"jp", "mysekai", 123}}
	var untouchedKeys []string
	for _, doc := range untouched {
		key := BuildVersionedGameDataCacheKey("public", doc.server, doc.dataType, doc.userID, "userProfile", 1)
		untouchedKeys = append(untouchedKeys, key)
		if err := manager.SetGameDataBodyCache(ctx, doc.server, doc.dataType, doc.userID, key, "keep", time.Minute); err != nil {
			t.Fatalf("seed untouched redis value error: %v", err)
		}
	}

	if err := manager.ClearCache(ctx, "suite", "jp", 123); err != nil {
		t.Fatalf("ClearCache returned error: %v", err)
	}

	for _, key := range keys {
		exists, err := manager.Redis.Exists(ctx, key).Result()
		if err != nil {
			t.Fatalf("redis exists check error for %s: %v", key, err)
		}
		if exists != 0 {
			t.Fatalf("expected key %s to be removed", key)
		}
	}

	for _, key := range untouchedKeys {
		untouchedVal, err := manager.Redis.Get(ctx, key).Result()
		if err != nil {
			t.Fatalf("redis get untouched key error for %s: %v", key, err)
		}
		if untouchedVal != "keep" {
			t.Fatalf("untouched key %s value = %q, want %q", key, untouchedVal, "keep")
		}
	}
}

func TestClearUploadedGameDataCachesClearsMysekaiForBirthdayParty(t *testing.T) {
	t.Parallel()

	manager, _ := newTestRedisManager(t)
	ctx := context.Background()

	birthdayKey := BuildVersionedGameDataCacheKey("private", "jp", "mysekai_birthday_party", 123, "userMysekaiHarvestMaps", 1)
	mysekaiKey := BuildVersionedGameDataCacheKey("public", "jp", "mysekai", 123, "updatedResources", 1)
	suiteKey := BuildVersionedGameDataCacheKey("public", "jp", "suite", 123, "userProfile", 1)

	for _, seed := range []struct{ dataType, key string }{
		{"mysekai_birthday_party", birthdayKey}, {"mysekai", mysekaiKey}, {"suite", suiteKey},
	} {
		if err := manager.SetGameDataBodyCache(ctx, "jp", seed.dataType, 123, seed.key, "v", time.Minute); err != nil {
			t.Fatalf("seed redis value error: %v", err)
		}
	}

	if err := manager.ClearUploadedGameDataCaches(ctx, "mysekai_birthday_party", "jp", 123); err != nil {
		t.Fatalf("ClearUploadedGameDataCaches returned error: %v", err)
	}

	for _, key := range []string{birthdayKey, mysekaiKey} {
		exists, err := manager.Redis.Exists(ctx, key).Result()
		if err != nil {
			t.Fatalf("redis exists check error for %s: %v", key, err)
		}
		if exists != 0 {
			t.Fatalf("expected key %s to be removed", key)
		}
	}

	untouchedVal, err := manager.Redis.Get(ctx, suiteKey).Result()
	if err != nil {
		t.Fatalf("redis get untouched suite key error: %v", err)
	}
	if untouchedVal != "v" {
		t.Fatalf("suite key value = %q, want %q", untouchedVal, "v")
	}
}

func TestSetCachesAtomically(t *testing.T) {
	t.Parallel()

	manager, _ := newTestRedisManager(t)
	ctx := context.Background()

	items := []CacheItem{
		{Key: "batch:key:1", Value: "value-1"},
		{Key: "batch:key:2", Value: "value-2"},
		{Key: "batch:key:3", Value: 123},
	}
	if err := manager.SetCachesAtomically(ctx, items, time.Minute); err != nil {
		t.Fatalf("SetCachesAtomically error: %v", err)
	}

	var got1 string
	found, err := manager.GetCache(ctx, "batch:key:1", &got1)
	if err != nil {
		t.Fatalf("GetCache key1 error: %v", err)
	}
	if !found || got1 != "value-1" {
		t.Fatalf("key1 found/value = %v/%q, want true/value-1", found, got1)
	}

	var got2 string
	found, err = manager.GetCache(ctx, "batch:key:2", &got2)
	if err != nil {
		t.Fatalf("GetCache key2 error: %v", err)
	}
	if !found || got2 != "value-2" {
		t.Fatalf("key2 found/value = %v/%q, want true/value-2", found, got2)
	}

	var got3 int
	found, err = manager.GetCache(ctx, "batch:key:3", &got3)
	if err != nil {
		t.Fatalf("GetCache key3 error: %v", err)
	}
	if !found || got3 != 123 {
		t.Fatalf("key3 found/value = %v/%d, want true/123", found, got3)
	}
}

func TestRawCacheRoundTripPreservesJSONNumberBytes(t *testing.T) {
	t.Parallel()

	manager, _ := newTestRedisManager(t)
	ctx := context.Background()

	const payload = `{"userGamedata":{"userId":9223372036854775000,"userIdString":"9223372036854775000"}}`
	if err := manager.SetRawCache(ctx, "raw:game-data", payload, time.Minute); err != nil {
		t.Fatalf("SetRawCache error: %v", err)
	}
	got, found, err := manager.GetRawCache(ctx, "raw:game-data")
	if err != nil {
		t.Fatalf("GetRawCache error: %v", err)
	}
	if !found {
		t.Fatalf("expected raw cache to be found")
	}
	if got != payload {
		t.Fatalf("raw cache payload = %q, want %q", got, payload)
	}
}

func TestSetCachesAtomicallyMarshalFailureDoesNotWrite(t *testing.T) {
	t.Parallel()

	manager, _ := newTestRedisManager(t)
	ctx := context.Background()

	items := []CacheItem{
		{Key: "batch:ok", Value: "ok"},
		{Key: "batch:bad", Value: func() {}},
	}
	if err := manager.SetCachesAtomically(ctx, items, time.Minute); err == nil {
		t.Fatalf("SetCachesAtomically should fail for unsupported value")
	}

	exists, err := manager.Redis.Exists(ctx, "batch:ok", "batch:bad").Result()
	if err != nil {
		t.Fatalf("redis exists check error: %v", err)
	}
	if exists != 0 {
		t.Fatalf("expected no keys to be written on marshal failure, exists=%d", exists)
	}
}

func TestDeleteCacheIfValueMatchesLegacyJSONString(t *testing.T) {
	manager, _ := newTestRedisManager(t)
	// Native Sonic did not escape HTML or JavaScript separators. Old cached
	// strings must still match v2's serialization inside the atomic Lua compare.
	const expected = "<>&\u2028\u2029"
	raw := "\"" + expected + "\""
	if err := manager.Redis.Set(t.Context(), "legacy-json", raw, time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	deleted, err := manager.DeleteCacheIfValueMatches(t.Context(), "legacy-json", expected)
	if err != nil || !deleted {
		t.Fatalf("legacy cache compare: deleted=%v err=%v", deleted, err)
	}
}
