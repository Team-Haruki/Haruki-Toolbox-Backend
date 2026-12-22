package oauth2

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	harukiOAuth2 "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/fairslots"

	"github.com/gofiber/fiber/v3"
)

// fillAdmission takes every place of gate, each for another caller, until the
// test ends or the returned function runs. Requests are then refused at once.
func fillAdmission(t *testing.T, gate *fairslots.Gate) func() {
	t.Helper()
	patience := admissionPatience
	admissionPatience = 0
	var releases []func()
	for i := 0; ; i++ {
		release, _, ok := gate.Acquire(t.Context(), 0, fairslots.Share{Name: "filler" + strconv.Itoa(i), Running: 1, Waiting: 1})
		if !ok {
			break
		}
		releases = append(releases, release)
	}
	undo := sync.OnceFunc(func() {
		admissionPatience = patience
		for _, release := range releases {
			release()
		}
	})
	t.Cleanup(undo)
	return undo
}

// slowHydra answers requests with the secret "slow" only when released, and
// tells how many of them it is holding.
type slowHydra struct {
	server  *httptest.Server
	held    chan struct{}
	release chan struct{}
}

func newSlowHydra(t *testing.T, client map[string]any) *slowHydra {
	h := &slowHydra{held: make(chan struct{}, 100), release: make(chan struct{})}
	h.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/admin/clients/") {
			writeFakeHydraJSON(w, http.StatusOK, client)
			return
		}
		if _, secret, _ := r.BasicAuth(); secret == "slow" {
			h.held <- struct{}{}
			<-h.release
			writeFakeHydraJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid_client"})
			return
		}
		writeFakeHydraJSON(w, http.StatusOK, map[string]any{"access_token": "x"})
	}))
	t.Cleanup(h.server.Close)
	return h
}

func TestTokenRequestsOfOneAddressLeaveRoomForOthers(t *testing.T) {
	hydra := newSlowHydra(t, map[string]any{"client_id": "victim", "metadata": map[string]any{"haruki": map[string]any{"active": true}}})
	cfg := harukiOAuth2.NewHydraConfig(harukiOAuth2.HydraConfigOptions{PublicURL: hydra.server.URL, AdminURL: hydra.server.URL,
		LockClientGrants: func(context.Context, string, bool) (func(), error) { return func() {}, nil },
	})
	app := newAddressedApp()
	app.Post("/api/oauth2/token", handleHydraTokenEndpoint(nil, cfg, DeviceFlowConfig{}, newDeviceFlowStore(nil)))
	send := func(address, secret string) int {
		return postFrom(t, app, "/api/oauth2/token", address, basicAuth("victim", secret), url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"x"}})
	}

	// One address sends more than all places, for the client of somebody else.
	var wg sync.WaitGroup
	const flood = 20
	statuses := make([]int, flood)
	for i := range flood {
		wg.Go(func() { statuses[i] = send("203.0.113.1", "slow") })
	}
	for range tokenRequestsPerAddress {
		<-hydra.held
	}
	// The real one is served from its own address.
	if got := send("203.0.113.2", "right"); got != http.StatusOK {
		t.Errorf("a client from another address got %d", got)
	}
	close(hydra.release)
	wg.Wait()
	// Whoever waited got a turn, and nobody waits for ever.
	for i, got := range statuses {
		if got != http.StatusUnauthorized && got != http.StatusServiceUnavailable {
			t.Errorf("request %d: %d", i, got)
		}
	}
	if tokenGrantAdmission.Running() != 0 {
		t.Fatalf("%d places are still held", tokenGrantAdmission.Running())
	}
}

// Several addresses that send all they can slow another one down, but do not
// lock it out.
func TestAFloodFromManyAddressesLocksNobodyOut(t *testing.T) {
	for _, tc := range []struct {
		name    string
		gate    *fairslots.Gate
		running int
	}{
		{"token requests", tokenGrantAdmission, tokenRequestsPerAddress},
		{"confidential device polls", confidentialDeviceAdmission, confidentialRequestsPerAddress},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				request := func(address string) bool {
					release, _, ok := tc.gate.Acquire(t.Context(), admissionPatience, addressShare(address, tc.running))
					if ok {
						time.Sleep(100 * time.Millisecond)
						release()
					}
					return ok
				}
				flooding, stop := context.WithCancel(t.Context())
				var flood sync.WaitGroup
				send := func(address string, requests int) {
					for range requests {
						flood.Go(func() {
							for flooding.Err() == nil {
								if !request(address) {
									time.Sleep(20 * time.Millisecond)
								}
							}
						})
					}
				}
				for i := range 20 {
					send("203.0.113."+strconv.Itoa(i), 4*tc.running)
				}
				// All of these are one client.
				for i := range 200 {
					send("2001:db8:0:1::"+strconv.Itoa(i), 1)
				}
				time.Sleep(time.Second)
				for i := range 20 {
					if !request("198.51.100.1") || !request("2001:db8:0:2::1") {
						t.Errorf("request %d was refused", i)
					}
				}
				stop()
				flood.Wait()
				if tc.gate.Running() != 0 || tc.gate.Waiting() != 0 {
					t.Error("places are still held")
				}
			})
		})
	}
}

// A client ID is public. Requests that name a confidential client with a wrong
// secret must not use up what the client itself needs.
func TestDeviceRequestsWithAForeignClientIDDoNotLockItOut(t *testing.T) {
	env := newDeviceTestEnv(t)
	held, release := make(chan struct{}, 2), make(chan struct{})
	free := sync.OnceFunc(func() { close(release) })
	defer free()
	app := newAddressedApp()
	app.Post("/api/oauth2/device/auth", handleHydraDeviceAuthorization(env.hydraConfig, env.cfg, env.store))
	var requests atomic.Int32
	env.hydra.deviceAuth = func(url.Values) (int, any) {
		if requests.Add(1) > 2 {
			return http.StatusOK, env.hydra.issueCode()
		}
		held <- struct{}{}
		<-release
		return http.StatusUnauthorized, map[string]any{"error": "invalid_client"}
	}
	form := url.Values{"scope": {testDeviceScope}}
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			postFrom(t, app, "/api/oauth2/device/auth", "203.0.113.1", basicAuth(testConfidentialClientID, "wrong"), form)
		})
	}
	<-held
	<-held
	if got := postFrom(t, app, "/api/oauth2/device/auth", "203.0.113.2", basicAuth(testConfidentialClientID, testConfidentialSecret), form); got != http.StatusOK {
		t.Errorf("the client itself got %d", got)
	}
	free()
	wg.Wait()
}

func newAddressedApp() *fiber.App {
	return fiber.New(fiber.Config{ProxyHeader: "X-Real-IP", TrustProxy: true, TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{"0.0.0.0"}}})
}

func postFrom(t *testing.T, app *fiber.App, path, address, authorization string, form url.Values) int {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("X-Real-IP", address)
	req.Header.Set(fiber.HeaderContentType, formURLEncodedMediaType)
	req.Header.Set(fiber.HeaderAuthorization, authorization)
	resp, err := app.Test(req, fiber.TestConfig{Timeout: time.Minute})
	if err != nil {
		t.Error(err)
		return 0
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode
}
