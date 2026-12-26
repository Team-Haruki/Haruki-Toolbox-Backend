package runtimeconfig

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
)

func newRuntimeConfigRedisStore(t *testing.T) (Store, *miniredis.Miniredis) {
	t.Helper()
	server, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis.Run() error: %v", err)
	}
	t.Cleanup(server.Close)

	client := goredis.NewClient(&goredis.Options{Addr: server.Addr()})
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Errorf("redis client close: %v", err)
		}
	})
	return NewRedisStore(&redis.HarukiRedisManager{Redis: client}), server
}

func TestRedisStoreAtomicallyMergesConcurrentServiceUpdates(t *testing.T) {
	store, server := newRuntimeConfigRedisStore(t)
	for i := 0; i < 100; i++ {
		server.Del(redis.BuildRuntimeConfigKey())
		first := New(Snapshot{}, store)
		second := New(Snapshot{}, store)
		token := "token"
		agent := "agent"

		start := make(chan struct{})
		errs := make(chan error, 2)
		var ready sync.WaitGroup
		ready.Add(2)
		go func() {
			ready.Done()
			<-start
			errs <- first.Update(t.Context(), Update{PrivateAPIToken: &token})
		}()
		go func() {
			ready.Done()
			<-start
			errs <- second.Update(t.Context(), Update{PrivateAPIUserAgent: &agent})
		}()
		ready.Wait()
		close(start)
		for range 2 {
			if err := <-errs; err != nil {
				t.Fatalf("iteration %d Update returned error: %v", i, err)
			}
		}

		raw, err := server.Get(redis.BuildRuntimeConfigKey())
		if err != nil {
			t.Fatalf("iteration %d read persisted snapshot: %v", i, err)
		}
		var got Snapshot
		if err := json.Unmarshal([]byte(raw), &got); err != nil {
			t.Fatalf("iteration %d decode persisted snapshot: %v", i, err)
		}
		if got.PrivateAPIToken != token || got.PrivateAPIUserAgent != agent {
			t.Fatalf("iteration %d lost a partial update: %#v", i, got)
		}
	}
}

func TestRedisStorePreservesSnapshotJSONContract(t *testing.T) {
	store, server := newRuntimeConfigRedisStore(t)
	token := "token"
	service := New(Snapshot{}, store)
	if err := service.Update(t.Context(), Update{PrivateAPIToken: &token}); err != nil {
		t.Fatalf("Update returned error: %v", err)
	}

	raw, err := server.Get(redis.BuildRuntimeConfigKey())
	if err != nil {
		t.Fatalf("read persisted snapshot: %v", err)
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal([]byte(raw), &fields); err != nil {
		t.Fatalf("decode persisted snapshot: %v", err)
	}
	wantFields := []string{
		"_version",
		"publicApiAllowedKeys",
		"privateApiToken",
		"privateApiUserAgent",
	}
	if string(fields["_version"]) != "1" {
		t.Fatalf("the first write did not version the legacy snapshot")
	}
	if len(fields) != len(wantFields) {
		t.Fatalf("persisted fields = %v, want exactly %v", fields, wantFields)
	}
	for _, field := range wantFields {
		if _, ok := fields[field]; !ok {
			t.Errorf("persisted snapshot missing field %q", field)
		}
	}
	if _, ok := fields["webhookEnabled"]; ok {
		t.Error("nil webhookEnabled must remain omitted")
	}

	enabled := false
	if err := service.Update(t.Context(), Update{WebhookEnabled: &enabled}); err != nil {
		t.Fatalf("Update webhookEnabled returned error: %v", err)
	}
	raw, err = server.Get(redis.BuildRuntimeConfigKey())
	if err != nil {
		t.Fatalf("read updated persisted snapshot: %v", err)
	}
	if err := json.Unmarshal([]byte(raw), &fields); err != nil {
		t.Fatalf("decode updated persisted snapshot: %v", err)
	}
	if len(fields) != len(wantFields)+1 {
		t.Fatalf("persisted field count with webhookEnabled = %d, want %d", len(fields), len(wantFields)+1)
	}
	if got := string(fields["webhookEnabled"]); got != "false" {
		t.Fatalf("webhookEnabled = %s, want false", got)
	}
}

func TestRedisStoreSeedsMissingRecordFromServiceSnapshot(t *testing.T) {
	store, _ := newRuntimeConfigRedisStore(t)
	service := New(Snapshot{
		PrivateAPIToken:     "startup-token",
		PrivateAPIUserAgent: "startup-agent",
	}, store)
	enabled := false
	if err := service.Update(t.Context(), Update{WebhookEnabled: &enabled}); err != nil {
		t.Fatalf("Update returned error: %v", err)
	}

	got, found, err := store.Load(t.Context())
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}
	if !found {
		t.Fatal("runtime snapshot was not persisted")
	}
	if got.PrivateAPIToken != "startup-token" ||
		got.PrivateAPIUserAgent != "startup-agent" ||
		got.WebhookEnabled == nil || *got.WebhookEnabled {
		t.Fatalf("persisted snapshot did not merge startup fallback: %#v", got)
	}
}

