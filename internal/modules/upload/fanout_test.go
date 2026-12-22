package upload

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	config "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/ent/toolbox/schema"
	platform "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/upload"
	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/uploadlog"
)

// slowReceivers hold every push until the test releases them.
type slowReceivers struct {
	release  chan struct{}
	unblock  func()
	provider *httptest.Server
	synced   atomic.Int32
	asked    atomic.Int32
}

func (*slowReceivers) Enabled() bool { return true }

// AuthorizedClientIDs stands for a webhook receiver that does not answer: the
// callback itself cannot go to a test server on a loopback address.
func (r *slowReceivers) AuthorizedClientIDs(context.Context, string, *string) ([]string, error) {
	<-r.release
	r.asked.Add(1)
	return nil, nil
}

type fanoutTestEnv struct {
	*internalUploadTestEnv
	receivers *slowReceivers
	group     *background.TaskGroup
}

// newFanoutTestEnv serves one bound account of the jp server, 123, whose uploads
// are stored nowhere but answered and pushed on as usual.
func newFanoutTestEnv(t *testing.T, slowProvider, slowWebhook bool) *fanoutTestEnv {
	t.Helper()
	previous := persistUpload
	persistUpload = func(*platform.DataHandler, context.Context, map[string]any, harukiUtils.SupportedDataUploadServer, harukiUtils.UploadDataType, *int64) error {
		return nil
	}
	t.Cleanup(func() { persistUpload = previous })

	r := &slowReceivers{release: make(chan struct{})}
	r.unblock = sync.OnceFunc(func() { close(r.release) })
	r.provider = httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		if slowProvider {
			<-r.release
		}
		_, _ = io.Copy(io.Discard, req.Body)
		r.synced.Add(1)
	}))
	t.Cleanup(r.provider.Close)

	env := &fanoutTestEnv{internalUploadTestEnv: newInternalUploadTestEnv(t, true), receivers: r}
	env.group = background.NewTaskGroup(func(name string, recovered any) { t.Errorf("task %s panicked: %v", name, recovered) })
	t.Cleanup(func() { _ = env.group.Shutdown(context.Background()) })
	t.Cleanup(r.unblock)
	env.deps.BackgroundTasks = env.group
	env.deps.Fanout = platform.NewFanout()
	env.deps.DataSync = platform.NewDataSyncConfig(config.ThirdPartyDataProviderConfig{EndpointSakura: r.provider.URL})

	owner := env.db.User.Create().SetID("owner").SetName("owner").SetEmail("owner@example.test").SaveX(t.Context())
	env.db.GameAccountBinding.Create().SetServer("jp").SetGameUserID("123").SetVerified(true).SetUser(owner).
		SetSuite(&schema.SuiteDataPrivacySettings{AllowSakura: true, AllowPublicApi: true}).ExecX(t.Context())
	if slowWebhook {
		env.deps.OAuth2WebhookAuthorizer = r
		env.db.OAuth2ClientWebhookEndpoint.Create().SetID("hook").SetClientID("client").SetCallbackURL("https://client.example.test").ExecX(t.Context())
	}
	return env
}

// within fails the test when fn does not return although the receivers are still
// blocked; the limit only ends a test that would hang.
func (env *fanoutTestEnv) within(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		env.receivers.unblock()
		<-done
		t.Fatalf("%s waited for a receiver", what)
	}
}

