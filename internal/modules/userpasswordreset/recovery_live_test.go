//go:build kratos_live

// Live check of account recovery with a real Kratos, configured by
// external/kratos and by the variables that docker-compose.yml gives it. It
// starts Kratos and PostgreSQL from local programs and needs no Docker:
//
//	KRATOS_LIVE_BIN=/path/to/kratos KRATOS_LIVE_POSTGRES_BIN=/path/to/postgres/bin \
//	  go test -tags kratos_live -count=1 -run Live -v ./internal/modules/userpasswordreset
//
// KRATOS_LIVE_SETTINGS can hold further variables for Kratos, with spaces between
// them, that win over those of docker-compose.yml.
package userpasswordreset

import (
	"bytes"
	"cmp"
	"database/sql"
	json "encoding/json/v2"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
	_ "github.com/lib/pq"
	"gopkg.in/yaml.v3"
)

// liveOrigins are the pages that the backend trusts. KRATOS_LIVE_ORIGINS adds
// those of an installation.
var liveOrigins = strings.TrimSuffix("https://toolbox.example.com,https://dev.example.com:8443,"+os.Getenv("KRATOS_LIVE_ORIGINS"), ",")

type recoveryLive struct {
	*testing.T
	backend *recoveryTest
	hook    string // address of the backend
	public  string
	admin   string
	db      *sql.DB
	// settingsHook is the address of the backend for changes in the settings.
	settingsHook string
	// restart ends Kratos and starts it again with the same database. The
	// variables win over those of docker-compose.yml.
	restart func(variables ...string)
	// sendMails starts what hands the mails of Kratos to the mail server at this
	// address. Without it they stay queued.
	sendMails func(mailServer string)
}

func freeAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().String()
}

// start runs a program until stop or the end of the test, and shows its output
// if the test failed.
func start(t *testing.T, env []string, program string, args ...string) (stop func()) {
	t.Helper()
	log := &lockedLog{}
	cmd := exec.Command(program, args...)
	cmd.Env, cmd.Stdout, cmd.Stderr = env, log, log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stop = sync.OnceFunc(func() {
		_ = cmd.Process.Signal(syscall.SIGINT)
		_ = cmd.Wait()
	})
	t.Cleanup(func() {
		stop()
		if t.Failed() {
			lines := strings.Split(log.String(), "\n")
			t.Logf("%s:\n%s", filepath.Base(program), strings.Join(lines[max(0, len(lines)-40):], "\n"))
		}
	})
	return stop
}

func waitUntil(t *testing.T, what string, ready func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !ready(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s is not ready", what)
		}
	}
}

func startLivePostgres(t *testing.T) string {
	t.Helper()
	bin := os.Getenv("KRATOS_LIVE_POSTGRES_BIN")
	directory := filepath.Join(t.TempDir(), "data")
	if output, err := exec.Command(filepath.Join(bin, "initdb"), "-D", directory, "-U", "postgres", "--auth=trust", "-E", "UTF8", "--no-locale").CombinedOutput(); err != nil {
		t.Fatalf("initdb: %v\n%s", err, output)
	}
	address := freeAddress(t)
	host, port, _ := net.SplitHostPort(address)
	start(t, os.Environ(), filepath.Join(bin, "postgres"), "-D", directory, "-p", port, "-c", "listen_addresses="+host, "-c", "unix_socket_directories=")
	return fmt.Sprintf("postgres://postgres@%s/postgres?sslmode=disable", address)
}

var composeVariable = regexp.MustCompile(`\$\{(\w+)(?::-([^}]*)|:\?[^}]*)?\}`)

