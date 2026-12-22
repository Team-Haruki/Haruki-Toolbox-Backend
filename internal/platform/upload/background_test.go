package upload

import (
	"bytes"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	harukiSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/ent/toolbox/schema"
	apiHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/game/sekai"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
)

type capturedHandlerRunner struct {
	mu     sync.Mutex
	accept bool
	names  []string
	tasks  []func()
}

func (r *capturedHandlerRunner) Go(name string, task func()) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.names = append(r.names, name)
	if r.accept {
		r.tasks = append(r.tasks, task)
	}
	return r.accept
}

// syncedUpload is a handler with one data provider, and the switches of an
// account that shares its suite with it.
func syncedUpload(runner background.Runner, url string) (*DataHandler, apiHelper.HarukiToolboxGameAccountPrivacySettings) {
	h := &DataHandler{
		BackgroundTasks: runner,
		Logger:          testLogger(),
		Fanout:          NewFanout(),
		DataSync:        NewDataSyncConfig(harukiConfig.ThirdPartyDataProviderConfig{EndpointSakura: url}),
	}
	return h, apiHelper.HarukiToolboxGameAccountPrivacySettings{Suite: &harukiSchema.SuiteDataPrivacySettings{AllowSakura: true}}
}

func TestRunUploadFanoutSubmitsTrackedTasks(t *testing.T) {
	t.Parallel()

	runner := &capturedHandlerRunner{accept: true}
	handler, settings := syncedUpload(runner, "http://sakura.invalid")
	userID := int64(123)
	handler.RunUploadFanout([]byte("raw"), map[string]any{}, utils.SupportedDataUploadServerJP, utils.UploadDataTypeSuite, &userID, settings, false, func() {})

	runner.mu.Lock()
	defer runner.mu.Unlock()
	if !slices.Equal(runner.names, []string{"upload-data-sync"}) || len(runner.tasks) != 1 {
		t.Fatalf("submitted tasks = %v (%d)", runner.names, len(runner.tasks))
	}
	if st := handler.Fanout.Stats().DataSync; st.Active != 1 || st.ActiveBytes != 3 {
		t.Fatalf("lane = %+v", st)
	}
	runner.tasks[0]()
	if st := handler.Fanout.Stats().DataSync; st.Active != 0 || st.ActiveBytes != 0 || st.Completed != 1 {
		t.Fatalf("lane = %+v", st)
	}
}

// An upload that nobody has to hear about takes no place in a queue.
func TestRunUploadFanoutQueuesNothingWithoutReceivers(t *testing.T) {
	t.Parallel()

	runner := &capturedHandlerRunner{accept: true}
	handler, _ := syncedUpload(runner, "http://sakura.invalid")
	userID := int64(123)
	for _, dataType := range []utils.UploadDataType{utils.UploadDataTypeSuite, utils.UploadDataTypeMysekai} {
		handler.RunUploadFanout([]byte("raw"), map[string]any{}, utils.SupportedDataUploadServerJP, dataType, &userID,
			apiHelper.HarukiToolboxGameAccountPrivacySettings{}, true, func() {})
	}
	if len(runner.names) != 0 {
		t.Fatalf("submitted tasks = %v, want none", runner.names)
	}
}

