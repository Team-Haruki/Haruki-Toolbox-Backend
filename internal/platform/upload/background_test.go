package upload

import (
	"bytes"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	harukiSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/ent/toolbox/schema"
	apiHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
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

func TestRunUploadFanoutSubmitsOneTrackedParentTask(t *testing.T) {
	t.Parallel()

	runner := &capturedHandlerRunner{accept: true}
	handler := &DataHandler{
		BackgroundTasks: runner,
		Logger:          testLogger(),
	}
	userID := int64(123)
	handler.RunUploadFanout(
		[]byte("raw"),
		map[string]any{},
		utils.SupportedDataUploadServerJP,
		utils.UploadDataTypeSuite,
		&userID,
		apiHelper.HarukiToolboxGameAccountPrivacySettings{},
		false,
		func() {},
	)

	runner.mu.Lock()
	defer runner.mu.Unlock()
	if len(runner.names) != 1 || runner.names[0] != "upload-fanout" {
		t.Fatalf("submitted task names = %v, want [upload-fanout]", runner.names)
	}
	if len(runner.tasks) != 1 {
		t.Fatalf("captured task count = %d, want 1", len(runner.tasks))
	}
	t.Cleanup(runner.tasks[0]) // Complete the admitted parent and release its capacity.
}

// The memory of a stored document goes back before the fanout waits for a slot,
// so slow deliveries cannot keep large uploads waiting. Only a birthday party
// document is still needed, until its subscription has been served.
func TestRunUploadFanoutGivesTheDocumentBack(t *testing.T) {
	userID := int64(123)
	run := func(runner *capturedHandlerRunner, dataType utils.UploadDataType) *atomic.Int32 {
		released := new(atomic.Int32)
		h := &DataHandler{BackgroundTasks: runner, Logger: testLogger()}
		h.RunUploadFanout([]byte("raw"), map[string]any{}, utils.SupportedDataUploadServerJP, dataType, &userID,
			apiHelper.HarukiToolboxGameAccountPrivacySettings{}, false, sync.OnceFunc(func() { released.Add(1) }))
		return released
	}

	t.Run("before the wait for a slot", func(t *testing.T) {
		var slots []func()
		for range fanoutMaxTasks {
			slots = append(slots, uploadFanoutLimit.acquire(0))
		}
		released := make(chan struct{})
		returned := make(chan struct{})
		go func() {
			defer close(returned)
			h := &DataHandler{BackgroundTasks: &capturedHandlerRunner{}, Logger: testLogger()}
			h.RunUploadFanout([]byte("raw"), nil, utils.SupportedDataUploadServerJP, utils.UploadDataTypeSuite, &userID,
				apiHelper.HarukiToolboxGameAccountPrivacySettings{}, false, sync.OnceFunc(func() { close(released) }))
		}()
		select {
		case <-released:
		case <-time.After(5 * time.Second):
			t.Error("the document is held while the fanout waits")
		}
		for _, release := range slots {
			release()
		}
		<-returned
	})
	t.Run("birthday party", func(t *testing.T) {
		runner := &capturedHandlerRunner{accept: true}
		released := run(runner, utils.UploadDataTypeMysekaiBirthdayParty)
		if released.Load() != 0 {
			t.Fatal("the document was given back before its subscription was served")
		}
		runner.tasks[0]()
		if released.Load() != 1 {
			t.Fatal("the document was not given back")
		}
	})
	t.Run("birthday party, refused at shutdown", func(t *testing.T) {
		if run(&capturedHandlerRunner{}, utils.UploadDataTypeMysekaiBirthdayParty).Load() != 1 {
			t.Fatal("the document was not given back")
		}
	})
}

func TestRunUploadFanoutLogsRejectedTrackedTask(t *testing.T) {
	t.Parallel()

	runner := &capturedHandlerRunner{accept: false}
	var output bytes.Buffer
	handler := &DataHandler{
		BackgroundTasks: runner,
		Logger:          harukiLogger.NewLogger("fanout-test", "DEBUG", &output),
	}
	userID := int64(123)
	handler.RunUploadFanout(
		[]byte("raw"),
		map[string]any{},
		utils.SupportedDataUploadServerJP,
		utils.UploadDataTypeSuite,
		&userID,
		apiHelper.HarukiToolboxGameAccountPrivacySettings{},
		false,
		func() {},
	)
	if !bytes.Contains(output.Bytes(), []byte("rejected")) {
		t.Fatalf("rejection log = %q, want warning", output.String())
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