func TestRedisSnapshotRecreatedByNewReplicaKeepsVersionsMonotonic(t *testing.T) {
	store, redisServer := newRuntimeConfigRedisStore(t)
	initial := New(Snapshot{}, store)
	oldAgent := "retired-agent"
	firstToken := "first-token"
	if err := initial.Update(t.Context(), Update{PrivateAPIUserAgent: &oldAgent, PrivateAPIToken: &firstToken}); err != nil {
		t.Fatal(err)
	}
	oldToken := "old-token"
	if err := initial.Update(t.Context(), Update{PrivateAPIToken: &oldToken}); err != nil {
		t.Fatal(err)
	}

	redisServer.Del(redis.BuildRuntimeConfigKey())
	other := New(Snapshot{PrivateAPIUserAgent: "startup-agent", PrivateAPIToken: "startup-token"}, store)
	for _, service := range []*Service{initial, other} {
		if snapshot, err := service.CurrentForAuthentication(t.Context()); !errors.Is(err, errMissingRuntimeConfiguration) || snapshot.PrivateAPIToken != "" || snapshot.PrivateAPIUserAgent != "" {
			t.Fatal("a missing distributed snapshot fell back to credentials")
		}
	}
	newToken := "new-token"
	if err := other.Update(t.Context(), Update{PrivateAPIToken: &newToken}); err != nil {
		t.Fatal(err)
	}
	for _, service := range []*Service{initial, other} {
		snapshot, err := service.CurrentForAuthentication(t.Context())
		if err != nil || snapshot.Version != 3 || snapshot.PrivateAPIToken != newToken || snapshot.PrivateAPIUserAgent == oldAgent {
			t.Fatalf("recreated config did not advance or kept old credentials, version=%d err=%v", snapshot.Version, err)
		}
	}
}

func TestRedisStoreRejectsRestoredSnapshotBelowVersionCounter(t *testing.T) {
	store, redisServer := newRuntimeConfigRedisStore(t)
	redisServer.Set(redis.BuildRuntimeConfigKey(), `{"_version":3,"privateApiToken":"retired-token"}`)
	redisServer.Set(redis.BuildRuntimeConfigVersionKey(), "4")
	service := New(Snapshot{}, store)
	if snapshot, err := service.CurrentForAuthentication(t.Context()); !errors.Is(err, errRuntimeConfigVersionRegressed) || snapshot.PrivateAPIToken != "" {
		t.Fatal("restored Redis data supplied an old token")
	}
	agent := "new-agent"
	if err := service.Update(t.Context(), Update{PrivateAPIUserAgent: &agent}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := service.CurrentForAuthentication(t.Context())
	if err != nil || snapshot.Version != 5 || snapshot.PrivateAPIUserAgent != agent || snapshot.PrivateAPIToken != "" {
		t.Fatalf("config recovery did not advance or kept a retired token, version=%d err=%v", snapshot.Version, err)
	}
}

func TestRedisStoreDecodeFailureDoesNotPublishLocalSnapshot(t *testing.T) {
	store, server := newRuntimeConfigRedisStore(t)
	server.Set(redis.BuildRuntimeConfigKey(), "{invalid")
	service := New(Snapshot{PrivateAPIToken: "local-token"}, store)
	token := "new-token"
	if err := service.Update(t.Context(), Update{PrivateAPIToken: &token}); err == nil {
		t.Fatal("Update should fail for an invalid persisted snapshot")
	}
	if got := service.localSnapshot().PrivateAPIToken; got != "local-token" {
		t.Fatalf("failed update published local token %q", got)
	}
}

// A snapshot stored by an older backend still holds the shared-key HarukiProxy
// settings and the key that signed webhook tokens. They are not read, and the
// next update writes the snapshot back without them, so the stored keys are gone
// after one runtime config change.
func TestRedisStoreDropsRetiredSettings(t *testing.T) {
	store, server := newRuntimeConfigRedisStore(t)
	server.Set(redis.BuildRuntimeConfigKey(), `{"publicApiAllowedKeys":["a"],"privateApiToken":"kept","harukiProxyUserAgent":"HarukiProxy","harukiProxyVersion":"v1.7.0","harukiProxySecret":"retired-secret","harukiProxyUnpackKey":"retired-key","webhookJwtSecret":"retired-signer"}`)
	enabled := true
	if _, err := store.Apply(t.Context(), Update{WebhookEnabled: &enabled}, Snapshot{}); err != nil {
		t.Fatalf("Apply returned error: %v", err)
	}
	stored, err := server.Get(redis.BuildRuntimeConfigKey())
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"harukiProxy", "webhookJwtSecret", "retired-"} {
		if strings.Contains(stored, field) {
			t.Fatalf("rewritten snapshot still holds %q: %s", field, stored)
		}
	}
	if !strings.Contains(stored, `"privateApiToken":"kept"`) {
		t.Fatalf("rewritten snapshot lost a current setting: %s", stored)
	}
}
