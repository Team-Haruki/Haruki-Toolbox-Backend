package bootstrap

import (
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	_ "github.com/mattn/go-sqlite3"
)

func loginTransactionConfig() harukiConfig.Config {
	var cfg harukiConfig.Config
	cfg.UserSystem.DBType = "postgres"
	cfg.UserSystem.KratosBrowserURL = "https://auth.example.com"
	cfg.UserSystem.FrontendURL = "https://toolbox.example.com"
	cfg.Backend.InternalPort = 16667
	cfg.Backend.AutoMigrate = true
	cfg.IDP.DBURL = "postgres://idp:secret@127.0.0.1:1/idp?sslmode=disable&connect_timeout=1"
	cfg.IDP.LoginHookToken = "0123456789abcdefABCDEF-_"
	cfg.OAuth2.LoginTransactions = true
	cfg.OAuth2.RememberLoginSession = true
	cfg.OAuth2.FirstPartyClients = []string{"app-1"}
	cfg.OAuth2.LinkedLogout = true
	return cfg
}

func TestValidateLoginTransactionConfig(t *testing.T) {
	withoutTransactions := func(c *harukiConfig.Config) {
		c.OAuth2.LoginTransactions, c.OAuth2.LinkedLogout, c.OAuth2.FirstPartyClients = false, false, nil
	}
	for name, test := range map[string]struct {
		change func(*harukiConfig.Config)
		want   string // in the error; empty: valid
	}{
		"everything":               {func(*harukiConfig.Config) {}, ""},
		"nothing":                  {func(c *harukiConfig.Config) { *c = harukiConfig.Config{} }, ""},
		"the database alone":       {func(c *harukiConfig.Config) { withoutTransactions(c); c.IDP.LoginHookToken = "" }, ""},
		"recording alone":          {func(c *harukiConfig.Config) { withoutTransactions(c); c.UserSystem.KratosBrowserURL = "" }, ""},
		"no database":              {func(c *harukiConfig.Config) { c.IDP.DBURL = " " }, "idp.db_url"},
		"no internal port":         {func(c *harukiConfig.Config) { c.Backend.InternalPort = 0 }, "backend.internal_port"},
		"no token":                 {func(c *harukiConfig.Config) { c.IDP.LoginHookToken = "" }, "idp.login_hook_token"},
		"a short token":            {func(c *harukiConfig.Config) { c.IDP.LoginHookToken = "short" }, "idp.login_hook_token"},
		"a placeholder":            {func(c *harukiConfig.Config) { c.IDP.LoginHookToken = "change-me-login-hook-token" }, "idp.login_hook_token"},
		"a quote in the token":     {func(c *harukiConfig.Config) { c.IDP.LoginHookToken = `0123456789"abcdef` }, "idp.login_hook_token"},
		"no address of Kratos":     {func(c *harukiConfig.Config) { c.UserSystem.KratosBrowserURL = "" }, "user_system.kratos_browser_url"},
		"plain http across a host": {func(c *harukiConfig.Config) { c.UserSystem.KratosBrowserURL = "http://auth.example.com" }, "user_system.kratos_browser_url"},
		"transactions alone": {func(c *harukiConfig.Config) {
			c.OAuth2.LinkedLogout, c.OAuth2.FirstPartyClients, c.OAuth2.RememberLoginSession = false, nil, false
		}, ""},
		"first-party clients alone":                {func(c *harukiConfig.Config) { withoutTransactions(c); c.OAuth2.FirstPartyClients = []string{"app-1"} }, "oauth2.first_party_clients"},
		"linked logout alone":                      {func(c *harukiConfig.Config) { withoutTransactions(c); c.OAuth2.LinkedLogout = true }, "oauth2.linked_logout"},
		"linked logout without a remembered login": {func(c *harukiConfig.Config) { c.OAuth2.RememberLoginSession = false }, "oauth2.remember_login_session"},
	} {
		cfg := loginTransactionConfig()
		test.change(&cfg)
		err := validateLoginTransactionConfig(cfg)
		if (err == nil) != (test.want == "") || (err != nil && !strings.Contains(err.Error(), test.want)) {
			t.Errorf("%s: %v, want an error about %q", name, err, test.want)
		}
		if err != nil && cfg.IDP.LoginHookToken != "" && strings.Contains(err.Error(), cfg.IDP.LoginHookToken) {
			t.Errorf("%s: the error quotes the token: %v", name, err)
		}
	}
}

