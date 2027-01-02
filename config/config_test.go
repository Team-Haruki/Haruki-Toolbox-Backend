package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestHydraGrantStoreEnvironmentIgnoresEmptyDefaults(t *testing.T) {
	var cfg Config
	cfg.OAuth2.HydraGrantStoreURL = "postgres://yaml.example.test/hydra"
	t.Setenv("HYDRA_GRANT_STORE_URL", "")
	if err := applyEnvOverrides(&cfg); err != nil || cfg.OAuth2.HydraGrantStoreURL != "postgres://yaml.example.test/hydra" {
		t.Fatalf("empty deployment default cleared the Hydra grant store: %v", err)
	}
	t.Setenv("HYDRA_GRANT_STORE_URL", "postgres://env.example.test/hydra")
	if err := applyEnvOverrides(&cfg); err != nil || cfg.OAuth2.HydraGrantStoreURL != "postgres://env.example.test/hydra" {
		t.Fatalf("nonempty deployment override was ignored: %v", err)
	}
}

func TestLoad(t *testing.T) {
	t.Run("reject empty path", func(t *testing.T) {
		if _, err := Load(""); err == nil {
			t.Fatalf("expected Load with empty path to fail")
		}
	})

	t.Run("load config yaml", func(t *testing.T) {
		tmp := t.TempDir()
		cfgPath := filepath.Join(tmp, "cfg.yaml")
		content := []byte("backend:\n  host: 127.0.0.1\n  port: 3000\n")
		if err := os.WriteFile(cfgPath, content, 0600); err != nil {
			t.Fatalf("WriteFile failed: %v", err)
		}

		cfg, err := Load(cfgPath)
		if err != nil {
			t.Fatalf("Load returned error: %v", err)
		}
		if cfg.Backend.Host != "127.0.0.1" {
			t.Fatalf("Backend.Host = %q, want %q", cfg.Backend.Host, "127.0.0.1")
		}
		if cfg.Backend.Port != 3000 {
			t.Fatalf("Backend.Port = %d, want %d", cfg.Backend.Port, 3000)
		}
	})

	t.Run("expand env placeholders in yaml", func(t *testing.T) {
		tmp := t.TempDir()
		cfgPath := filepath.Join(tmp, "cfg.yaml")
		content := []byte("user_system:\n  kratos_public_url: ${KRATOS_PUBLIC_BASE_URL}\n")
		if err := os.WriteFile(cfgPath, content, 0600); err != nil {
			t.Fatalf("WriteFile failed: %v", err)
		}

		t.Setenv("KRATOS_PUBLIC_BASE_URL", "http://kratos-from-env")

		cfg, err := Load(cfgPath)
		if err != nil {
			t.Fatalf("Load returned error: %v", err)
		}
		if cfg.UserSystem.KratosPublicURL != "http://kratos-from-env" {
			t.Fatalf("UserSystem.KratosPublicURL = %q, want %q", cfg.UserSystem.KratosPublicURL, "http://kratos-from-env")
		}
	})

	t.Run("preserve fiber logger placeholders when env is missing", func(t *testing.T) {
		tmp := t.TempDir()
		cfgPath := filepath.Join(tmp, "cfg.yaml")
		content := []byte("backend:\n  access_log: \"[${time}] ${ip} | ${status} - ${latency} ${method} ${path} (Sent: ${bytesSent})\\n\"\n")
		if err := os.WriteFile(cfgPath, content, 0600); err != nil {
			t.Fatalf("WriteFile failed: %v", err)
		}

		cfg, err := Load(cfgPath)
		if err != nil {
			t.Fatalf("Load returned error: %v", err)
		}
		want := "[${time}] ${ip} | ${status} - ${latency} ${method} ${path} (Sent: ${bytesSent})\n"
		if cfg.Backend.AccessLog != want {
			t.Fatalf("Backend.AccessLog = %q, want %q", cfg.Backend.AccessLog, want)
		}
	})

	t.Run("env overrides scalar yaml values", func(t *testing.T) {
		tmp := t.TempDir()
		cfgPath := filepath.Join(tmp, "cfg.yaml")
		content := []byte("backend:\n  port: 3000\nredis:\n  password: from-yaml\n")
		if err := os.WriteFile(cfgPath, content, 0600); err != nil {
			t.Fatalf("WriteFile failed: %v", err)
		}

		t.Setenv("BACKEND_PORT", "4000")
		t.Setenv("BACKEND_INTERNAL_PORT", "4001")
		t.Setenv("REDIS_PASSWORD", "from-env")

		cfg, err := Load(cfgPath)
		if err != nil {
			t.Fatalf("Load returned error: %v", err)
		}
		if cfg.Backend.Port != 4000 {
			t.Fatalf("Backend.Port = %d, want %d", cfg.Backend.Port, 4000)
		}
		if cfg.Backend.InternalPort != 4001 {
			t.Fatalf("Backend.InternalPort = %d, want %d", cfg.Backend.InternalPort, 4001)
		}
		if cfg.Redis.Password != "from-env" {
			t.Fatalf("Redis.Password = %q, want %q", cfg.Redis.Password, "from-env")
		}
	})

	// Falling back to "off" would leave the identity services without the port
	// and nobody told.
	t.Run("reject an internal port that is no number", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "cfg.yaml")
		if err := os.WriteFile(cfgPath, []byte("{}\n"), 0600); err != nil {
			t.Fatalf("WriteFile failed: %v", err)
		}
		t.Setenv("BACKEND_INTERNAL_PORT", "16667/tcp")
		if _, err := Load(cfgPath); err == nil || !strings.Contains(err.Error(), "BACKEND_INTERNAL_PORT") {
			t.Fatalf("Load error = %v, want one that names BACKEND_INTERNAL_PORT", err)
		}
	})

	t.Run("apply defaults", func(t *testing.T) {
		tmp := t.TempDir()
		cfgPath := filepath.Join(tmp, "cfg.yaml")
		content := []byte("{}\n")
		if err := os.WriteFile(cfgPath, content, 0600); err != nil {
			t.Fatalf("WriteFile failed: %v", err)
		}

		cfg, err := Load(cfgPath)
		if err != nil {
			t.Fatalf("Load returned error: %v", err)
		}
		if cfg.Backend.AutoMigrate {
			t.Fatalf("Backend.AutoMigrate = %v, want %v", cfg.Backend.AutoMigrate, false)
		}
		if cfg.Backend.InternalPort != 0 {
			t.Fatalf("Backend.InternalPort = %d, want the port to be off", cfg.Backend.InternalPort)
		}
		if cfg.Backend.ShutdownTimeout != 10 {
			t.Fatalf("Backend.ShutdownTimeout = %d, want %d", cfg.Backend.ShutdownTimeout, 10)
		}
		if cfg.Backend.TransferDrainTimeout != DefaultTransferDrainTimeoutSeconds {
			t.Fatalf("Backend.TransferDrainTimeout = %d, want %d", cfg.Backend.TransferDrainTimeout, DefaultTransferDrainTimeoutSeconds)
		}
		if cfg.UserSystem.SMTP.TimeoutSeconds != 10 {
			t.Fatalf("UserSystem.SMTP.TimeoutSeconds = %d, want %d", cfg.UserSystem.SMTP.TimeoutSeconds, 10)
		}
		if cfg.UserSystem.AuthProvider != "kratos" {
			t.Fatalf("UserSystem.AuthProvider = %q, want %q", cfg.UserSystem.AuthProvider, "kratos")
		}
		if cfg.UserSystem.KratosRequestTimeout != 10 {
			t.Fatalf("UserSystem.KratosRequestTimeout = %d, want %d", cfg.UserSystem.KratosRequestTimeout, 10)
		}
		if cfg.UserSystem.KratosSessionHeader != "X-Session-Token" {
			t.Fatalf("UserSystem.KratosSessionHeader = %q, want %q", cfg.UserSystem.KratosSessionHeader, "X-Session-Token")
		}
		if cfg.UserSystem.KratosSessionCookie != "ory_kratos_session" {
			t.Fatalf("UserSystem.KratosSessionCookie = %q, want %q", cfg.UserSystem.KratosSessionCookie, "ory_kratos_session")
		}
		if cfg.UserSystem.AuthProxyTrustedHeader != "X-Auth-Proxy-Secret" {
			t.Fatalf("UserSystem.AuthProxyTrustedHeader = %q, want %q", cfg.UserSystem.AuthProxyTrustedHeader, "X-Auth-Proxy-Secret")
		}
		if cfg.UserSystem.AuthProxySubjectHeader != "X-Kratos-Identity-Id" {
			t.Fatalf("UserSystem.AuthProxySubjectHeader = %q, want %q", cfg.UserSystem.AuthProxySubjectHeader, "X-Kratos-Identity-Id")
		}
		if cfg.UserSystem.AuthProxyNameHeader != "X-User-Name" {
			t.Fatalf("UserSystem.AuthProxyNameHeader = %q, want %q", cfg.UserSystem.AuthProxyNameHeader, "X-User-Name")
		}
		if cfg.UserSystem.AuthProxyEmailHeader != "X-User-Email" {
			t.Fatalf("UserSystem.AuthProxyEmailHeader = %q, want %q", cfg.UserSystem.AuthProxyEmailHeader, "X-User-Email")
		}
		if cfg.UserSystem.AuthProxyEmailVerifiedHeader != "X-User-Email-Verified" {
			t.Fatalf("UserSystem.AuthProxyEmailVerifiedHeader = %q, want %q", cfg.UserSystem.AuthProxyEmailVerifiedHeader, "X-User-Email-Verified")
		}
		if cfg.UserSystem.AuthProxyUserIDHeader != "X-User-Id" {
			t.Fatalf("UserSystem.AuthProxyUserIDHeader = %q, want %q", cfg.UserSystem.AuthProxyUserIDHeader, "X-User-Id")
		}
		if cfg.UserSystem.AuthProxySessionHeader != "" {
			t.Fatalf("UserSystem.AuthProxySessionHeader = %q, want empty", cfg.UserSystem.AuthProxySessionHeader)
		}
		if cfg.UserSystem.KratosAutoLinkByEmail {
			t.Fatal("UserSystem.KratosAutoLinkByEmail is on without being set")
		}
		if !cfg.UserSystem.KratosAutoProvisionUser {
			t.Fatalf("UserSystem.KratosAutoProvisionUser = %v, want true", cfg.UserSystem.KratosAutoProvisionUser)
		}
	})

	t.Run("reject legacy auth provider aliases", func(t *testing.T) {
		tmp := t.TempDir()
		cfgPath := filepath.Join(tmp, "cfg.yaml")
		content := []byte("user_system:\n  auth_provider: hybrid\n")
		if err := os.WriteFile(cfgPath, content, 0600); err != nil {
			t.Fatalf("WriteFile failed: %v", err)
		}

		if _, err := Load(cfgPath); err == nil {
			t.Fatalf("expected legacy auth provider alias to be rejected")
		}
	})

	t.Run("fallback smtp config from SMTP_CONNECTION_URI", func(t *testing.T) {
		tmp := t.TempDir()
		cfgPath := filepath.Join(tmp, "cfg.yaml")
		content := []byte("{}\n")
		if err := os.WriteFile(cfgPath, content, 0600); err != nil {
			t.Fatalf("WriteFile failed: %v", err)
		}

		t.Setenv("SMTP_CONNECTION_URI", "smtps://no-reply%40mail.example.com:test-pass@smtp.example.com:465")
		t.Setenv("SMTP_FROM_NAME", "Haruki Test Sender")

		cfg, err := Load(cfgPath)
		if err != nil {
			t.Fatalf("Load returned error: %v", err)
		}
		if cfg.UserSystem.SMTP.SMTPAddr != "smtp.example.com" {
			t.Fatalf("SMTPAddr = %q, want %q", cfg.UserSystem.SMTP.SMTPAddr, "smtp.example.com")
		}
		if cfg.UserSystem.SMTP.SMTPPort != 465 {
			t.Fatalf("SMTPPort = %d, want %d", cfg.UserSystem.SMTP.SMTPPort, 465)
		}
		if cfg.UserSystem.SMTP.SMTPMail != "no-reply@mail.example.com" {
			t.Fatalf("SMTPMail = %q, want %q", cfg.UserSystem.SMTP.SMTPMail, "no-reply@mail.example.com")
		}
		if cfg.UserSystem.SMTP.SMTPPass != "test-pass" {
			t.Fatalf("SMTPPass = %q, want %q", cfg.UserSystem.SMTP.SMTPPass, "test-pass")
		}
		if cfg.UserSystem.SMTP.MailName != "Haruki Test Sender" {
			t.Fatalf("MailName = %q, want %q", cfg.UserSystem.SMTP.MailName, "Haruki Test Sender")
		}
	})

	t.Run("smtp uri port overrides default config smtp_port when SMTP_PORT env is unset", func(t *testing.T) {
		tmp := t.TempDir()
		cfgPath := filepath.Join(tmp, "cfg.yaml")
		content := []byte("user_system:\n  smtp:\n    smtp_port: 25\n")
		if err := os.WriteFile(cfgPath, content, 0600); err != nil {
			t.Fatalf("WriteFile failed: %v", err)
		}

		t.Setenv("SMTP_CONNECTION_URI", "smtps://no-reply%40mail.example.com:test-pass@smtp.example.com:465")

		cfg, err := Load(cfgPath)
		if err != nil {
			t.Fatalf("Load returned error: %v", err)
		}
		if cfg.UserSystem.SMTP.SMTPPort != 465 {
			t.Fatalf("SMTPPort = %d, want %d", cfg.UserSystem.SMTP.SMTPPort, 465)
		}
	})

	t.Run("fallback smtp mail from SMTP_FROM_ADDRESS when URI username is empty", func(t *testing.T) {
		tmp := t.TempDir()
		cfgPath := filepath.Join(tmp, "cfg.yaml")
		content := []byte("{}\n")
		if err := os.WriteFile(cfgPath, content, 0600); err != nil {
			t.Fatalf("WriteFile failed: %v", err)
		}

		t.Setenv("SMTP_CONNECTION_URI", "smtps://:test-pass@smtp.example.com:465")
		t.Setenv("SMTP_FROM_ADDRESS", "no-reply@example.com")

		cfg, err := Load(cfgPath)
		if err != nil {
			t.Fatalf("Load returned error: %v", err)
		}
		if cfg.UserSystem.SMTP.SMTPMail != "no-reply@example.com" {
			t.Fatalf("SMTPMail = %q, want %q", cfg.UserSystem.SMTP.SMTPMail, "no-reply@example.com")
		}
	})

	t.Run("env overrides auth proxy session header", func(t *testing.T) {
		tmp := t.TempDir()
		cfgPath := filepath.Join(tmp, "cfg.yaml")
		content := []byte("{}\n")
		if err := os.WriteFile(cfgPath, content, 0600); err != nil {
			t.Fatalf("WriteFile failed: %v", err)
		}

		t.Setenv("AUTH_PROXY_SESSION_HEADER", "X-Auth-Proxy-Session-Id")

		cfg, err := Load(cfgPath)
		if err != nil {
			t.Fatalf("Load returned error: %v", err)
		}
		if cfg.UserSystem.AuthProxySessionHeader != "X-Auth-Proxy-Session-Id" {
			t.Fatalf("UserSystem.AuthProxySessionHeader = %q, want %q", cfg.UserSystem.AuthProxySessionHeader, "X-Auth-Proxy-Session-Id")
		}
	})

	t.Run("previous auth proxy secret", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "cfg.yaml")
		if err := os.WriteFile(cfgPath, []byte("user_system:\n  auth_proxy_previous_trusted_value: from-yaml\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if cfg, err := Load(cfgPath); err != nil || cfg.UserSystem.AuthProxyPreviousTrustedValue != "from-yaml" {
			t.Fatalf("yaml value = %q, err %v", cfg.UserSystem.AuthProxyPreviousTrustedValue, err)
		}
		t.Setenv("OATHKEEPER_PREVIOUS_SHARED_SECRET", "from-env")
		if cfg, err := Load(cfgPath); err != nil || cfg.UserSystem.AuthProxyPreviousTrustedValue != "from-env" {
			t.Fatalf("env value = %q, err %v", cfg.UserSystem.AuthProxyPreviousTrustedValue, err)
		}
		// docker-compose.yml passes the variable on empty when .env leaves it out.
		t.Setenv("AUTH_PROXY_PREVIOUS_TRUSTED_VALUE", "")
		if cfg, err := Load(cfgPath); err != nil || cfg.UserSystem.AuthProxyPreviousTrustedValue != "from-yaml" {
			t.Fatalf("with an empty env value = %q, err %v, want the yaml value", cfg.UserSystem.AuthProxyPreviousTrustedValue, err)
		}
	})
}

