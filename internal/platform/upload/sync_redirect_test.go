package upload

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
)

// The secret of a receiver and the data of a player go to the configured host
// only, and what the receiver answers is not read beyond a limit.
func TestDataSyncStaysOnTheConfiguredHost(t *testing.T) {
	var reached atomic.Int32
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }))
	defer elsewhere.Close()
	var received atomic.Int32
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/away":
			http.Redirect(w, r, elsewhere.URL, http.StatusTemporaryRedirect)
		case "/moved":
			http.Redirect(w, r, "/talkative", http.StatusTemporaryRedirect)
		default:
			received.Add(1)
			_, _ = w.Write(make([]byte, 2*dataSyncerMaxResponse))
		}
	}))
	defer receiver.Close()

	target := syncTarget{secret: "secret", is8823: true, checkEnabled: true}
	send := func(path string) {
		sendData(receiver.URL+path, 123, utils.SupportedDataUploadServerJP, utils.UploadDataTypeSuite, []byte("data"), utils.HarukiDataSyncerDataFormatRaw,
			buildSyncHeaders(target, 123, utils.SupportedDataUploadServerJP, utils.UploadDataTypeSuite))
	}
	check := func(path string) bool {
		target.checkURL = receiver.URL + path
		return checkUserExists(t.Context(), target, 123, utils.SupportedDataUploadServerJP, utils.UploadDataTypeSuite)
	}
	send("/away")
	if check("/away") || reached.Load() != 0 || received.Load() != 0 {
		t.Fatalf("another host was asked %d times", reached.Load())
	}
	// Redirects on the host work, and only the status of a long answer counts.
	send("/moved")
	if received.Load() != 1 || !check("/moved") {
		t.Fatal("a redirect on the same host or a long answer stopped the sync")
	}
	if resp, err := httpClient.R().Get(receiver.URL + "/talkative"); err == nil || len(resp.Body()) != 0 {
		t.Fatalf("read %d bytes of the answer, %v", len(resp.Body()), err)
	}
}
