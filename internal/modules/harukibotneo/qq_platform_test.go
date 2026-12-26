package harukibotneo

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCheckApp(t *testing.T) {
	const good = `{"access_token":"the-token","expires_in":"7200"}`
	for name, tc := range map[string]struct {
		token, me string
		meStatus  int
		want      string
		wantErr   error
	}{
		"good":              {token: good, me: `{"id":"1","username":" Bot\u0000\u202e "}`, want: "Bot"},
		"number":            {token: `{"access_token":"the-token","expires_in":7200}`, me: `{"username":"Bot"}`, want: "Bot"},
		"name refused":      {token: good, me: `{"err_code":40023002,"message":"no","username":"x"}`},
		"name unauthorized": {token: good, me: `{}`, meStatus: 401},
		"name unreadable":   {token: good, me: `<html>`},
		"wrong secret":      {token: `{"code":100016,"message":"invalid appid or secret"}`, wantErr: errAppCredentials},
		"wrong AppID":       {token: `{"code":100007,"message":"appid invalid"}`, wantErr: errAppCredentials},
		"no such bot":       {token: `{"code":10004,"message":"x"}`, wantErr: errAppCredentials},
		"too many":          {token: `{"code":100001,"message":"x"}`, wantErr: errPlatformUnavailable},
		"another code":      {token: `{"code":40023002,"message":"x"}`, wantErr: platformRefusal{40023002}},
		"nothing":           {token: `{}`, wantErr: errPlatformUnavailable},
		"no JSON":           {token: `the-token`, wantErr: errPlatformUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				switch r.Method + " " + r.URL.Path {
				case "POST /app/getAppAccessToken":
					if text := string(body); !strings.Contains(text, `"appId":"102000001"`) || !strings.Contains(text, `"clientSecret":"s"`) {
						t.Errorf("asked with %s", text)
					}
					_, _ = io.WriteString(w, tc.token)
				case "GET /users/@me":
					if r.Header.Get("Authorization") != "QQBot the-token" {
						t.Errorf("Authorization: %q", r.Header.Get("Authorization"))
					}
					if tc.meStatus != 0 {
						w.WriteHeader(tc.meStatus)
					}
					_, _ = io.WriteString(w, tc.me)
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL)
				}
			}))
			defer server.Close()
			platform := newQQPlatform()
			platform.url = server.URL
			got, err := platform.CheckApp(t.Context(), "102000001", "s")
			if got != tc.want || !errors.Is(err, tc.wantErr) {
				t.Errorf("got %q, %v; want %q, %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

// Owners allow the address that the backend shows, not that of a proxy.
func TestThePlatformIsAskedWithoutAProxy(t *testing.T) {
	if newQQPlatform().client.Transport.(*http.Transport).Proxy != nil {
		t.Error("the proxy of the environment is used")
	}
}

// A redirect would carry the secret to another place.
func TestCheckAppFollowsNoRedirect(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("followed") }))
	defer other.Close()
	server := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer server.Close()
	platform := newQQPlatform()
	platform.url = server.URL
	if _, err := platform.CheckApp(t.Context(), "1", "s"); !errors.Is(err, errPlatformUnavailable) {
		t.Errorf("got %v", err)
	}
	server.Close()
	if _, err := platform.CheckApp(t.Context(), "1", "s"); !errors.Is(err, errPlatformUnavailable) {
		t.Errorf("no server: %v", err)
	}
}

func TestCleanAppName(t *testing.T) {
	for name, want := range map[string]string{
		"": "", "Haruki 机器人": "Haruki 机器人", "a\nb\u200bc": "abc", "\xff": "",
		strings.Repeat("星", 50):  strings.Repeat("星", 42),
		strings.Repeat("a", 128): strings.Repeat("a", 128),
	} {
		if got := cleanAppName(name); got != want {
			t.Errorf("%q: got %q, want %q", name, got, want)
		}
	}
}