func TestLoadGlobalFromEnvOrDefault(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "cfg.yaml")
	content := []byte("user_system:\n  kratos_public_url: http://kratos-public\n  kratos_admin_url: http://kratos-admin\n")
	if err := os.WriteFile(cfgPath, content, 0600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}

	prevCfg := Cfg
	t.Cleanup(func() { Cfg = prevCfg })

	t.Setenv("HARUKI_CONFIG_PATH", cfgPath)
	resolvedPath, err := LoadGlobalFromEnvOrDefault()
	if err != nil {
		t.Fatalf("LoadGlobalFromEnvOrDefault returned error: %v", err)
	}
	if !sameExistingPath(resolvedPath, cfgPath) {
		t.Fatalf("resolvedPath = %q, want %q", resolvedPath, cfgPath)
	}
	if Cfg.UserSystem.KratosPublicURL != "http://kratos-public" {
		t.Fatalf("Cfg.UserSystem.KratosPublicURL = %q, want %q", Cfg.UserSystem.KratosPublicURL, "http://kratos-public")
	}
}

func TestFindConfigPath(t *testing.T) {
	t.Run("finds file in current directory", func(t *testing.T) {
		tmp := t.TempDir()
		filename := "cfg.yaml"
		target := filepath.Join(tmp, filename)
		if err := os.WriteFile(target, []byte("x"), 0600); err != nil {
			t.Fatalf("WriteFile failed: %v", err)
		}

		withWorkingDir(t, tmp, func() {
			got := findConfigPath(filename)
			if !sameExistingPath(got, target) {
				t.Fatalf("findConfigPath returned %q, want %q", got, target)
			}
		})
	})

	t.Run("finds file in parent directory", func(t *testing.T) {
		tmp := t.TempDir()
		filename := "cfg.yaml"
		target := filepath.Join(tmp, filename)
		if err := os.WriteFile(target, []byte("x"), 0600); err != nil {
			t.Fatalf("WriteFile failed: %v", err)
		}

		nested := filepath.Join(tmp, "a", "b")
		if err := os.MkdirAll(nested, 0755); err != nil {
			t.Fatalf("MkdirAll failed: %v", err)
		}

		withWorkingDir(t, nested, func() {
			got := findConfigPath(filename)
			if !sameExistingPath(got, target) {
				t.Fatalf("findConfigPath returned %q, want %q", got, target)
			}
		})
	})

	t.Run("returns filename when not found", func(t *testing.T) {
		tmp := t.TempDir()
		withWorkingDir(t, tmp, func() {
			got := findConfigPath("missing.yaml")
			if got != "missing.yaml" {
				t.Fatalf("findConfigPath returned %q, want %q", got, "missing.yaml")
			}
		})
	})
}

