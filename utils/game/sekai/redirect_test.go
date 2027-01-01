package sekai

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
)

// The game calls of an inherit carry the code, the password and the session. They
// stay on the game's host; the cookie and version addresses may lead anywhere.
func TestInheritRedirects(t *testing.T) {
	g, srv := newFakeGame(t)
	var leaked []string

	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/signature" || r.URL.Path == "/version" {
			g.serve(w, r)
			return
		}
		leaked = append(leaked, r.URL.Path)
	}))
	defer elsewhere.Close()
	away := func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}
	front := httptest.NewServer(http.HandlerFunc(away))
	defer front.Close()

	s := newTestSession(t, ServerJP, srv.URL, nil)
	s.region.cookieURL, s.version = front.URL+"/signature", front.URL+"/version"
	if err := s.Bootstrap(t.Context()); err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}
	g.override["/api/inherit/user/"+testInheritID] = away
	if _, err := s.Preview(t.Context(), testCode); APIStatus(err) != http.StatusTemporaryRedirect {
		t.Fatalf("Preview = %v", err)
	}
	if len(leaked) != 0 {
		t.Fatalf("another host was asked for %v", leaked)
	}
}

// Both ways to game data take answers up to the upload limit.
func TestGameAnswersHaveTheUploadLimit(t *testing.T) {
	size := 0
	suite := func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(make([]byte, size)) }
	g, srv := newFakeGame(t)
	g.override["/api/suite/user/"+strconv.FormatInt(testUserID, 10)] = suite
	previous := proxyEndpoint
	proxyEndpoint = func(harukiUtils.SupportedDataUploadServer) (string, string, error) {
		return srv.URL + "/api", strings.TrimPrefix(srv.URL, "http://"), nil
	}
	t.Cleanup(func() { proxyEndpoint = previous })

	s := newTestSession(t, ServerEN, srv.URL, nil)
	s.userID = testUserID
	ways := map[string]func() (int, error){
		"inherit": func() (int, error) {
			body, _, err := s.call(t.Context(), http.MethodGet, "/suite/user/"+strconv.FormatInt(testUserID, 10), nil, nil)
			return len(body), err
		},
		"proxy": func() (int, error) {
			resp, err := HarukiSekaiProxyCallAPI(t.Context(), nil, http.MethodGet, harukiUtils.SupportedDataUploadServerEN, harukiUtils.UploadDataTypeSuite, nil, nil, "", testUserID, nil, s.cryptor.MaxDocumentBytes())
			if err != nil {
				return 0, err
			}
			return len(resp.RawBody), nil
		},
	}
	size = 3 << 20
	for _, tc := range []struct {
		limit int
		ok    bool
	}{{0, true}, {3, true}, {2, false}} {
		s.cryptor.maxDocument = tc.limit << 20
		for name, get := range ways {
			if n, err := get(); tc.ok != (err == nil && n == size) || !tc.ok && err == nil {
				t.Errorf("%s with a limit of %d MiB = %d bytes, %v", name, tc.limit, n, err)
			}
		}
	}
}

func TestProxyKeepsTheSessionOnTheGameHost(t *testing.T) {
	reached := false
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer elsewhere.Close()
	game := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL, http.StatusFound)
	}))
	defer game.Close()
	previous := proxyEndpoint
	proxyEndpoint = func(harukiUtils.SupportedDataUploadServer) (string, string, error) {
		return game.URL, strings.TrimPrefix(game.URL, "http://"), nil
	}
	t.Cleanup(func() { proxyEndpoint = previous })
	resp, err := HarukiSekaiProxyCallAPI(t.Context(), map[string]string{"X-Session-Token": "token"}, http.MethodGet, harukiUtils.SupportedDataUploadServerEN, harukiUtils.UploadDataTypeSuite, nil, nil, "", testUserID, nil, 1<<20)
	if err != nil || resp.StatusCode != http.StatusFound || reached {
		t.Fatalf("answer = %+v, %v; another host was asked: %v", resp, err, reached)
	}
}
