package upload

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	cfg "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
)

func restoringSync(t *testing.T) (*SuiteRestoreService, []byte) {
	t.Helper()
	service := NewSuiteRestoreService(SuiteRestoreServiceOptions{StructuresFile: map[string]string{"tw": writeTestSuiteSchema(t, t.TempDir())}})
	raw, err := syncTestCryptor().Pack(map[string]any{"userCards": []any{[]any{1, 2}}}, utils.SupportedDataUploadServerTW)
	if err != nil {
		t.Fatal(err)
	}
	return service, raw
}

// fullBudget counts every document as a large one and has no room left until
// release is called.
func fullBudget(t *testing.T, wait time.Duration) (budget *DocumentBudget, release func()) {
	t.Helper()
	budget = NewDocumentBudget(1 << 20)
	budget.ordinary, budget.wait = 0, wait
	release, err := budget.admit(t.Context(), "somebody", budget.total, nil)
	if err != nil {
		t.Fatal(err)
	}
	return budget, release
}

// The second decoding for a data sync takes its room from the budget of the
// uploads. Without room only the deliveries that need it are given up.
func TestDataSyncDecodesWithinTheDocumentBudget(t *testing.T) {
	service, raw := restoringSync(t)
	targets := []syncTarget{
		{url: "raw"},
		{url: "json", sendJSONZstandard: true},
		{url: "restored", sendJSONZstandard: true, restoreSuite: true},
	}
	budget, release := fullBudget(t, 20*time.Millisecond)
	for _, tc := range []struct {
		want   []string
		gaveUp bool
	}{
		{[]string{"json", "raw"}, true},
		{[]string{"json", "raw", "restored"}, false},
	} {
		var mu sync.Mutex
		var sent []string
		gaveUp := runDataSyncerTargets(slices.Clone(targets), 123, utils.SupportedDataUploadServerTW, utils.UploadDataTypeSuite, raw, syncTestCryptor(), service, syncDecoder{budget: budget, owner: "owner"},
			func(url string, _ int64, _ utils.SupportedDataUploadServer, _ utils.UploadDataType, _ []byte, format string, _ map[string]string) {
				mu.Lock()
				defer mu.Unlock()
				sent = append(sent, url)
				if want := map[bool]string{true: utils.HarukiDataSyncerDataFormatRaw, false: utils.HarukiDataSyncerDataFormatJsonZstd}[url == "raw"]; format != want {
					t.Errorf("%s got format %s", url, format)
				}
			}, nil, nil)
		slices.Sort(sent)
		if !slices.Equal(sent, tc.want) || gaveUp != tc.gaveUp {
			t.Errorf("sent %v, gave up = %v; want %v, %v", sent, gaveUp, tc.want, tc.gaveUp)
		}
		release()
	}
	if !budget.idle() {
		t.Error("a part of the budget is still held")
	}
}

// Syncs that wait for room keep no encoding place, and the owner's running upload
// does not stand in their way.
func TestDataSyncWaitsWithoutAnEncodingPlace(t *testing.T) {
	service, raw := restoringSync(t)
	budget, release := fullBudget(t, 10*time.Second)
	sync1 := func(owner string, target syncTarget) bool {
		return runDataSyncerTargets([]syncTarget{target}, 123, utils.SupportedDataUploadServerTW, utils.UploadDataTypeSuite, raw, syncTestCryptor(), service, syncDecoder{budget: budget, owner: owner},
			func(string, int64, utils.SupportedDataUploadServer, utils.UploadDataType, []byte, string, map[string]string) {
			}, nil, nil)
	}
	restored := syncTarget{url: "restored", sendJSONZstandard: true, restoreSuite: true}
	var waiting sync.WaitGroup
	for _, owner := range []string{"somebody", "b", "c"} {
		waiting.Go(func() {
			if sync1(owner, restored) {
				t.Errorf("the sync of %s was given up", owner)
			}
		})
	}
	deadline := time.Now().Add(5 * time.Second)
	for budget.turns.Running() < 4 || len(syncEncodingSlots) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d documents take part, %d places are taken", budget.turns.Running(), len(syncEncodingSlots))
		}
		time.Sleep(time.Millisecond)
	}
	sync1("d", syncTarget{url: "json", sendJSONZstandard: true})
	release()
	waiting.Wait()
	if !budget.idle() || len(syncEncodingSlots) != 0 {
		t.Error("something is still held")
	}
}

// A push that left out a delivery counts as dropped.
func TestFanoutCountsSyncsWithoutRoom(t *testing.T) {
	service, raw := restoringSync(t)
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("sent without room") }))
	defer server.Close()
	budget, release := fullBudget(t, 20*time.Millisecond)
	defer release()
	group := background.NewTaskGroup(nil)
	h := &DataHandler{
		BackgroundTasks: group, Logger: testLogger(), Fanout: NewFanout(), DocumentBudget: budget,
		ServerCryptor: syncTestCryptor(), SuiteRestoreService: service,
		DataSync: NewDataSyncConfig(cfg.ThirdPartyDataProviderConfig{EndpointSakura: server.URL, SendJSONZstandardSakura: true, RestoreSuiteSakura: true}),
	}
	settings := uploadDeliveryBinding(t, h)
	h.DBManager.DB.GameAccountBinding.Update().SetServer("tw").ExecX(t.Context())
	id := int64(123)
	h.RunUploadFanout(raw, nil, utils.SupportedDataUploadServerTW, utils.UploadDataTypeSuite, &id, settings, false, func() {})
	if err := group.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if st := h.Fanout.Stats().DataSync; st.Dropped != 1 || st.Completed != 0 || st.Active != 0 {
		t.Fatalf("stats = %+v", st)
	}
}
