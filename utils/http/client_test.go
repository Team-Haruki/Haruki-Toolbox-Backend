package http

import (
	"context"
	"errors"
	"io"
	stdhttp "net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-resty/resty/v2"
)

func TestNewClientUsesDefaultTimeout(t *testing.T) {
	t.Parallel()

	c := NewClient("", 0)
	if c.client == nil {
		t.Fatalf("client should be initialized")
	}
	if got := c.client.GetClient().Timeout; got != defaultRequestTimeout {
		t.Fatalf("default timeout = %v, want %v", got, defaultRequestTimeout)
	}
}

func TestNewClientUsesCustomTimeout(t *testing.T) {
	t.Parallel()

	c := NewClient("", 5*time.Second)
	if got := c.client.GetClient().Timeout; got != 5*time.Second {
		t.Fatalf("custom timeout = %v, want 5s", got)
	}
}

func TestRequestSuccess(t *testing.T) {
	t.Parallel()

	rt := &mockRoundTripper{t: t}
	c := NewClient("", 0)
	c.client.SetTransport(rt)

	status, headers, body, err := c.Request(
		context.Background(),
		stdhttp.MethodPost,
		"https://example.com/test",
		map[string]string{"Authorization": "Bearer token"},
		[]byte("abc"),
	)
	if err != nil {
		t.Fatalf("Request returned error: %v", err)
	}
	if status != stdhttp.StatusCreated {
		t.Fatalf("status = %d, want %d", status, stdhttp.StatusCreated)
	}
	if headers["X-Test"] != "ok" {
		t.Fatalf("response header X-Test = %q, want %q", headers["X-Test"], "ok")
	}
	if string(body) != "done" {
		t.Fatalf("response body = %q, want %q", string(body), "done")
	}
}

func TestFlattenHeaders(t *testing.T) {
	t.Parallel()

	in := map[string][]string{
		"X-A": {"1", "2"},
		"X-B": {},
	}
	out := flattenHeaders(in)

	if out["X-A"] != "1" {
		t.Fatalf("X-A = %q, want %q", out["X-A"], "1")
	}
	if _, ok := out["X-B"]; ok {
		t.Fatalf("X-B should not exist for empty values")
	}
}

func TestRequestNoRedirectDoesNotFollowRedirect(t *testing.T) {
	t.Parallel()

	targetReached := false
	targetServer := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		targetReached = true
		w.WriteHeader(stdhttp.StatusOK)
	}))
	defer targetServer.Close()

	redirectServer := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		stdhttp.Redirect(w, r, targetServer.URL, stdhttp.StatusFound)
	}))
	defer redirectServer.Close()

	c := NewClient("", 5*time.Second)
	status, _, _, err := c.RequestNoRedirect(context.Background(), stdhttp.MethodPost, redirectServer.URL, nil, nil)
	if err != nil {
		t.Fatalf("RequestNoRedirect returned error: %v", err)
	}
	if status != stdhttp.StatusFound {
		t.Fatalf("status = %d, want %d", status, stdhttp.StatusFound)
	}
	if targetReached {
		t.Fatalf("redirect target should not be reached")
	}
}

type mockRoundTripper struct {
	t *testing.T
}

func (m *mockRoundTripper) RoundTrip(r *stdhttp.Request) (*stdhttp.Response, error) {
	m.t.Helper()

	if r.Method != stdhttp.MethodPost {
		m.t.Fatalf("method = %s, want POST", r.Method)
	}
	if got := r.Header.Get("Authorization"); got != "Bearer token" {
		m.t.Fatalf("Authorization header = %q", got)
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		m.t.Fatalf("read body error: %v", err)
	}
	if string(body) != "abc" {
		m.t.Fatalf("request body = %q, want %q", string(body), "abc")
	}

	return &stdhttp.Response{
		StatusCode: stdhttp.StatusCreated,
		Header:     stdhttp.Header{"X-Test": []string{"ok"}},
		Body:       io.NopCloser(strings.NewReader("done")),
	}, nil
}

