package oauth2

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	harukiOAuth2 "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"

	"github.com/alicebob/miniredis/v2"
	"github.com/gofiber/fiber/v3"
)

func testRedisManager(t *testing.T) *harukiRedis.HarukiRedisManager {
	t.Helper()
	manager, _ := testRedisServer(t)
	return manager
}

func testRedisServer(t *testing.T) (*harukiRedis.HarukiRedisManager, *miniredis.Miniredis) {
	t.Helper()
	server := miniredis.RunT(t)
	port, err := strconv.Atoi(server.Port())
	if err != nil {
		t.Fatal(err)
	}
	manager := harukiRedis.NewRedisClient(harukiConfig.RedisConfig{Host: server.Host(), Port: port}, "secret-for-tests")
	t.Cleanup(func() { _ = manager.Close() })
	return manager, server
}

// codeExchange answers like Hydra for a code whose consent was given at grantedAt.
type codeExchange struct {
	t        *testing.T
	ext      string
	inactive bool
	deleted  []string
	app      *fiber.App
	config   *harukiOAuth2.HydraConfig
	redis    *miniredis.Miniredis
}

func newCodeExchange(t *testing.T, ext string) *codeExchange {
	t.Helper()
	x := &codeExchange{t: t, ext: ext}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /oauth2/token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.PostFormValue("code") == "used" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"error":"invalid_grant","error_description":"from hydra"}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"access_token":"at-1","refresh_token":"rt-1","token_type":"bearer"}`)
	})
	mux.HandleFunc("POST /admin/oauth2/introspect", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.PostFormValue("token") != "at-1" {
			t.Error("another token is asked about")
		}
		_, _ = fmt.Fprintf(w, `{"active":%t,"sub":"kratos-1","client_id":"app-1","token_use":"access_token","ext":%s}`, !x.inactive, x.ext)
	})
	mux.HandleFunc("DELETE /admin/oauth2/auth/sessions/consent", func(w http.ResponseWriter, r *http.Request) {
		x.deleted = append(x.deleted, r.URL.RawQuery)
		w.WriteHeader(http.StatusNoContent)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	manager, redis := testRedisServer(t)
	x.redis = redis
	x.config = harukiOAuth2.NewHydraConfig(harukiOAuth2.HydraConfigOptions{
		PublicURL: server.URL, AdminURL: server.URL, RequestTimeout: 5 * time.Second, Withdrawals: manager,
	})
	x.app = fiber.New()
	x.app.Post("/token", handleHydraTokenEndpoint(nil, x.config, DeviceFlowConfig{}, nil))
	return x
}

func (x *codeExchange) send(grantType, code string) (int, string) {
	x.t.Helper()
	form := url.Values{"grant_type": {grantType}, "code": {code}, "client_id": {"app-1"}}
	return postTestForm(x.t, x.app, "/token", form)
}

func postTestForm(t *testing.T, app *fiber.App, path string, form url.Values) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", formURLEncodedMediaType)
	resp, err := app.Test(req, fiber.TestConfig{Timeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

func consentExt(at time.Time) string {
	return fmt.Sprintf(`{"uid":"u-1","granted_at":%d,"consent_request_id":"consent-1"}`, at.UnixMilli())
}

func TestCodeOfAWithdrawnConsentIsRefused(t *testing.T) {
	before := time.Now().Add(-time.Minute)
	for name, tc := range map[string]struct {
		ext      string
		withdraw func(config *harukiOAuth2.HydraConfig) error
		refused  bool
	}{
		"nothing withdrawn": {ext: consentExt(before)},
		"this application": {ext: consentExt(before), refused: true, withdraw: func(config *harukiOAuth2.HydraConfig) error {
			return RevokeHydraConsentSessions(t.Context(), config, "kratos-1", "app-1")
		}},
		"all applications": {ext: consentExt(before), refused: true, withdraw: func(config *harukiOAuth2.HydraConfig) error {
			return RevokeHydraConsentSessions(t.Context(), config, "kratos-1", "")
		}},
		"this authorization": {ext: consentExt(before), refused: true, withdraw: func(config *harukiOAuth2.HydraConfig) error {
			return RevokeHydraConsentSessionByID(t.Context(), config, "consent-1")
		}},
		"everybody's of this application": {ext: consentExt(before), refused: true, withdraw: func(config *harukiOAuth2.HydraConfig) error {
			_, _, err := RevokeHydraClientConsentSessions(t.Context(), config, "app-1", nil)
			return err
		}},
		"given after the withdrawal": {ext: consentExt(time.Now().Add(time.Minute)), withdraw: func(config *harukiOAuth2.HydraConfig) error {
			return RevokeHydraConsentSessions(t.Context(), config, "kratos-1", "")
		}},
		"without a time": {ext: `{"uid":"u-1"}`, refused: true, withdraw: func(config *harukiOAuth2.HydraConfig) error {
			return RevokeHydraConsentSessions(t.Context(), config, "kratos-1", "")
		}},
		"without a session": {ext: `null`, refused: true, withdraw: func(config *harukiOAuth2.HydraConfig) error {
			return RevokeHydraConsentSessions(t.Context(), config, "kratos-1", "")
		}},
		"another application": {ext: consentExt(before), withdraw: func(config *harukiOAuth2.HydraConfig) error {
			return RevokeHydraConsentSessions(t.Context(), config, "kratos-1", "app-2")
		}},
		"another user": {ext: consentExt(before), withdraw: func(config *harukiOAuth2.HydraConfig) error {
			return RevokeHydraConsentSessions(t.Context(), config, "kratos-2", "app-1")
		}},
		"another authorization": {ext: consentExt(before), withdraw: func(config *harukiOAuth2.HydraConfig) error {
			return RevokeHydraConsentSessionByID(t.Context(), config, "consent-2")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			x := newCodeExchange(t, tc.ext)
			if tc.withdraw != nil {
				if err := tc.withdraw(x.config); err != nil {
					t.Fatal(err)
				}
			}
			x.deleted = nil
			status, body := x.send("authorization_code", "c-1")
			if !tc.refused {
				if status != http.StatusOK || !strings.Contains(body, "rt-1") {
					t.Fatalf("status %d, body %s", status, body)
				}
				return
			}
			if status != http.StatusBadRequest || !strings.Contains(body, `"invalid_grant"`) || strings.Contains(body, "at-1") || strings.Contains(body, "rt-1") {
				t.Fatalf("status %d, body %s", status, body)
			}
			if strings.Contains(tc.ext, "consent-1") && !slices.Equal(x.deleted, []string{"consent_request_id=consent-1"}) {
				t.Fatalf("deleted at Hydra: %v", x.deleted)
			}
		})
	}
}

func TestCodeExchangeKeepsHydrasOtherAnswers(t *testing.T) {
	x := newCodeExchange(t, consentExt(time.Now()))
	if status, body := x.send("authorization_code", "used"); status != http.StatusBadRequest || !strings.Contains(body, "from hydra") {
		t.Fatalf("status %d, body %s", status, body)
	}
	x.inactive = true
	if status, _ := x.send("authorization_code", "c-1"); status != http.StatusOK {
		t.Fatalf("a token that Hydra has already ended: status %d", status)
	}
}

// Without the record nobody knows whether the consent stands, so the tokens stay
// here. A refresh does not depend on it: the client would lose its only token.
func TestCodeExchangeNeedsTheRecordOfWithdrawals(t *testing.T) {
	x := newCodeExchange(t, consentExt(time.Now()))
	x.redis.SetError(testRedisLoadingError)
	if status, body := x.send("authorization_code", "c-1"); status != http.StatusServiceUnavailable || strings.Contains(body, "at-1") {
		t.Fatalf("status %d, body %s", status, body)
	}
	if status, body := x.send("refresh_token", ""); status != http.StatusOK || !strings.Contains(body, "rt-1") {
		t.Fatalf("refresh: status %d, body %s", status, body)
	}
}

// Hydra's part of a withdrawal happens even when the record cannot be written,
// and the caller hears that something is missing.
func TestWithdrawalReportsAMissingRecord(t *testing.T) {
	x := newCodeExchange(t, `{}`)
	x.redis.SetError(testRedisLoadingError)
	if err := RevokeHydraConsentSessions(t.Context(), x.config, "kratos-1", "app-1"); err == nil {
		t.Error("the withdrawal for an application succeeded")
	}
	if err := RevokeHydraConsentSessionByID(t.Context(), x.config, "consent-1"); err == nil {
		t.Error("the withdrawal of an authorization succeeded")
	}
	if len(x.deleted) != 2 {
		t.Errorf("deleted at Hydra: %v", x.deleted)
	}
	if revoked, failed, err := RevokeHydraClientConsentSessions(t.Context(), x.config, "app-1", []string{"kratos-1"}); err == nil || revoked != 0 || len(failed) != 1 {
		t.Errorf("for a client: revoked %d, failed %v, %v", revoked, failed, err)
	}
}

func TestWithdrawalsAreForgottenAfterAnHour(t *testing.T) {
	x := newCodeExchange(t, consentExt(time.Now().Add(-time.Minute)))
	if err := RevokeHydraConsentSessions(t.Context(), x.config, "kratos-1", ""); err != nil {
		t.Fatal(err)
	}
	x.redis.FastForward(59 * time.Minute)
	if status, _ := x.send("authorization_code", "c-1"); status != http.StatusBadRequest {
		t.Fatalf("after 59 minutes: status %d", status)
	}
	x.redis.FlushAll()
	if err := RevokeHydraConsentSessions(t.Context(), x.config, "kratos-1", ""); err != nil {
		t.Fatal(err)
	}
	x.redis.FastForward(61 * time.Minute)
	if keys := x.redis.Keys(); len(keys) != 0 {
		t.Fatalf("still there after 61 minutes: %v", keys)
	}
}