func withWorkingDir(t *testing.T, dir string, fn func()) {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd failed: %v", err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("Chdir(%s) failed: %v", dir, err)
	}
	defer func() {
		if chdirErr := os.Chdir(wd); chdirErr != nil {
			t.Fatalf("failed to restore working directory: %v", chdirErr)
		}
	}()
	fn()
}

func sameExistingPath(a, b string) bool {
	aEval, aErr := filepath.EvalSymlinks(a)
	bEval, bErr := filepath.EvalSymlinks(b)
	if aErr == nil && bErr == nil {
		return aEval == bEval
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// The allowlist was renamed from public_api_allowed_keys to allowed_keys when it
// became the single list for every non-private API. An existing config file must
// keep working: silently serving an empty allowlist would turn every public
// game-data response into {}.
func TestDeprecatedPublicAPIAllowedKeysIsAccepted(t *testing.T) {
	cfg := Config{}
	cfg.Others.DeprecatedPublicAPIAllowedKeys = []string{"userCards", "userDecks"}
	if err := normalizeConfigDefaults(&cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Others.AllowedKeys) != 2 || cfg.Others.AllowedKeys[0] != "userCards" {
		t.Fatalf("deprecated allowlist not adopted: %v", cfg.Others.AllowedKeys)
	}
	if cfg.Others.DeprecatedPublicAPIAllowedKeys != nil {
		t.Fatal("deprecated field was not cleared after folding")
	}
}

// The new spelling wins when both are present, so a half-migrated file is not
// silently governed by the stale list.
func TestNewAllowlistSpellingWinsOverTheDeprecatedOne(t *testing.T) {
	cfg := Config{}
	cfg.Others.AllowedKeys = []string{"new"}
	cfg.Others.DeprecatedPublicAPIAllowedKeys = []string{"old"}
	if err := normalizeConfigDefaults(&cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Others.AllowedKeys) != 1 || cfg.Others.AllowedKeys[0] != "new" {
		t.Fatalf("deprecated list overrode the new one: %v", cfg.Others.AllowedKeys)
	}
}

// PostgreSQL is the only supported source after migration acceptance.
func TestGameDataReadSourceDefaultsToPostgres(t *testing.T) {
	cfg := Config{}
	if err := normalizeConfigDefaults(&cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.GameData.ReadSource != GameDataReadPostgres {
		t.Fatalf("ReadSource = %q, want %q", cfg.GameData.ReadSource, GameDataReadPostgres)
	}
}

func TestUnknownReadSourceIsRejected(t *testing.T) {
	cfg := Config{}
	cfg.GameData.ReadSource = "cassandra"
	if err := normalizeConfigDefaults(&cfg); err == nil {
		t.Fatal("unknown read source accepted")
	}
}

func TestUploadLimitsKeepTheirDefaultsUntilSet(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cfg.yaml")
	if err := os.WriteFile(path, []byte("upload_limits:\n  max_body_mib: 0\n  max_decoded_maps: 7\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	want := DefaultUploadLimits()
	want.MaxDecodedMaps = 7
	if cfg.UploadLimits != want {
		t.Fatalf("upload limits = %+v, want %+v", cfg.UploadLimits, want)
	}
	t.Setenv("UPLOAD_MAX_BODY_MIB", "80")
	t.Setenv("UPLOAD_MAX_DECODED_VALUES", "8")
	t.Setenv("UPLOAD_MAX_DECODED_MAPS", "-1")
	t.Setenv("UPLOAD_MAX_RESTORED_ROWS", "9")
	t.Setenv("UPLOAD_MAX_COMPACT_COLUMNS", "10")
	t.Setenv("UPLOAD_LARGE_DOCUMENTS_MIB", "11")
	if cfg, err = Load(path); err != nil {
		t.Fatal(err)
	}
	want.MaxBodyMiB, want.MaxDecodedValues, want.MaxDecodedMaps, want.MaxRestoredRows, want.MaxCompactColumns = 80, 8, DefaultUploadLimits().MaxDecodedMaps, 9, 10
	want.LargeDocumentsMiB = 11
	if cfg.UploadLimits != want {
		t.Fatalf("upload limits = %+v, want %+v", cfg.UploadLimits, want)
	}
	t.Setenv("UPLOAD_MAX_DECODED_MAPS", "many")
	if _, err = Load(path); err == nil {
		t.Fatal("a limit that is not a number was accepted")
	}
}

func TestOAuth2LoginPolicyIsOffUntilSwitchedOn(t *testing.T) {
	cfg := defaultConfig()
	if cfg.OAuth2.EnforceFreshLogin || cfg.OAuth2.RememberLoginSession || cfg.OAuth2.LoginTransactions || cfg.OAuth2.LinkedLogout ||
		len(cfg.OAuth2.FirstPartyClients) != 0 || cfg.IDP != (IDPConfig{}) {
		t.Fatal("the live frontend needs the switches off by default")
	}
	t.Setenv("OAUTH2_ENFORCE_FRESH_LOGIN", "true")
	t.Setenv("OAUTH2_REMEMBER_LOGIN_SESSION", "true")
	t.Setenv("OAUTH2_LOGIN_TRANSACTIONS", "true")
	t.Setenv("OAUTH2_FIRST_PARTY_CLIENTS", "app-1, app-2,")
	t.Setenv("OAUTH2_LINKED_LOGOUT", "true")
	t.Setenv("KRATOS_BROWSER_URL", "https://auth.example.com")
	t.Setenv("IDP_DB_URL", "postgres://idp@db.example.test/idp")
	t.Setenv("IDP_LOGIN_HOOK_TOKEN", "a-token")
	if err := applyEnvOverrides(&cfg); err != nil {
		t.Fatal(err)
	}
	if !cfg.OAuth2.EnforceFreshLogin || !cfg.OAuth2.RememberLoginSession || !cfg.OAuth2.LoginTransactions || !cfg.OAuth2.LinkedLogout ||
		!slices.Equal(cfg.OAuth2.FirstPartyClients, []string{"app-1", "app-2"}) {
		t.Fatalf("oauth2 = %+v", cfg.OAuth2)
	}
	if want := (IDPConfig{DBURL: "postgres://idp@db.example.test/idp", LoginHookToken: "a-token"}); cfg.IDP != want || cfg.UserSystem.KratosBrowserURL != "https://auth.example.com" {
		t.Fatalf("idp = %+v, kratos_browser_url = %q", cfg.IDP, cfg.UserSystem.KratosBrowserURL)
	}
}

func TestOAuth2DeviceFlowDefaultsAndEnv(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "cfg.yaml")
	content := []byte("oauth2:\n  device_flow:\n    claim_ttl_seconds: 120\n    limits:\n      lookup_user_per_10m: 7\n")
	if err := os.WriteFile(cfgPath, content, 0600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}
	flow := cfg.OAuth2.DeviceFlow
	if flow.Enabled || flow.UserCodeCharset != "BCDFGHJKLMNPQRSTVWXZ" || flow.UserCodeLength != 8 || flow.UserCodeTTL != "10m" {
		t.Fatalf("device flow defaults = %+v", flow)
	}
	// A partial YAML block keeps the defaults of the keys it leaves out.
	if flow.ClaimTTLSeconds != 120 || flow.ApproveLeaseSeconds != 30 || flow.Limits.LookupUserPer10m != 7 || flow.Limits.AuthIssuedGlobalPer10m != 1200 {
		t.Fatalf("partial device flow block = %+v", flow)
	}

	t.Setenv("OAUTH2_DEVICE_FLOW_ENABLED", "true")
	t.Setenv("OAUTH2_DEVICE_FLOW_CLIENT_ALLOWLIST", "haruki-client, other ,")
	t.Setenv("OAUTH2_DEVICE_FLOW_ALLOWED_ORIGINS", "https://a.example.com,https://b.example.com")
	t.Setenv("OAUTH2_DEVICE_FLOW_VERIFICATION_URL", "https://a.example.com/device")
	t.Setenv("OAUTH2_DEVICE_FLOW_HYDRA_ISSUER_URL", "https://issuer.example.com")
	t.Setenv("OAUTH2_DEVICE_FLOW_USER_CODE_CHARSET", "ABCDEFGHJK")
	t.Setenv("OAUTH2_DEVICE_FLOW_USER_CODE_LENGTH", "9")
	t.Setenv("OAUTH2_DEVICE_FLOW_USER_CODE_TTL", "5m")
	cfg, err = Load(cfgPath)
	if err != nil {
		t.Fatalf("Load with env returned error: %v", err)
	}
	flow = cfg.OAuth2.DeviceFlow
	if !flow.Enabled || len(flow.ClientAllowlist) != 2 || flow.ClientAllowlist[1] != "other" || len(flow.AllowedOrigins) != 2 ||
		flow.VerificationURL != "https://a.example.com/device" || flow.HydraIssuerURL != "https://issuer.example.com" ||
		flow.UserCodeCharset != "ABCDEFGHJK" || flow.UserCodeLength != 9 || flow.UserCodeTTL != "5m" {
		t.Fatalf("device flow env overrides = %+v", flow)
	}

	t.Setenv("OAUTH2_DEVICE_FLOW_USER_CODE_LENGTH", "eight")
	if _, err := Load(cfgPath); err == nil {
		t.Fatal("a non-integer OAUTH2_DEVICE_FLOW_USER_CODE_LENGTH must fail")
	}
}

func TestTrustedBrowserOriginsFromEnvironment(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "cfg.yaml")
	if err := os.WriteFile(cfgPath, []byte("user_system:\n  trusted_browser_origins: [\"https://yaml.example.com\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(cfgPath)
	if err != nil || len(cfg.UserSystem.TrustedBrowserOrigins) != 1 {
		t.Fatalf("yaml origins = %v, %v", cfg.UserSystem.TrustedBrowserOrigins, err)
	}
	t.Setenv("TRUSTED_BROWSER_ORIGINS", "https://a.example.com, https://b.example.com,")
	cfg, err = Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.UserSystem.TrustedBrowserOrigins; len(got) != 2 || got[1] != "https://b.example.com" {
		t.Fatalf("environment origins = %v", got)
	}
}

func TestDiagnosticsPortDefaultAndEnvironment(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "cfg.yaml")
	check := func(backend string, want int) {
		t.Helper()
		if err := os.WriteFile(cfgPath, []byte("backend: "+backend+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if cfg, err := Load(cfgPath); err != nil || cfg.Backend.DiagnosticsPort != want {
			t.Errorf("the port next to %s is %d, want %d: %v", backend, cfg.Backend.DiagnosticsPort, want, err)
		}
	}
	check("{port: 8080}", 6060)
	// A backend that already listens on 6060 must keep starting.
	check("{port: 6060}", 6061)
	check("{port: 6060, diagnostics_port: 6060}", 6060) // refused by the validation
	t.Setenv("BACKEND_DIAGNOSTICS_PORT", "6062")
	check("{port: 6060}", 6062)
}

// Without the setting an account is not linked by its address, whether the rest
// of the section is there or not.
func TestLinkingByEmailIsOffUntilSwitchedOn(t *testing.T) {
	load := func(content string) bool {
		t.Helper()
		path := filepath.Join(t.TempDir(), "cfg.yaml")
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		return cfg.UserSystem.KratosAutoLinkByEmail
	}
	for content, want := range map[string]bool{
		"{}\n": false,
		"user_system:\n  kratos_auto_provision_user: true\n": false,
		"user_system:\n  kratos_auto_link_by_email: false\n": false,
		"user_system:\n  kratos_auto_link_by_email: true\n":  true,
	} {
		if got := load(content); got != want {
			t.Errorf("%q: linking = %v, want %v", content, got, want)
		}
	}
	if example, err := Load("../haruki-toolbox-configs.example.yaml"); err != nil || example.UserSystem.KratosAutoLinkByEmail {
		t.Errorf("the example links by address: %v", err)
	}
	t.Setenv("KRATOS_AUTO_LINK_BY_EMAIL", "true")
	if !load("{}\n") {
		t.Error("the environment does not switch it on")
	}
}