// A database that does not answer must not keep the backend from starting: only
// sign-ins need it.
func TestIdentityStoreMayBeDownAtTheStart(t *testing.T) {
	cfg := loginTransactionConfig()
	var log strings.Builder
	resources, owner := &applicationResources{logger: harukiLogger.NewLogger("test", "INFO", &log)}, &Application{}
	if err := resources.acquireIdentityStore(cfg, owner); err != nil || resources.identityStore == nil {
		t.Fatalf("store = %v, %v", resources.identityStore, err)
	}
	if !strings.Contains(log.String(), "Sign-ins will not be recorded") || strings.Contains(log.String(), "secret") {
		t.Errorf("log: %s", log.String())
	}
	if err := owner.closeResources(); err != nil {
		t.Error(err)
	}
	if policy := newOAuth2LoginPolicy(cfg, resources.identityStore); policy.Transactions == nil || policy.Transactions.Store != resources.identityStore ||
		!policy.Transactions.LinkedLogout || !slices.Equal(policy.Transactions.FirstPartyClients, []string{"app-1"}) {
		t.Errorf("login policy = %+v", policy)
	}

	resources = &applicationResources{logger: harukiLogger.NewLogger("test", "INFO", io.Discard)}
	if err := resources.acquireIdentityStore(harukiConfig.Config{}, owner); err != nil || resources.identityStore != nil {
		t.Errorf("without idp.db_url: %v, %v", resources.identityStore, err)
	}
	if policy := newOAuth2LoginPolicy(harukiConfig.Config{}, nil); policy.Transactions != nil {
		t.Errorf("login policy by default = %+v", policy)
	}
}

// A database that answers but has no tables would have Kratos refuse every
// sign-in, so the backend does not start. Before Kratos reports sign-ins, it only
// logs the fault.
func TestIdentityStoreWithoutTables(t *testing.T) {
	cfg := loginTransactionConfig()
	cfg.UserSystem.DBType = "sqlite3"
	cfg.IDP.DBURL = "file:" + filepath.Join(t.TempDir(), "idp.db") + "?_fk=1"
	acquire := func(autoMigrate bool, token string) (string, error) {
		t.Helper()
		cfg.Backend.AutoMigrate, cfg.IDP.LoginHookToken = autoMigrate, token
		var log strings.Builder
		resources, owner := &applicationResources{logger: harukiLogger.NewLogger("test", "INFO", &log)}, &Application{}
		err := resources.acquireIdentityStore(cfg, owner)
		if closeErr := owner.closeResources(); closeErr != nil {
			t.Error(closeErr)
		}
		return log.String(), err
	}
	token := cfg.IDP.LoginHookToken
	if _, err := acquire(false, token); err == nil || !strings.Contains(err.Error(), "backend.auto_migrate=false") || !strings.Contains(err.Error(), "login_transactions") {
		t.Errorf("with a hook token: %v, want an error that names the setting and the table", err)
	}
	if log, err := acquire(false, ""); err != nil || !strings.Contains(log, "Sign-ins will not be recorded") {
		t.Errorf("without a hook token: %v, log %q", err, log)
	}
	for _, autoMigrate := range []bool{true, false} {
		if log, err := acquire(autoMigrate, token); err != nil || log != "" {
			t.Errorf("auto_migrate=%t: %v, log %q", autoMigrate, err, log)
		}
	}
}