// The memory of a stored document goes back at once, so slow deliveries cannot
// keep large uploads waiting. Only a birthday party document is still needed,
// until its subscription has been served or its push dropped.
func TestRunUploadFanoutGivesTheDocumentBack(t *testing.T) {
	userID := int64(123)
	run := func(h *DataHandler, dataType utils.UploadDataType) *atomic.Int32 {
		released := new(atomic.Int32)
		data := map[string]any{"updatedResources": map[string]any{"userMysekaiHarvestMaps": []any{strings.Repeat("x", 1000)}}}
		h.RunUploadFanout([]byte("raw"), data, utils.SupportedDataUploadServerJP, dataType, &userID,
			apiHelper.HarukiToolboxGameAccountPrivacySettings{}, false, func() { released.Add(1) })
		return released
	}

	t.Run("suite", func(t *testing.T) {
		h, _ := syncedUpload(&capturedHandlerRunner{accept: true}, "http://sakura.invalid")
		if released := run(h, utils.UploadDataTypeSuite).Load(); released != 1 {
			t.Fatalf("the document was given back %d times", released)
		}
	})
	t.Run("birthday party", func(t *testing.T) {
		runner := &capturedHandlerRunner{accept: true}
		h, _ := syncedUpload(runner, "http://sakura.invalid")
		h.Fanout.birthday.limits = laneLimits{running: 1, runningBytes: 1 << 20, waiting: 1, waitingBytes: 1 << 20}
		running := run(h, utils.UploadDataTypeMysekaiBirthdayParty)
		dropped := run(h, utils.UploadDataTypeMysekaiBirthdayParty)
		waiting := run(h, utils.UploadDataTypeMysekaiBirthdayParty)
		if st := h.Fanout.Stats().Birthday; st.Active != 1 || st.ActiveBytes < 1000 || st.Waiting != 1 || st.WaitingBytes < 1000 || st.Dropped != 1 {
			t.Fatalf("lane = %+v, want the documents counted", st)
		}
		if running.Load() != 0 || waiting.Load() != 0 || dropped.Load() != 1 {
			t.Fatalf("given back: running %d, waiting %d, dropped %d", running.Load(), waiting.Load(), dropped.Load())
		}
		runner.tasks[0]()
		if running.Load() != 1 || len(runner.tasks) != 2 {
			t.Fatalf("given back: running %d, tasks %d", running.Load(), len(runner.tasks))
		}
		runner.tasks[1]()
		if waiting.Load() != 1 {
			t.Fatal("the document was not given back")
		}
	})
	t.Run("birthday party, refused at shutdown", func(t *testing.T) {
		h, _ := syncedUpload(&capturedHandlerRunner{}, "http://sakura.invalid")
		if run(h, utils.UploadDataTypeMysekaiBirthdayParty).Load() != 1 {
			t.Fatal("the document was not given back")
		}
	})
}

func TestRunUploadFanoutLogsRejectedTrackedTask(t *testing.T) {
	t.Parallel()

	var output bytes.Buffer
	handler, settings := syncedUpload(&capturedHandlerRunner{accept: false}, "http://sakura.invalid")
	handler.Logger = harukiLogger.NewLogger("fanout-test", "DEBUG", &output)
	userID := int64(123456789)
	handler.RunUploadFanout([]byte("raw"), map[string]any{}, utils.SupportedDataUploadServerJP, utils.UploadDataTypeSuite, &userID, settings, false, func() {})
	if got := output.String(); !strings.Contains(got, "Dropped the data-sync push") || !strings.Contains(got, "shutting down") || strings.Contains(got, "123456789") {
		t.Fatalf("log = %q", got)
	}
	if st := handler.Fanout.Stats().DataSync; st.Dropped != 1 || st.Active != 0 || st.Completed != 0 {
		t.Fatalf("lane = %+v", st)
	}
}

func TestRunDataSyncerWaitsForConcurrentSends(t *testing.T) {
	t.Parallel()

	cfg := harukiConfig.ThirdPartyDataProviderConfig{
		EndpointSakura: "https://sakura.example/upload",
		EndpointResona: "https://resona.example/upload",
	}
	settings := apiHelper.HarukiToolboxGameAccountPrivacySettings{
		Suite: &harukiSchema.SuiteDataPrivacySettings{
			AllowSakura: true,
			AllowResona: true,
		},
	}
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		runDataSyncer(
			cfg,
			123,
			utils.SupportedDataUploadServerJP,
			utils.UploadDataTypeSuite,
			[]byte("raw"),
			settings,
			sekai.ServerCryptor{},
			nil,
			func(string, int64, utils.SupportedDataUploadServer, utils.UploadDataType, []byte, string, map[string]string) {
				started <- struct{}{}
				<-release
			},
		)
		close(done)
	}()

	for range 2 {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for concurrent send to start")
		}
	}
	select {
	case <-done:
		t.Fatal("runDataSyncer returned before child sends finished")
	default:
	}
	close(release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("runDataSyncer did not return after child sends finished")
	}
}