func (env *fanoutTestEnv) suite(t *testing.T) []byte {
	t.Helper()
	payload, err := env.deps.ServerCryptor.Pack(map[string]any{"userProfile": map[string]any{"userId": 123}}, "jp")
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func (env *fanoutTestEnv) upload(t *testing.T, deps Dependencies, payload []byte) {
	game := int64(123)
	if _, err := HandleUpload(t.Context(), payload, "jp", "suite", &game, nil, env.helper, deps, harukiUtils.UploadMethodInternal); err != nil {
		t.Errorf("upload: %v", err)
	}
}

// More uploads than there are places for uploads and for pushes are answered
// while no receiver has answered a single push. They are all pushed in the end.
func TestSlowReceiversHoldUpNoUpload(t *testing.T) {
	const uploads = 14
	for _, tc := range []struct {
		name                   string
		slowProvider, slowHook bool
		lane                   func(platform.FanoutStats) platform.LaneStats
	}{
		{"data provider", true, false, func(st platform.FanoutStats) platform.LaneStats { return st.DataSync }},
		{"webhook receiver", false, true, func(st platform.FanoutStats) platform.LaneStats { return st.Webhook }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newFanoutTestEnv(t, tc.slowProvider, tc.slowHook)
			payload := env.suite(t)
			env.within(t, "an upload", func() {
				for range uploads {
					env.upload(t, env.deps, payload)
				}
			})
			if len(uploadSemaphore) != 0 {
				t.Fatalf("%d upload places are held", len(uploadSemaphore))
			}
			if lane := tc.lane(env.deps.Fanout.Stats()); lane.Active != min(uploads, lane.MaxActive) || lane.Active+lane.Waiting != uploads {
				t.Fatalf("lane = %+v", lane)
			}
			if !tc.slowProvider {
				// The slow receivers do not keep the provider waiting.
				waitFor(t, func() bool { return env.receivers.synced.Load() == uploads })
			}
			env.receivers.unblock()
			if err := env.group.Shutdown(t.Context()); err != nil {
				t.Fatal(err)
			}
			st := env.deps.Fanout.Stats()
			if lane := tc.lane(st); lane.Completed != uploads || st.DataSync.Dropped+st.Webhook.Dropped != 0 {
				t.Fatalf("stats = %+v", st)
			}
			if env.receivers.synced.Load() != uploads || tc.slowHook && env.receivers.asked.Load() != uploads {
				t.Fatalf("synced %d, asked %d of %d", env.receivers.synced.Load(), env.receivers.asked.Load(), uploads)
			}
		})
	}
}

// An upload from inside a background task ends before its pushes, also when the
// task group was sealed meanwhile. Its audit entry is written by then, and the
// shutdown still waits for the pushes.
func TestUploadsOfBackgroundTasksDoNotWaitForPushes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		upload func(*testing.T, *fanoutTestEnv, []byte)
	}{
		{"script upload", func(t *testing.T, env *fanoutTestEnv, payload []byte) { env.upload(t, inlineAudit(env.deps), payload) }},
		{"transfer job", func(t *testing.T, env *fanoutTestEnv, payload []byte) {
			svc := &inheritService{api: env.helper, deps: env.deps}
			if err := svc.uploadData(t.Context(), newInheritJob("owner", "jp", "suite", "random", time.Now()), 123, payload, nil); err != nil {
				t.Errorf("uploadData: %v", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newFanoutTestEnv(t, true, true)
			payload := env.suite(t)
			start, uploaded := make(chan struct{}), make(chan struct{})
			env.group.Go("parent", func() {
				<-start
				tc.upload(t, env, payload)
				close(uploaded)
			})
			sealed, cancel := context.WithCancel(t.Context())
			cancel()
			_ = env.group.Shutdown(sealed)
			close(start)
			env.within(t, "the upload", func() { <-uploaded })
			if got := env.db.UploadLog.Query().Where(uploadlog.SuccessEQ(true)).CountX(t.Context()); got != 1 {
				t.Fatalf("%d audit entries, want 1", got)
			}
			if env.receivers.synced.Load() != 0 {
				t.Fatal("a push got through a blocked receiver")
			}
			env.receivers.unblock()
			if err := env.group.Shutdown(t.Context()); err != nil {
				t.Fatal(err)
			}
			if synced, asked := env.receivers.synced.Load(), env.receivers.asked.Load(); synced != 1 || asked != 1 {
				t.Fatalf("synced %d, asked %d, want the upload pushed on", synced, asked)
			}
		})
	}
}
