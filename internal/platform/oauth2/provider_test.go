package oauth2

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestHydraConfigConsentIndexIsOptionalAndBounded(t *testing.T) {
	for _, cfg := range []*HydraConfig{nil, NewHydraConfig(HydraConfigOptions{})} {
		if _, err := cfg.ListConsentSubjects(t.Context(), "viewer", 3); !errors.Is(err, ErrConsentIndexUnavailable) {
			t.Fatalf("missing consent index returned %v", err)
		}
		if _, err := cfg.ListGrantSubjects(t.Context(), "viewer"); !errors.Is(err, ErrGrantStoreNotConfigured) {
			t.Fatalf("missing grant store returned %v", err)
		}
	}
	cfg := NewHydraConfig(HydraConfigOptions{
		ConsentSubjects: func(_ context.Context, client string, limit int) ([]string, error) {
			if client != "viewer" || limit != 3 {
				t.Errorf("unexpected lookup %q with limit %d", client, limit)
			}
			return []string{"subject"}, nil
		},
	})
	if subjects, err := cfg.ListConsentSubjects(t.Context(), "viewer", 3); err != nil || !slices.Equal(subjects, []string{"subject"}) {
		t.Fatalf("consent subjects = %v, %v", subjects, err)
	}
	// Callers fall back to a bounded scan on exactly this error.
	cfg = NewHydraConfig(HydraConfigOptions{
		ConsentSubjects: func(context.Context, string, int) ([]string, error) { return nil, ErrConsentIndexUnavailable },
	})
	if _, err := cfg.ListConsentSubjects(t.Context(), "viewer", 3); !errors.Is(err, ErrConsentIndexUnavailable) {
		t.Fatalf("unreadable consent index returned %v", err)
	}
}

func TestHydraConfigDefaultsProvider(t *testing.T) {
	config := NewHydraConfig(HydraConfigOptions{})
	if got := config.Provider(); got != ProviderHydra {
		t.Fatalf("Provider() = %q, want %q", got, ProviderHydra)
	}
	if !config.Enabled() {
		t.Fatal("default Hydra config should be enabled")
	}

	config = NewHydraConfig(HydraConfigOptions{Provider: "HyDrA"})
	if got := config.Provider(); got != ProviderHydra {
		t.Fatalf("Provider() = %q, want %q", got, ProviderHydra)
	}

	config = NewHydraConfig(HydraConfigOptions{Provider: "builtin"})
	if config.Enabled() {
		t.Fatal("non-Hydra provider should be disabled")
	}
}

func TestHydraConfigReusesConnectionsOfParallelRequests(t *testing.T) {
	var opened atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			opened.Add(1)
		}
	}
	server.Start()
	defer server.Close()
	config := NewHydraConfig(HydraConfigOptions{AdminURL: server.URL})
	endpoint, err := config.AdminEndpoint("/")
	if err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() {
			for range 200 {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, endpoint, nil)
				if err != nil {
					t.Error(err)
					return
				}
				resp, err := config.Do(req)
				if err != nil {
					t.Error(err)
					return
				}
				_ = resp.Body.Close()
			}
		})
	}
	workers.Wait()
	if got := opened.Load(); got > 32 {
		t.Fatalf("%d connections for 1600 requests by 8 workers", got)
	}
}

func TestBuildHydraEndpoint(t *testing.T) {
	t.Run("join root base URL", func(t *testing.T) {
		got, err := buildHydraEndpoint("http://hydra:4444", "/oauth2/token")
		if err != nil {
			t.Fatalf("buildHydraEndpoint returned error: %v", err)
		}
		if got != "http://hydra:4444/oauth2/token" {
			t.Fatalf("buildHydraEndpoint = %q", got)
		}
	})

	t.Run("preserve prefixed base path", func(t *testing.T) {
		got, err := buildHydraEndpoint("https://auth.example.com/hydra", "/oauth2/revoke")
		if err != nil {
			t.Fatalf("buildHydraEndpoint returned error: %v", err)
		}
		if got != "https://auth.example.com/hydra/oauth2/revoke" {
			t.Fatalf("buildHydraEndpoint = %q", got)
		}
	})

	t.Run("reject invalid base URL", func(t *testing.T) {
		if _, err := buildHydraEndpoint("/relative", "/oauth2/token"); err == nil {
			t.Fatal("buildHydraEndpoint should fail for invalid base URL")
		}
	})
}

