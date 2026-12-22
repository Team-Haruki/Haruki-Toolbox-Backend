package upload

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	cfg "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	schema "github.com/Team-Haruki/Haruki-Toolbox-Backend/ent/toolbox/schema"
	api "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	_ "github.com/mattn/go-sqlite3"
)

func uploadDeliveryBinding(t *testing.T, h *DataHandler) api.HarukiToolboxGameAccountPrivacySettings {
	t.Helper()
	db := enttest.Open(t, "sqlite3", fmt.Sprintf("file:%s?mode=memory&cache=shared&_fk=1", t.Name()))
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.User.Create().SetID("owner").SetName("Owner").SetEmail("owner@example.com").Save(t.Context()); err != nil {
		t.Fatal(err)
	}
	suite := &schema.SuiteDataPrivacySettings{AllowSakura: true, AllowPublicApi: true}
	binding, err := db.GameAccountBinding.Create().SetUserID("owner").SetGameUserID("123").SetServer("jp").SetVerified(true).SetSuite(suite).Save(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	h.DBManager = &database.HarukiToolboxDBManager{DB: db}
	return api.HarukiToolboxGameAccountPrivacySettings{BindingID: binding.ID, OwnerID: "owner", Suite: suite}
}

// Uploads return at once however slow a provider is. What waits has its own copy
// of the upload, and is delivered in the end.
func TestFanoutSlowProviderHoldsUpNoUpload(t *testing.T) {
	entered := make(chan struct{}, 6)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	var deliveries atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		<-release
		body, err := io.ReadAll(r.Body)
		if err != nil || len(body) != (1<<20) || !bytes.Equal(body, bytes.Repeat([]byte{0x41}, 1<<20)) {
			t.Error("copied payload changed or truncated")
		}
		deliveries.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	group := background.NewTaskGroup(func(name string, recovered any) { t.Errorf("task %s panicked: %v", name, recovered) })
	defer func() { _ = group.Shutdown(context.Background()) }()
	defer unblock()
	h := &DataHandler{BackgroundTasks: group, Logger: testLogger(), Fanout: NewFanout(), DataSync: NewDataSyncConfig(cfg.ThirdPartyDataProviderConfig{EndpointSakura: server.URL})}
	settings := uploadDeliveryBinding(t, h)
	raw := bytes.Repeat([]byte{0x41}, 1<<20)
	for range 6 {
		id := int64(123)
		h.RunUploadFanout(raw, nil, utils.SupportedDataUploadServerJP, utils.UploadDataTypeSuite, &id, settings, false, func() {})
	}
	clear(raw) // The HTTP body is reused as soon as the handler has returned.
	for range 4 {
		<-entered
	}
	if st := h.Fanout.Stats().DataSync; st.Active != 4 || st.ActiveBytes != 4<<20 || st.Waiting != 2 || st.WaitingBytes != 2<<20 {
		t.Fatalf("unexpected admitted work: %+v", st)
	}
	h.Fanout.sync.mu.Lock()
	for _, p := range h.Fanout.sync.queue {
		if p.owner != settings.OwnerID {
			t.Errorf("a push counts for %q, want the owner of the account", p.owner)
		}
	}
	h.Fanout.sync.mu.Unlock()
	unblock()
	if err := group.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if deliveries.Load() != 6 {
		t.Fatalf("delivered %d of 6", deliveries.Load())
	}
	if st := h.Fanout.Stats().DataSync; st.Active != 0 || st.Waiting != 0 || st.ActiveBytes != 0 || st.Completed != 6 || st.Dropped != 0 {
		t.Fatalf("capacity leaked after drain: %+v", st)
	}
}

type countingWebhookAuthorizer struct{ asked atomic.Int32 }

func (*countingWebhookAuthorizer) Enabled() bool { return true }
func (a *countingWebhookAuthorizer) AuthorizedClientIDs(context.Context, string, *string) ([]string, error) {
	a.asked.Add(1)
	return []string{"client"}, nil
}

// Webhooks are looked up in our own database before anything is queued, and
// before Hydra is asked for the owner's consents.
func TestFanoutQueuesWebhooksOnlyWhenOneIsRegistered(t *testing.T) {
	runner := &capturedHandlerRunner{accept: true}
	authorizer := &countingWebhookAuthorizer{}
	h := &DataHandler{BackgroundTasks: runner, Logger: testLogger(), Fanout: NewFanout(), OAuth2WebhookAuthorizer: authorizer, WebhookAllowed: func(context.Context) bool { return true }}
	settings := uploadDeliveryBinding(t, h)
	db := h.DBManager.DB
	upload := func(want int) {
		t.Helper()
		runner.tasks = nil
		id := int64(123)
		h.RunUploadFanout([]byte("raw"), nil, utils.SupportedDataUploadServerJP, utils.UploadDataTypeSuite, &id, settings, true, func() {})
		if len(runner.tasks) != want {
			t.Fatalf("queued %d pushes, want %d", len(runner.tasks), want)
		}
		for _, task := range runner.tasks {
			task()
		}
	}

	db.OAuth2ClientWebhookEndpoint.Create().SetID("off").SetClientID("client").SetCallbackURL("http://127.0.0.1/off").SetEnabled(false).ExecX(t.Context())
	db.WebhookEndpoint.Create().SetID("off").SetCredential("c").SetCallbackURL("http://127.0.0.1/off").SetEnabled(false).ExecX(t.Context())
	db.WebhookSubscription.Create().SetWebhookID("off").SetUserID("123").SetServer("jp").SetDataType("suite").ExecX(t.Context())
	upload(0)
	h.CallOAuth2Webhook(t.Context(), 123, utils.SupportedDataUploadServerJP, utils.UploadDataTypeSuite)
	if asked := authorizer.asked.Load(); asked != 0 {
		t.Fatalf("Hydra was asked %d times without a registered callback", asked)
	}

	db.WebhookEndpoint.UpdateOneID("off").SetEnabled(true).ExecX(t.Context())
	upload(1)
	if asked := authorizer.asked.Load(); asked != 0 {
		t.Fatalf("Hydra was asked %d times for a subscriber webhook", asked)
	}
	db.OAuth2ClientWebhookEndpoint.UpdateOneID("off").SetEnabled(true).ExecX(t.Context())
	upload(1)
	if asked := authorizer.asked.Load(); asked != 1 {
		t.Fatalf("Hydra was asked %d times, want 1", asked)
	}

	// The grants of a banned owner stay valid, so the ban itself has to keep the
	// applications from hearing of the upload.
	db.User.UpdateOneID("owner").SetBanned(true).ExecX(t.Context())
	h.CallOAuth2Webhook(t.Context(), 123, utils.SupportedDataUploadServerJP, utils.UploadDataTypeSuite)
	if asked := authorizer.asked.Load(); asked != 1 {
		t.Fatal("the applications of a banned owner were looked up")
	}

	// A database that cannot answer does not lose the push.
	_ = db.Close()
	upload(1)
}

func TestFanoutRechecksSharingAfterProviderLookup(t *testing.T) {
	var checked, delivered atomic.Bool
	const gameID = int64(123)
	runner := &capturedHandlerRunner{accept: true}
	h := &DataHandler{BackgroundTasks: runner, Logger: testLogger(), Fanout: NewFanout()}
	settings := uploadDeliveryBinding(t, h)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/check" {
			delivered.Store(true)
			return
		}
		checked.Store(true)
		if err := h.DBManager.DB.GameAccountBinding.UpdateOneID(settings.BindingID).SetSuite(&schema.SuiteDataPrivacySettings{}).Exec(r.Context()); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(server.Close)
	h.DataSync = NewDataSyncConfig(cfg.ThirdPartyDataProviderConfig{
		EndpointSakura: server.URL + "/deliver", CheckEnabledSakura: true, CheckURLSakura: server.URL + "/check",
	})
	id := gameID
	h.RunUploadFanout([]byte("raw"), nil, utils.SupportedDataUploadServerJP, utils.UploadDataTypeSuite, &id, settings, true, func() {})
	if len(runner.tasks) != 1 {
		t.Fatal("fanout not queued")
	}
	runner.tasks[0]()
	if !checked.Load() || delivered.Load() {
		t.Fatalf("provider lookup = %t, delivery = %t", checked.Load(), delivered.Load())
	}
	if h.currentUploadPrivacy(t.Context(), settings, gameID, utils.SupportedDataUploadServerJP).AllowsPublicAPI(utils.UploadDataTypeSuite) {
		t.Fatal("the earlier public opt-in survived the privacy update")
	}
}

func TestWebhookCallbackRejectsCleartextCredentialAndRedactsItsURL(t *testing.T) {
	var logs bytes.Buffer
	h := &DataHandler{}
	h.Logger = harukiLogger.NewLogger("WebhookTest", "DEBUG", &logs)
	h.CallbackWebhookAPI(t.Context(), "http://127.0.0.1/callback?secret=local-fixture", "fixture-bearer")
	h.CallbackWebhookAPI(t.Context(), "http://192.0.2.1/callback?secret=public-fixture", "fixture-bearer")
	got := logs.String()
	if !strings.Contains(got, "URL validation failed") || !strings.Contains(got, "Webhook callback request failed") {
		t.Fatalf("did not reject both callbacks: %s", got)
	}
	for _, secret := range []string{"local-fixture", "public-fixture", "fixture-bearer"} {
		if strings.Contains(got, secret) {
			t.Error("callback error logged sensitive input")
		}
	}
}
