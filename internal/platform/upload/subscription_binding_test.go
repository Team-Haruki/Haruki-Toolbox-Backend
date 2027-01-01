package upload

import (
	"net/http"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"

	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
)

func birthdayMonitor(lifetime time.Duration) BirthdayMonitorMirror {
	return BirthdayMonitorMirror{
		SubscriptionID: "subscription-1", SubscriptionVersion: "v1", Region: "jp", UID: "123",
		MaterialIDs: []int{12}, NotifyEmpty: true, ExpiresAt: time.Now().Add(lifetime).Unix(),
	}
}

// A monitor registered for one owner's binding ends with it.
func TestBirthdayMonitorEndsWithItsBinding(t *testing.T) {
	bind := func(t *testing.T, db *postgresql.Client, owner string, verified bool) {
		t.Helper()
		db.GameAccountBinding.Create().SetUserID(owner).SetGameUserID("123").SetServer("jp").SetVerified(verified).ExecX(t.Context())
	}
	for _, tc := range []struct {
		name   string
		start  func(*testing.T, *postgresql.Client) // before the registration, on top of the owner's binding
		change func(*testing.T, *postgresql.Client)
		sent   bool
	}{
		{"unchanged", nil, func(*testing.T, *postgresql.Client) {}, true},
		{"another owner", nil, func(t *testing.T, db *postgresql.Client) {
			db.GameAccountBinding.Update().SetUserID("other").ExecX(t.Context())
		}, false},
		{"unbound", nil, func(t *testing.T, db *postgresql.Client) { db.GameAccountBinding.Delete().ExecX(t.Context()) }, false},
		{"bound again", nil, func(t *testing.T, db *postgresql.Client) {
			db.GameAccountBinding.Delete().ExecX(t.Context())
			bind(t, db, "other", true)
		}, false},
		{"banned", nil, func(t *testing.T, db *postgresql.Client) {
			db.User.UpdateOneID("owner").SetBanned(true).ExecX(t.Context())
		}, false},
		{"never bound", func(t *testing.T, db *postgresql.Client) { db.GameAccountBinding.Delete().ExecX(t.Context()) }, func(*testing.T, *postgresql.Client) {}, true},
		{"bound later", func(t *testing.T, db *postgresql.Client) { db.GameAccountBinding.Delete().ExecX(t.Context()) }, func(t *testing.T, db *postgresql.Client) {
			bind(t, db, "other", true)
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, server := newBirthdayMonitorEnv(t)
			db := h.DBManager.DB
			if tc.start != nil {
				tc.start(t, db)
			}
			monitor := birthdayMonitor(time.Hour)
			// The caller has no say in whose monitor it is.
			monitor.Binding = &BirthdayMonitorBinding{ID: 999, OwnerID: "someone"}
			if err := RegisterBirthdayMonitor(t.Context(), h.DBManager, monitor); err != nil {
				t.Fatal(err)
			}
			tc.change(t, db)
			h.processBirthdaySubscription(123, utils.SupportedDataUploadServerJP, map[string]any{})
			_, kept, err := GetBirthdayMonitorMirror(t.Context(), h.DBManager.Redis, "jp", "123")
			if err != nil {
				t.Fatal(err)
			}
			if sent := server.requests.Load() == 1; sent != tc.sent || kept != tc.sent {
				t.Fatalf("sent = %v, monitor kept = %v, want %v", sent, kept, tc.sent)
			}
		})
	}
}

func newBirthdayMonitorEnv(t *testing.T) (*DataHandler, *notifyTestServer) {
	t.Helper()
	server := newNotifyTestServer(t, respondWithStatuses(http.StatusOK))
	tasks := background.NewTaskGroup(nil)
	h := newNotifyTestHandler(server.URL, tasks, nil, &lockedBuffer{})
	uploadDeliveryBinding(t, h)
	h.DBManager.DB.User.Create().SetID("other").SetName("Other").SetEmail("other@example.com").ExecX(t.Context())
	client := goredis.NewClient(&goredis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = client.Close() })
	h.DBManager.Redis = &harukiRedis.HarukiRedisManager{Redis: client}
	return h, server
}

// A failed lookup decides nothing: this event is not sent and the monitor stays.
func TestBirthdayMonitorWaitsForTheDatabase(t *testing.T) {
	h, server := newBirthdayMonitorEnv(t)
	if err := RegisterBirthdayMonitor(t.Context(), h.DBManager, birthdayMonitor(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := h.DBManager.DB.Close(); err != nil {
		t.Fatal(err)
	}
	h.processBirthdaySubscription(123, utils.SupportedDataUploadServerJP, map[string]any{})
	if _, kept, err := GetBirthdayMonitorMirror(t.Context(), h.DBManager.Redis, "jp", "123"); server.requests.Load() != 0 || !kept || err != nil {
		t.Fatalf("requests = %d, kept = %v, %v", server.requests.Load(), kept, err)
	}
	if err := RegisterBirthdayMonitor(t.Context(), h.DBManager, birthdayMonitor(time.Hour)); err == nil {
		t.Fatal("registered without knowing the binding")
	}
}

func TestBirthdayMonitorLifetimeIsLimited(t *testing.T) {
	h, server := newBirthdayMonitorEnv(t)
	if err := RegisterBirthdayMonitor(t.Context(), h.DBManager, birthdayMonitor(2*time.Hour)); err != nil {
		t.Fatalf("the longest monitor the bot asks for: %v", err)
	}
	if err := RegisterBirthdayMonitor(t.Context(), h.DBManager, birthdayMonitor(maxBirthdayMonitorLifetime+time.Minute)); err == nil {
		t.Fatal("a longer monitor was registered")
	}
	// Monitors that an earlier release registered name no binding. They go on
	// until they run out, unless that is out of reach.
	for lifetime, want := range map[time.Duration]bool{2 * time.Hour: true, 24 * 365 * time.Hour: false} {
		before := server.requests.Load()
		monitor := birthdayMonitor(lifetime)
		if err := h.DBManager.Redis.SetCache(t.Context(), harukiRedis.BuildMysekaiBirthdayMonitorKey("jp", "123"), monitor, time.Hour); err != nil {
			t.Fatal(err)
		}
		h.processBirthdaySubscription(123, utils.SupportedDataUploadServerJP, map[string]any{})
		if sent := server.requests.Load() == before+1; sent != want {
			t.Errorf("monitor of %s without a binding: sent = %v", lifetime, sent)
		}
	}
}