func TestHydraConfigBrowserEndpointFallback(t *testing.T) {
	config := NewHydraConfig(HydraConfigOptions{
		PublicURL:  "http://hydra:4444",
		BrowserURL: "https://gateway.example.com",
	})
	got, err := config.BrowserEndpoint("/oauth2/auth")
	if err != nil {
		t.Fatalf("BrowserEndpoint returned error: %v", err)
	}
	if got != "https://gateway.example.com/oauth2/auth" {
		t.Fatalf("BrowserEndpoint() = %q", got)
	}

	config = NewHydraConfig(HydraConfigOptions{PublicURL: "http://hydra:4444"})
	got, err = config.BrowserEndpoint("/oauth2/auth")
	if err != nil {
		t.Fatalf("BrowserEndpoint fallback returned error: %v", err)
	}
	if got != "http://hydra:4444/oauth2/auth" {
		t.Fatalf("BrowserEndpoint() fallback = %q", got)
	}
}

func TestHydraConfigCopiesCredentialsAndTimeout(t *testing.T) {
	config := NewHydraConfig(HydraConfigOptions{
		ClientID:     " client-id ",
		ClientSecret: "client-secret",
	})
	clientID, clientSecret := config.ClientCredentials()
	if clientID != "client-id" || clientSecret != "client-secret" {
		t.Fatalf("ClientCredentials() = (%q, %q)", clientID, clientSecret)
	}
	if got := config.RequestTimeout(); got != 10*time.Second {
		t.Fatalf("RequestTimeout() = %s, want %s", got, 10*time.Second)
	}

	config = NewHydraConfig(HydraConfigOptions{RequestTimeout: 27 * time.Second})
	if got := config.RequestTimeout(); got != 27*time.Second {
		t.Fatalf("RequestTimeout() = %s, want %s", got, 27*time.Second)
	}
}

func TestHydraConfigDoWithoutRedirect(t *testing.T) {
	var followed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/next" {
			followed.Store(true)
			w.WriteHeader(http.StatusOK)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "csrf", Value: "v", Secure: true})
		w.Header().Set("Location", "/next")
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(server.Close)

	cfg := NewHydraConfig(HydraConfigOptions{PublicURL: server.URL})
	req, err := http.NewRequest(http.MethodGet, server.URL+"/start", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := cfg.DoWithoutRedirect(req)
	if err != nil {
		t.Fatalf("DoWithoutRedirect returned error: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/next" || followed.Load() {
		t.Fatalf("status = %d, location = %q, followed = %v", resp.StatusCode, resp.Header.Get("Location"), followed.Load())
	}
	if len(resp.Cookies()) != 1 {
		t.Fatalf("Set-Cookie not returned to the caller: %v", resp.Header.Values("Set-Cookie"))
	}

	var nilConfig *HydraConfig
	if _, err := nilConfig.DoWithoutRedirect(req); err == nil {
		t.Fatal("nil config must refuse")
	}
}

func TestRefreshGrantProtectionDistinguishesUnavailableAndConfiguredStores(t *testing.T) {
	ctx := t.Context()
	for _, config := range []*HydraConfig{nil, NewHydraConfig(HydraConfigOptions{})} {
		if err := config.PurgeRefreshGrants(ctx, "client"); !errors.Is(err, ErrGrantStoreNotConfigured) || config.ProtectClientGrants() {
			t.Fatal("missing grant store reported a successful purge")
		}
		release, err := config.LockClientGrants(ctx, "client", true)
		if err != nil || release == nil {
			t.Fatalf("unconfigured compatibility lock returned %v", err)
		}
		release()
	}
	fixtureErr := errors.New("fixture")
	config := NewHydraConfig(HydraConfigOptions{
		PurgeRefreshGrants: func(_ context.Context, id string) error {
			if id != "client" {
				t.Fatalf("unexpected purge identity %q", id)
			}
			return fixtureErr
		},
		LockClientGrants: func(_ context.Context, id string, exclusive bool) (func(), error) {
			if id != "client" || !exclusive {
				t.Fatal("wrong client reservation")
			}
			return nil, fixtureErr
		},
	})
	if err := config.PurgeRefreshGrants(ctx, "client"); !errors.Is(err, fixtureErr) {
		t.Fatalf("purge failure was lost: %v", err)
	}
	if _, err := config.LockClientGrants(ctx, "client", true); !errors.Is(err, fixtureErr) {
		t.Fatalf("lock failure was lost: %v", err)
	}
}