// A redirect may not carry the credentials and the body of a request to another
// host. The answer is then the redirect itself.
func TestRedirectsStayOnTheHost(t *testing.T) {
	t.Parallel()

	var reached []string
	record := func(r *stdhttp.Request) {
		body, _ := io.ReadAll(r.Body)
		reached = append(reached, r.Host+" "+r.Header.Get("X-Session-Token")+" "+string(body))
	}
	other := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) { record(r) }))
	defer other.Close()
	home := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		switch r.URL.Path {
		case "/home":
			stdhttp.Redirect(w, r, "/final", stdhttp.StatusTemporaryRedirect)
		case "/away":
			stdhttp.Redirect(w, r, other.URL, stdhttp.StatusTemporaryRedirect)
		case "/away-later":
			stdhttp.Redirect(w, r, "/away", stdhttp.StatusTemporaryRedirect)
		case "/circle":
			stdhttp.Redirect(w, r, "/circle", stdhttp.StatusTemporaryRedirect)
		default:
			record(r)
		}
	}))
	defer home.Close()
	homeHost, otherHost := strings.TrimPrefix(home.URL, "http://"), strings.TrimPrefix(other.URL, "http://")

	c := NewClient("", 5*time.Second)
	for _, tc := range []struct {
		path   string
		opts   []Option
		status int
		want   string
	}{
		{"/home", nil, stdhttp.StatusOK, homeHost},
		{"/away", nil, stdhttp.StatusTemporaryRedirect, ""},
		{"/away-later", nil, stdhttp.StatusTemporaryRedirect, ""},
		{"/away", []Option{AnyHost()}, stdhttp.StatusOK, otherHost},
	} {
		reached = nil
		status, _, _, err := c.Request(t.Context(), stdhttp.MethodPost, home.URL+tc.path, map[string]string{"X-Session-Token": "token"}, []byte("body"), tc.opts...)
		if err != nil || status != tc.status {
			t.Fatalf("%s = %d, %v; want %d", tc.path, status, err, tc.status)
		}
		var want []string
		if tc.want != "" {
			want = []string{tc.want + " token body"}
		}
		if !slices.Equal(reached, want) {
			t.Fatalf("%s reached %q, want %q", tc.path, reached, want)
		}
	}
	if _, _, _, err := c.Request(t.Context(), stdhttp.MethodGet, home.URL+"/circle", nil, nil); err == nil {
		t.Fatal("followed redirects without end")
	}
}

func TestSameHost(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		from, to string
		want     bool
	}{
		{"https://game.example/a", "https://GAME.example/b", true},
		{"http://game.example/a", "https://game.example/a", true},
		{"https://game.example/a", "http://game.example/a", false},
		{"https://game.example/a", "https://cdn.game.example/a", false},
		{"https://game.example/a", "https://game.example.net/a", false},
		{"http://game.example:8080/a", "http://game.example:9090/a", false},
	} {
		from, err := url.Parse(tc.from)
		if err != nil {
			t.Fatal(err)
		}
		to, err := url.Parse(tc.to)
		if err != nil {
			t.Fatal(err)
		}
		if got := sameHost(from, to); got != tc.want {
			t.Errorf("%s to %s = %v", tc.from, tc.to, got)
		}
	}
}

func TestAnswersAreLimited(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		_, _ = w.Write(make([]byte, r.ContentLength))
	}))
	defer server.Close()
	c := NewClient("", 5*time.Second)
	for _, tc := range []struct {
		size int
		opts []Option
		ok   bool
	}{
		{defaultMaxResponse, nil, true},
		{defaultMaxResponse + 1, nil, false},
		{defaultMaxResponse + 1, []Option{MaxResponse(2 * defaultMaxResponse)}, true},
	} {
		_, _, body, err := c.Request(t.Context(), stdhttp.MethodPost, server.URL, nil, make([]byte, tc.size), tc.opts...)
		if tc.ok && (err != nil || len(body) != tc.size) || !tc.ok && !errors.Is(err, resty.ErrResponseBodyTooLarge) {
			t.Errorf("%d bytes: got %d, %v", tc.size, len(body), err)
		}
	}
}