// liveKratosEnvironment is what docker-compose.yml gives Kratos, with values
// for its variables, and with local addresses.
func liveKratosEnvironment(t *testing.T, root, configDirectory string, values, local map[string]string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "docker-compose.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var compose struct {
		Services map[string]struct {
			Environment map[string]string `yaml:"environment"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(raw, &compose); err != nil {
		t.Fatal(err)
	}
	env := []string{"SQA_OPT_OUT=true"}
	for name, value := range compose.Services["kratos"].Environment {
		if strings.HasSuffix(name, "_PROXY") {
			continue
		}
		if own, ok := local[name]; ok {
			value = own
		}
		value = composeVariable.ReplaceAllStringFunc(value, func(match string) string {
			parts := composeVariable.FindStringSubmatch(match)
			return cmp.Or(values[parts[1]], parts[2])
		})
		env = append(env, name+"="+strings.ReplaceAll(value, "/etc/config/kratos", configDirectory))
	}
	for name, value := range local {
		env = append(env, name+"="+value)
	}
	return env
}

// newRecoveryLive starts Kratos and the backend. It does not look for leaked
// passwords in the internet, unless breachService names a host for it.
func newRecoveryLive(t *testing.T, breachService ...string) *recoveryLive {
	t.Helper()
	kratos := os.Getenv("KRATOS_LIVE_BIN")
	if kratos == "" || os.Getenv("KRATOS_LIVE_POSTGRES_BIN") == "" {
		t.Skip("KRATOS_LIVE_BIN and KRATOS_LIVE_POSTGRES_BIN are not set")
	}
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	configDirectory := filepath.Join(root, "external", "kratos")
	config, err := os.ReadFile(cmp.Or(os.Getenv("KRATOS_LIVE_CONFIG"), filepath.Join(configDirectory, "kratos.yml")))
	if err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(t.TempDir(), "kratos.yml")
	if err := os.WriteFile(configPath, bytes.ReplaceAll(config, []byte("/etc/config/kratos"), []byte(configDirectory)), 0o600); err != nil {
		t.Fatal(err)
	}

	live := &recoveryLive{T: t, backend: newRecoveryTest(t), hook: freeAddress(t), settingsHook: freeAddress(t)}
	live.backend.service.settle = harukiAPIHelper.KratosSettleTime
	dsn := startLivePostgres(t)
	if live.db, err = sql.Open("postgres", dsn); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = live.db.Close() })
	waitUntil(t, "PostgreSQL", func() bool { return live.db.Ping() == nil })

	public, admin := freeAddress(t), freeAddress(t)
	live.public, live.admin = "http://"+public, "http://"+admin
	publicHost, publicPort, _ := net.SplitHostPort(public)
	adminHost, adminPort, _ := net.SplitHostPort(admin)
	breach := map[string]string{"SELFSERVICE_METHODS_PASSWORD_CONFIG_HAVEIBEENPWNED_ENABLED": "false"}
	if len(breachService) == 1 {
		breach = map[string]string{"SELFSERVICE_METHODS_PASSWORD_CONFIG_HAVEIBEENPWNED_HOST": breachService[0]}
	}
	local := map[string]string{
		"TZ":  "UTC", // as in its container
		"DSN": dsn, "SERVE_PUBLIC_HOST": publicHost, "SERVE_PUBLIC_PORT": publicPort, "SERVE_ADMIN_HOST": adminHost, "SERVE_ADMIN_PORT": adminPort,
		"SERVE_PUBLIC_BASE_URL": live.public + "/", "SERVE_ADMIN_BASE_URL": live.admin + "/",
		"SELFSERVICE_FLOWS_RECOVERY_AFTER_HOOKS_0_CONFIG_URL": "http://" + live.hook + RecoveryHookPath,
	}
	for _, method := range append(slices.Collect(maps.Keys(signInMethodNames)), profileMethod) {
		hook := "0"
		if method == "password" {
			hook = "1"
		}
		local["SELFSERVICE_FLOWS_SETTINGS_AFTER_"+strings.ToUpper(method)+"_HOOKS_"+hook+"_CONFIG_URL"] = "http://" + live.settingsHook + strings.Replace(SettingsHookPath, ":method", method, 1)
	}
	maps.Copy(local, breach)
	env := liveKratosEnvironment(t, root, configDirectory, map[string]string{
		"FRONTEND_PUBLIC_URL": "https://toolbox.example.com", "BACKEND_PUBLIC_BASE_URL": "https://toolbox-api.example.com",
		"KRATOS_COOKIE_SECRET": strings.Repeat("c", 32), "KRATOS_CIPHER_SECRET": strings.Repeat("d", 32),
		"SMTP_CONNECTION_URI": "smtp://127.0.0.1:1/", "KRATOS_RECOVERY_HOOK_TOKEN": hookToken,
		"KRATOS_CODE_MAX_SUBMISSIONS": "2", // neither the default nor the value of kratos.yml
	}, local)
	env = append(env, strings.Fields(os.Getenv("KRATOS_LIVE_SETTINGS"))...)
	migrate := exec.Command(kratos, "migrate", "sql", "-e", "--yes", "-c", configPath)
	migrate.Env = env
	if output, err := migrate.CombinedOutput(); err != nil {
		t.Fatalf("migrate: %v\n%s", err, output)
	}
	stop := func() {}
	live.restart = func(variables ...string) {
		stop()
		stop = start(t, slices.Concat(env, variables), kratos, "serve", "-c", configPath, "all")
		waitUntil(t, "Kratos", func() bool {
			resp, err := http.Get(live.admin + "/admin/health/ready")
			if err != nil {
				return false
			}
			defer resp.Body.Close()
			return resp.StatusCode == http.StatusOK
		})
	}
	live.sendMails = func(mailServer string) {
		variables := []string{"COURIER_SMTP_CONNECTION_URI=smtp://" + mailServer + "/?disable_starttls=true", "COURIER_MESSAGE_RETRIES=1"}
		start(t, slices.Concat(env, variables), kratos, "courier", "watch", "-c", configPath)
	}
	live.restart()
	live.backend.service.api.SessionHandler.ConfigureIdentityProvider("kratos", live.public, live.admin, "", "", true, true, 10*time.Second, live.backend.db)
	live.backend.service.api.SessionHandler.ConfigureTrustedBrowserOrigins(strings.Split(liveOrigins, ",")...)
	return live
}

// serve runs the backend at the address where Kratos asks, until stop.
func (l *recoveryLive) serve(token string) (stop func()) {
	l.Helper()
	return l.serveAt(l.hook, RecoveryHookPath, handleRecoveryHook(l.backend.service, hookConfig(l.T, token)))
}

// serveSettings does it for what Kratos tells about changes in the settings. No
// other test needs the mails about them.
func (l *recoveryLive) serveSettings(token string) (stop func()) {
	l.Helper()
	return l.serveAt(l.settingsHook, SettingsHookPath, handleSettingsHook(l.backend.service, hookConfig(l.T, token)))
}

func (l *recoveryLive) serveAt(address, path string, handler fiber.Handler) (stop func()) {
	l.Helper()
	listener, err := net.Listen("tcp", address)
	if err != nil {
		l.Fatal(err)
	}
	app := fiber.New()
	app.Post(path, handler)
	go func() { _ = app.Listener(listener, fiber.ListenConfig{DisableStartupMessage: true}) }()
	return func() { _ = app.Shutdown() }
}

func (l *recoveryLive) call(method, address string, body, into any) int {
	l.Helper()
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			l.Fatal(err)
		}
		reader = bytes.NewReader(encoded)
	}
	req, _ := http.NewRequest(method, address, reader)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		l.Fatal(err)
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(resp.Body)
	if into != nil {
		if err := json.Unmarshal(answer, into); err != nil {
			l.Fatalf("%s %s = %d: %v\n%s", method, address, resp.StatusCode, err, answer)
		}
	}
	return resp.StatusCode
}

// liveAccount is an account that is signed in on another device.
type liveAccount struct {
	id, email, session string
}

// account creates one. A confirmed one also has a Toolbox account, which only
// takes verified addresses.
func (l *recoveryLive) account(confirmed bool) liveAccount {
	l.Helper()
	account := liveAccount{email: "live-" + uuid.NewString() + "@example.com"}
	address := map[string]any{"value": account.email, "via": "email", "verified": confirmed, "status": "sent"}
	if confirmed {
		address["status"] = "completed"
	}
	var identity struct {
		ID string `json:"id"`
	}
	if status := l.call(http.MethodPost, l.admin+"/admin/identities", map[string]any{
		"schema_id": "default", "traits": map[string]any{"email": account.email}, "verifiable_addresses": []any{address},
		"credentials": map[string]any{"password": map[string]any{"config": map[string]any{"password": livePassword}}},
	}, &identity); status != http.StatusCreated {
		l.Fatalf("create identity = %d", status)
	}
	account.id = identity.ID
	if confirmed {
		l.backend.db.User.Create().SetID(account.id[:18]).SetName("live").SetEmail(account.email).SetKratosIdentityID(account.id).ExecX(l.Context())
	}
	var flow struct {
		ID string `json:"id"`
	}
	l.call(http.MethodGet, l.public+"/self-service/login/api", nil, &flow)
	var login struct {
		SessionToken string `json:"session_token"`
	}
	l.call(http.MethodPost, l.public+"/self-service/login?flow="+flow.ID, map[string]any{"method": "password", "identifier": account.email, "password": livePassword}, &login)
	account.session = login.SessionToken
	if !l.signedIn(account) {
		l.Fatal("the account is not signed in on its other device")
	}
	return account
}

func (l *recoveryLive) signedIn(account liveAccount) bool {
	l.Helper()
	req, _ := http.NewRequest(http.MethodGet, l.public+"/sessions/whoami", nil)
	req.Header.Set("X-Session-Token", account.session)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		l.Fatal(err)
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func (l *recoveryLive) sessions(account liveAccount) (count int) {
	l.Helper()
	if err := l.db.QueryRow("SELECT count(*) FROM sessions WHERE identity_id = $1 AND active", account.id).Scan(&count); err != nil {
		l.Fatal(err)
	}
	return count
}

func (l *recoveryLive) verified(account liveAccount) (verified bool, status string) {
	l.Helper()
	var identity struct {
		Addresses []struct {
			Value    string `json:"value"`
			Verified bool   `json:"verified"`
			Status   string `json:"status"`
		} `json:"verifiable_addresses"`
	}
	l.call(http.MethodGet, l.admin+"/admin/identities/"+account.id, nil, &identity)
	if len(identity.Addresses) != 1 || identity.Addresses[0].Value != account.email {
		l.Fatalf("addresses = %+v", identity.Addresses)
	}
	return identity.Addresses[0].Verified, identity.Addresses[0].Status
}

// kratosCode is the code in the latest mail of Kratos itself.
func (l *recoveryLive) kratosCode(account liveAccount) string {
	l.Helper()
	var body string
	if err := l.db.QueryRow("SELECT body FROM courier_messages WHERE recipient = $1 ORDER BY created_at DESC LIMIT 1", account.email).Scan(&body); err != nil {
		l.Fatal(err)
	}
	found := regexp.MustCompile(`验证码：(\d{6})`).FindStringSubmatch(body)
	if found == nil {
		l.Fatalf("no code in the mail of Kratos:\n%s", body)
	}
	return found[1]
}

// liveBrowser keeps cookies and does what the recovery page does.
type liveBrowser struct {
	*recoveryLive
	cookies map[string]string
	origin  string // of the page that sends the form; "" for a client that names none
}

type liveFlow struct {
	ID    string `json:"id"`
	State string `json:"state"`
	UI    struct {
		Action   string `json:"action"`
		Messages []struct {
			ID   int    `json:"id"`
			Text string `json:"text"`
		} `json:"messages"`
		Nodes []struct {
			Attributes struct {
				Name    string `json:"name"`
				Value   any    `json:"value"`
				ID      string `json:"id"`
				OnClick string `json:"onclick"`
				Text    struct {
					Text string `json:"text"`
				} `json:"text"`
			} `json:"attributes"`
		} `json:"nodes"`
	} `json:"ui"`
}

func (f liveFlow) csrfToken() string {
	for _, node := range f.UI.Nodes {
		if node.Attributes.Name == "csrf_token" {
			return fmt.Sprint(node.Attributes.Value)
		}
	}
	return ""
}

func (l *recoveryLive) browser() *liveBrowser {
	return &liveBrowser{l, map[string]string{}, "https://toolbox.example.com"}
}

func (b *liveBrowser) request(method, address string, form url.Values, accept string) (status int, location, body string) {
	b.Helper()
	req, _ := http.NewRequest(method, address, strings.NewReader(form.Encode()))
	req.Header.Set("Accept", accept)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if b.origin != "" {
			req.Header.Set("Origin", b.origin)
		}
	}
	for name, value := range b.cookies {
		req.AddCookie(&http.Cookie{Name: name, Value: value})
	}
	client := http.Client{Timeout: 100 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		b.Fatal(err)
	}
	defer resp.Body.Close()
	for _, cookie := range resp.Cookies() {
		if b.cookies[cookie.Name] = cookie.Value; cookie.MaxAge < 0 || cookie.Value == "" {
			delete(b.cookies, cookie.Name)
		}
	}
	answer, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Get("Location"), string(answer)
}

// open loads the flow of a link to one of the pages.
func (b *liveBrowser) open(link string) (flow liveFlow) {
	b.Helper()
	kind, id, ok := strings.Cut(strings.TrimPrefix(link, "https://toolbox.example.com/user/"), "?flow=")
	if !ok || !slices.Contains([]string{"recovery", "settings", "login", "register", "verification"}, kind) {
		b.Fatalf("%q is no page with a flow", link)
	}
	if kind == "register" {
		kind = "registration"
	}
	status, _, body := b.request(http.MethodGet, b.public+"/self-service/"+kind+"/flows?id="+id, nil, "application/json")
	if err := json.Unmarshal([]byte(body), &flow); err != nil || status != http.StatusOK {
		b.Fatalf("flow = %d %s", status, body)
	}
	return flow
}

// send submits the form of the flow and returns where the browser is sent.
func (b *liveBrowser) send(flow liveFlow, values url.Values) string {
	b.Helper()
	if token := flow.csrfToken(); token != "" {
		values.Set("csrf_token", token)
	}
	if !values.Has("method") {
		values.Set("method", "code")
	}
	status, location, body := b.request(http.MethodPost, flow.UI.Action, values, "text/html")
	if status != http.StatusSeeOther {
		b.Fatalf("form = %d %s", status, body)
	}
	return location
}

// begin starts a recovery at Kratos itself.
func (b *liveBrowser) begin() liveFlow {
	b.Helper()
	_, location, _ := b.request(http.MethodGet, b.public+"/self-service/recovery/browser", nil, "text/html")
	return b.open(location)
}

// oldPage asks Kratos itself for a code, as a page from before the change does.
func (b *liveBrowser) oldPage(account liveAccount) (liveFlow, string) {
	b.Helper()
	flow := b.open(b.send(b.begin(), url.Values{"email": {account.email}}))
	return flow, b.kratosCode(account)
}

func (b *liveBrowser) hasSession() bool { return b.cookies["ory_kratos_session"] != "" }

// wantRefused checks everything that a refused recovery must leave alone.
func (b *liveBrowser) wantRefused(account liveAccount) {
	b.Helper()
	if b.hasSession() || b.sessions(account) != 1 || !b.signedIn(account) {
		b.Fatalf("after a refusal: signed in here %v, %d sessions, other device signed in %v", b.hasSession(), b.sessions(account), b.signedIn(account))
	}
}

// wantAccepted checks that this browser is signed in, and nobody else.
func (b *liveBrowser) wantAccepted(account liveAccount, location string) {
	b.Helper()
	if !strings.HasPrefix(location, "https://toolbox.example.com/user/settings?flow=") {
		b.Fatalf("sent to %s, want the settings page", location)
	}
	if !b.hasSession() || b.sessions(account) != 1 || b.signedIn(account) {
		b.Fatalf("after a recovery: signed in here %v, %d sessions, other device signed in %v", b.hasSession(), b.sessions(account), b.signedIn(account))
	}
}

// moveTo gives the account another address, which nobody has confirmed.
func (l *recoveryLive) moveTo(account liveAccount, email string) liveAccount {
	l.Helper()
	patch := []any{map[string]string{"op": "replace", "path": "/traits/email", "value": email}}
	if status := l.call(http.MethodPatch, l.admin+"/admin/identities/"+account.id, patch, nil); status != http.StatusOK {
		l.Fatalf("change the address = %d", status)
	}
	account.email = email
	return account
}

func (l *recoveryLive) mailedPage(account liveAccount) (link, code string) {
	l.Helper()
	select {
	case mail := <-l.backend.mails:
		found := mailedRecovery.FindStringSubmatch(mail.message.Text)
		if mail.address != account.email || found == nil {
			l.Fatalf("mail to %s:\n%s", mail.address, mail.message.Text)
		}
		return "https://toolbox.example.com/user/recovery?flow=" + found[2], found[1]
	case <-time.After(15 * time.Second):
		l.Fatalf("no mail; log:\n%s", l.backend.log)
		return "", ""
	}
}

func (l *recoveryLive) run(name string, test func(l *recoveryLive)) {
	l.Run(name, func(t *testing.T) {
		sub := *l
		sub.T, sub.backend.T = t, t
		for len(sub.backend.mails) > 0 { // left by a test that failed
			<-sub.backend.mails
		}
		test(&sub)
		sub.backend.noMail()
	})
}

func TestRecoveryLive(t *testing.T) {
	live := newRecoveryLive(t)
	stop, run := live.serve(hookToken), live.run

	run("a mail of the backend", func(l *recoveryLive) {
		account, browser := l.account(true), l.browser()
		if status, _, answer := l.backend.begin(account.email); status != fiber.StatusOK {
			l.Fatalf("begin = %d %s", status, answer)
		}
		link, code := l.mailedPage(account)
		browser.wantAccepted(account, browser.send(browser.open(link), url.Values{"code": {code}}))
	})

	run("the page of another site", func(l *recoveryLive) {
		for _, origin := range []string{"https://other.example.com", "https://toolbox.example.com.other.example", "http://toolbox.example.com", "null"} {
			account, browser := l.account(true), l.browser()
			browser.origin = origin
			l.backend.begin(account.email)
			link, code := l.mailedPage(account)
			next := browser.open(browser.send(browser.open(link), url.Values{"code": {code}}))
			browser.wantRefused(account)
			if len(next.UI.Messages) != 1 || next.UI.Messages[0].ID != foreignRecoveryMessageID || next.UI.Messages[0].Text != foreignRecoveryMessage {
				l.Fatalf("%s: the page shows %+v", origin, next.UI.Messages)
			}
		}
	})

	run("every page that may, and a client that is no browser", func(l *recoveryLive) {
		for _, origin := range append(strings.Split(liveOrigins, ","), "") {
			account, browser := l.account(true), l.browser()
			browser.origin = origin
			l.backend.begin(account.email)
			link, code := l.mailedPage(account)
			browser.wantAccepted(account, browser.send(browser.open(link), url.Values{"code": {code}}))
		}
	})

	run("an address without an account", func(l *recoveryLive) {
		if status, _, _ := l.backend.begin("live-nobody@example.com"); status != fiber.StatusOK {
			l.Fatal(status)
		}
	})

	run("an old page", func(l *recoveryLive) {
		account, browser := l.account(true), l.browser()
		flow, code := browser.oldPage(account)
		next := browser.open(browser.send(flow, url.Values{"code": {code}}))
		browser.wantRefused(account)
		if next.ID == flow.ID || len(next.UI.Messages) != 1 || next.UI.Messages[0].ID != recoveryRefusedMessageID || next.UI.Messages[0].Text != recoveryRefusedMessage {
			l.Fatalf("the page shows %+v", next.UI.Messages)
		}
		if verified, _ := l.verified(account); !verified {
			l.Fatal("the account lost its verified address")
		}
		// The code was used up, and the mail that comes instead works.
		_, retry := browser.oldPage(account)
		if retry == code {
			l.Fatal("Kratos sent the same code again")
		}
		link, mailed := l.mailedPage(account)
		browser.wantAccepted(account, browser.send(browser.open(link), url.Values{"code": {mailed}}))
	})

	run("a client of the API", func(l *recoveryLive) {
		account := l.account(true)
		var flow liveFlow
		l.call(http.MethodGet, l.public+"/self-service/recovery/api", nil, &flow)
		l.call(http.MethodPost, l.public+"/self-service/recovery?flow="+flow.ID, map[string]string{"method": "code", "email": account.email}, nil)
		var answer map[string]any
		status := l.call(http.MethodPost, l.public+"/self-service/recovery?flow="+flow.ID, map[string]string{"method": "code", "code": l.kratosCode(account)}, &answer)
		if encoded, _ := json.Marshal(answer); strings.Contains(string(encoded), "session_token") || !strings.Contains(string(encoded), fmt.Sprint(recoveryRefusedMessageID)) {
			l.Fatalf("answer = %d %s", status, encoded)
		}
		l.browser().wantRefused(account)
		l.mailedPage(account)
	})

	run("an address that nobody confirmed", func(l *recoveryLive) {
		account, browser := l.account(false), l.browser()
		flow, code := browser.oldPage(account)
		browser.send(flow, url.Values{"code": {code}})
		browser.wantRefused(account)
		if verified, status := l.verified(account); verified || status != "sent" {
			l.Fatalf("the address is verified=%v status=%s", verified, status)
		}
		link, mailed := l.mailedPage(account)
		settings := browser.send(browser.open(link), url.Values{"code": {mailed}})
		browser.wantAccepted(account, settings)
		wantVerified := func(when string) {
			l.Helper()
			if verified, status := l.verified(account); !verified || status != "completed" {
				l.Fatalf("%s the address is verified=%v status=%s", when, verified, status)
			}
		}
		wantVerified("after our mail")
		browser.send(browser.open(settings), url.Values{"method": {"password"}, "password": {"another-long-passphrase-2"}})
		wantVerified("after the new password")
		l.backend.removalNotice(account.email)
	})

	run("a mail to a former address", func(l *recoveryLive) {
		account, browser := l.account(true), l.browser()
		l.backend.begin(account.email)
		link, code := l.mailedPage(account)
		stale, err := l.backend.service.api.SessionHandler.KratosRecoveryAccountByID(l.Context(), account.id)
		if err != nil || !stale.Verified {
			l.Fatal(stale, err)
		}
		account = l.moveTo(account, "live-"+uuid.NewString()+"@example.com")
		browser.send(browser.open(link), url.Values{"code": {code}})
		browser.wantRefused(account)
		wantUnverified := func(when string) {
			l.Helper()
			if verified, status := l.verified(account); verified {
				l.Fatalf("%s the new address is verified=%v status=%s", when, verified, status)
			}
		}
		wantUnverified("after a mail to the former one")
		// The address changes right before the mark arrives.
		if err := l.backend.service.api.SessionHandler.SetKratosVerification(l.Context(), stale, true); err != nil {
			l.Fatal(err)
		}
		wantUnverified("after a late mark")
		link, code = l.mailedPage(account)
		browser.wantAccepted(account, browser.send(browser.open(link), url.Values{"code": {code}}))
		l.backend.removalNotice(account.email)
	})

	run("an account without a password", func(l *recoveryLive) {
		account, browser := liveAccount{email: "live-" + uuid.NewString() + "@example.com"}, l.browser()
		if status := l.call(http.MethodPost, l.admin+"/admin/identities", map[string]any{
			"schema_id": "default", "traits": map[string]any{"email": account.email},
			"credentials": map[string]any{"oidc": map[string]any{"config": map[string]any{"providers": []any{map[string]string{"provider": "google", "subject": account.email}}}}},
		}, nil); status != http.StatusCreated {
			l.Fatalf("create identity = %d", status)
		}
		l.backend.begin(account.email)
		link, code := l.mailedPage(account)
		browser.send(browser.open(link), url.Values{"code": {code}})
		if !browser.hasSession() {
			l.Fatal("nobody is signed in")
		}
		l.backend.removalNotice(account.email)
	})

	run("the page of one account for another", func(l *recoveryLive) {
		own, other, browser := l.account(true), l.account(true), l.browser()
		l.backend.begin(own.email)
		link, _ := l.mailedPage(own)
		// The mailed page has no form for an address, so its token is from another one.
		values := url.Values{"email": {other.email}, "csrf_token": {browser.begin().csrfToken()}}
		flow := browser.open(browser.send(browser.open(link), values))
		if !strings.HasSuffix(link, flow.ID) {
			l.Fatal("Kratos took another flow")
		}
		browser.send(flow, url.Values{"code": {l.kratosCode(other)}})
		browser.wantRefused(other)
		browser.wantRefused(own)
		l.mailedPage(other)
	})

	run("the page after an expired one", func(l *recoveryLive) {
		account, browser := l.account(true), l.browser()
		sessions := l.backend.service.api.SessionHandler
		recovery, err := sessions.CreateKratosRecovery(l.Context(), account.id, time.Second)
		if err != nil {
			l.Fatal(err)
		}
		if err := l.backend.service.record(l.Context(), recovery.FlowID, account.id, account.email); err != nil {
			l.Fatal(err)
		}
		expired := browser.open(recovery.Link)
		time.Sleep(1500 * time.Millisecond)
		next := browser.open(browser.send(expired, url.Values{"code": {recovery.Code}}))
		browser.wantRefused(account)
		if next.ID == expired.ID {
			l.Fatal("Kratos kept the expired flow")
		}
		next = browser.open(browser.send(next, url.Values{"email": {account.email}}))
		browser.send(next, url.Values{"code": {l.kratosCode(account)}})
		browser.wantRefused(account)
		l.mailedPage(account)
	})

	run("a code that the backend did not ask for", func(l *recoveryLive) {
		account, browser := l.account(true), l.browser()
		recovery, err := l.backend.service.api.SessionHandler.CreateKratosRecovery(l.Context(), account.id, time.Minute)
		if err != nil {
			l.Fatal(err)
		}
		browser.send(browser.open(recovery.Link), url.Values{"code": {recovery.Code}})
		browser.wantRefused(account)
		l.mailedPage(account)
	})

	run("the number of tries", func(l *recoveryLive) {
		account, browser := l.account(true), l.browser()
		l.backend.begin(account.email)
		link, code := l.mailedPage(account)
		wrong := "000000"
		if code == wrong {
			wrong = "111111"
		}
		// The compose variable says 2.
		for try := 1; try <= 3; try++ {
			next := browser.open(browser.send(browser.open(link), url.Values{"code": {wrong}}))
			text := fmt.Sprint(next.UI.Messages)
			if tooOften := strings.Contains(text, "submitted too often"); tooOften != (try > 2) {
				l.Fatalf("try %d: %s", try, text)
			}
		}
		browser.wantRefused(account)
	})

	unanswered := func(l *recoveryLive) {
		account, browser := l.account(true), l.browser()
		l.backend.begin(account.email)
		link, code := l.mailedPage(account)
		begin := time.Now()
		location := browser.send(browser.open(link), url.Values{"code": {code}})
		l.Logf("sent to %s after %s", strings.Split(location, "?")[0], time.Since(begin).Round(100*time.Millisecond))
		browser.wantRefused(account)
		if verified, _ := l.verified(account); !verified {
			l.Fatal("the account lost its verified address")
		}
	}
	stop()
	stop = live.serve("another-token")
	run("a backend with another token", unanswered)
	stop()
	run("no backend", unanswered)

	stop = live.serve(hookToken)
	run("the backend is back", func(l *recoveryLive) {
		account, browser := l.account(true), l.browser()
		l.backend.begin(account.email)
		link, code := l.mailedPage(account)
		browser.wantAccepted(account, browser.send(browser.open(link), url.Values{"code": {code}}))
	})
	stop()

}
