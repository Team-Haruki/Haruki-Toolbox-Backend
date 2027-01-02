package userpasswordreset

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiCloudflare "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/cloudflare"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
	harukiSMTP "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/smtp"

	"github.com/alicebob/miniredis/v2"
	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
	_ "github.com/mattn/go-sqlite3"
	goredis "github.com/redis/go-redis/v9"
)

const (
	hookToken = "recovery-hook-test-token"
	owner     = "11111111-1111-4111-8111-111111111111"
	newcomer  = "33333333-3333-4333-8333-333333333333"
)

type testIdentity struct {
	email    string
	verified bool
	status   string
	methods  []string // kinds, as Kratos names them
	sessions int
	active   []string // session IDs, for what ends them one by one
}

// fakeKratosAdmin has the parts of the admin API that a recovery needs.
type fakeKratosAdmin struct {
	sync.Mutex
	identities map[string]*testIdentity
	down       bool
	flows      []string // flow IDs in the order they were made
	codes      []string
	lifetimes  []string
	blocked    chan struct{}
	patches    []string // the paths of each patch
	refuse     func(method, path string) bool
	// late is written after the next removal, as by a change in the settings
	// that was already running.
	late *testIdentity
}

func (k *fakeKratosAdmin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if k.blocked != nil {
		<-k.blocked
	}
	k.Lock()
	defer k.Unlock()
	if k.down {
		http.Error(w, "{}", http.StatusBadGateway)
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/admin/identities/")
	var body []byte
	if r.Method == http.MethodPatch {
		body, _ = io.ReadAll(r.Body)
	}
	if k.refuse != nil && k.refuse(r.Method, r.URL.Path+" "+string(body)) {
		http.Error(w, "{}", http.StatusBadRequest)
		return
	}
	switch {
	case r.Method == http.MethodDelete && strings.HasSuffix(id, "/sessions") && k.identities[strings.TrimSuffix(id, "/sessions")] != nil:
		identity := k.identities[strings.TrimSuffix(id, "/sessions")]
		if identity.sessions == 0 {
			http.NotFound(w, r)
			return
		}
		identity.sessions = 0
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && strings.HasSuffix(id, "/sessions") && r.URL.Query().Get("active") == "true":
		page := []any{} // of two, the newest first
		if identity := k.identities[strings.TrimSuffix(id, "/sessions")]; identity != nil {
			for _, session := range identity.active[:min(2, len(identity.active))] {
				page = append(page, map[string]any{"id": session, "active": true})
			}
		}
		_ = json.MarshalWrite(w, page)
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/admin/sessions/"):
		for _, identity := range k.identities {
			identity.active = slices.DeleteFunc(identity.active, func(session string) bool { return "/admin/sessions/"+session == r.URL.Path })
		}
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && r.URL.Path == "/admin/identities":
		found := []any{}
		for id, identity := range k.identities {
			if identity.email == r.URL.Query().Get("credentials_identifier") {
				found = append(found, k.show(id))
			}
		}
		_ = json.MarshalWrite(w, found)
	case r.Method == http.MethodPost && r.URL.Path == "/admin/recovery/code":
		var body struct {
			IdentityID string `json:"identity_id"`
			ExpiresIn  string `json:"expires_in"`
		}
		if err := json.UnmarshalRead(r.Body, &body); err != nil || k.identities[body.IdentityID] == nil {
			http.Error(w, "{}", http.StatusNotFound)
			return
		}
		flow, code := uuid.NewString(), fmt.Sprintf("%06d", 480000+len(k.codes))
		k.flows, k.codes, k.lifetimes = append(k.flows, flow), append(k.codes, code), append(k.lifetimes, body.ExpiresIn)
		w.WriteHeader(http.StatusCreated)
		_ = json.MarshalWrite(w, map[string]any{
			"recovery_link": "https://toolbox.example.com/user/recovery?flow=" + flow, "recovery_code": code,
			"expires_at": time.Now().Add(recoveryMailLifetime),
		})
	case r.Method == http.MethodGet && k.identities[id] != nil:
		_ = json.MarshalWrite(w, k.show(id))
	case r.Method == http.MethodPatch && k.identities[id] != nil:
		var patch []struct {
			Op, Path string
			Value    any
		}
		if err := json.Unmarshal(body, &patch, json.MatchCaseInsensitiveNames(true)); err != nil {
			http.Error(w, "{}", http.StatusBadRequest)
			return
		}
		identity := *k.identities[id] // all changes or none
		address, paths := identity.email, []string{}
		for _, change := range patch {
			paths = append(paths, change.Path)
			if kind, ok := strings.CutPrefix(change.Path, "/credentials/"); ok && change.Op == "remove" && slices.Contains(identity.methods, kind) {
				identity.methods = slices.DeleteFunc(slices.Clone(identity.methods), func(method string) bool { return method == kind })
				continue
			}
			switch change.Op + " " + change.Path {
			case "replace /verifiable_addresses/0/value":
				address = change.Value.(string)
			case "replace /verifiable_addresses/0/verified":
				identity.verified = change.Value.(bool)
			case "replace /verifiable_addresses/0/status":
				identity.status = change.Value.(string)
			case "add /verifiable_addresses/0/verified_at":
			default: // Kratos knows add, remove and replace
				http.Error(w, "{}", http.StatusBadRequest)
				return
			}
		}
		if address != identity.email { // not the one in the traits
			identity.verified, identity.status = false, "pending"
		}
		k.patches = append(k.patches, strings.Join(paths, " "))
		*k.identities[id] = identity
		_ = json.MarshalWrite(w, k.show(id))
		if k.late != nil && strings.Contains(k.patches[len(k.patches)-1], "/credentials/") {
			*k.identities[id], k.late = *k.late, nil
		}
	default:
		http.NotFound(w, r)
	}
}

func (k *fakeKratosAdmin) show(id string) map[string]any {
	identity := k.identities[id]
	// Kratos has these two entries for every address.
	methods := map[string]any{"password": map[string]any{"config": map[string]any{}}, "webauthn": map[string]any{"config": map[string]any{}}}
	for _, kind := range identity.methods {
		methods[kind] = map[string]any{"type": kind}
		switch kind {
		case "password":
			methods[kind] = map[string]any{"config": map[string]any{"hashed_password": "$2a$12$x"}}
		case "webauthn":
			methods[kind] = map[string]any{"config": map[string]any{"credentials": []any{map[string]any{"id": "AAAA"}}}}
		}
	}
	return map[string]any{
		"id": id, "traits": map[string]any{"email": identity.email}, "credentials": methods,
		"verifiable_addresses": []any{map[string]any{"value": identity.email, "verified": identity.verified, "status": identity.status}},
	}
}

type sentMail struct {
	address string
	message harukiSMTP.Message
}

type recoveryTest struct {
	*testing.T
	app     *fiber.App
	service *recoveryService
	kratos  *fakeKratosAdmin
	redis   *miniredis.Miniredis
	db      *postgresql.Client
	mails   chan sentMail
	mailErr atomic.Pointer[error]
	log     *lockedLog
}

// recoveryTestLog has the log of the test that runs. It is set up once: the mail
// worker outlives the test that gave it a mail and may still write to the log.
var recoveryTestLog lockedLog

func init() {
	harukiLogger.SetDefaultLogger(harukiLogger.NewLogger("Test", "DEBUG", &recoveryTestLog))
}

func newRecoveryTest(t *testing.T) *recoveryTest {
	t.Helper()
	test := &recoveryTest{T: t, app: fiber.New(), redis: miniredis.RunT(t), mails: make(chan sentMail, 50), log: &recoveryTestLog}
	test.log.reset()

	// Kratos marks an address before it asks, so every one is marked here.
	test.kratos = &fakeKratosAdmin{identities: map[string]*testIdentity{
		owner:    {email: "owner@example.com", verified: true, status: "completed"},
		newcomer: {email: "newcomer@example.com", verified: true, status: "completed"},
	}}
	server := httptest.NewServer(test.kratos)
	t.Cleanup(server.Close)
	test.db = enttest.Open(t, "sqlite3", fmt.Sprintf("file:%s?mode=memory&cache=shared&_fk=1", strings.ReplaceAll(t.Name(), "/", "_")))
	t.Cleanup(func() { _ = test.db.Close() })
	// SQLite refuses to write a table twice at once: the audit entry of a request
	// and the entry of its mail.
	test.db.SQLDB().SetMaxOpenConns(1)
	test.db.User.Create().SetID("1000000001").SetName("owner").SetEmail("owner@example.com").SetKratosIdentityID(owner).ExecX(t.Context())

	client := goredis.NewClient(&goredis.Options{Addr: test.redis.Addr(), MaxRetries: -1})
	t.Cleanup(func() { _ = client.Close() })
	sessions := harukiAPIHelper.NewSessionHandler(client, "")
	sessions.ConfigureIdentityProvider("kratos", server.URL, server.URL, "", "", true, true, 5*time.Second, test.db)
	test.service = newRecoveryService(&harukiAPIHelper.HarukiToolboxRouterHelpers{
		Router: test.app, SessionHandler: sessions,
		DBManager: &database.HarukiToolboxDBManager{DB: test.db, Redis: &harukiRedis.HarukiRedisManager{Redis: client}},
	})
	test.service.settle, test.service.lateChange, test.service.latePoll, test.service.retryPause = 20*time.Millisecond, time.Hour, time.Hour, time.Millisecond
	test.service.sendMail = func(address string, message harukiSMTP.Message) error {
		test.mails <- sentMail{address, message}
		if err := test.mailErr.Load(); err != nil {
			return *err
		}
		return nil
	}
	test.app.Post("/send", handleBeginRecovery(test.service, harukiCloudflare.NewClient(harukiCloudflare.Config{Bypass: true})))
	signedIn := func(c fiber.Ctx) error { c.Locals("identityID", c.Get("X-Test-Identity")); return c.Next() }
	test.app.Post("/address/send", signedIn, handleSendAddressCode(test.service, harukiCloudflare.NewClient(harukiCloudflare.Config{Bypass: true})))
	test.app.Post("/address/verify", signedIn, handleVerifyAddress(test.service))
	test.app.Post(RecoveryHookPath, handleRecoveryHook(test.service, hookConfig(t, hookToken)))
	test.app.Post(SettingsHookPath, handleSettingsHook(test.service, hookConfig(t, hookToken)))
	return test
}

type lockedLog struct {
	lock sync.Mutex
	text bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.lock.Lock()
	defer l.lock.Unlock()
	return l.text.Write(p)
}

func (l *lockedLog) reset() {
	l.lock.Lock()
	defer l.lock.Unlock()
	l.text.Reset()
}

func (l *lockedLog) String() string {
	l.lock.Lock()
	defer l.lock.Unlock()
	return l.text.String()
}

// failMail makes the mail server fail for one mail, which begin asks for, and
// waits until the failure is in the log.
func (t *recoveryTest) failMail(address string, begin func()) (flow, code string) {
	t.Helper()
	err := errors.New("no mail today")
	t.mailErr.Store(&err)
	defer t.mailErr.Store(nil)
	begin()
	flow, code = t.mail(address)
	for range 100 {
		if strings.Contains(t.log.String(), err.Error()) {
			return flow, code
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the failure is not in the log:\n%s", t.log)
	return "", ""
}

func (t *recoveryTest) post(path, authorization, body string) (int, http.Header, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	return t.do(req)
}

func (t *recoveryTest) do(req *http.Request) (int, http.Header, string) {
	t.Helper()
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.app.Test(req, fiber.TestConfig{Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(answer)
}

func (t *recoveryTest) begin(email string) (int, http.Header, string) {
	t.Helper()
	return t.post("/send", "", fmt.Sprintf(`{"email":%q,"challengeToken":"x"}`, email))
}

// ask is the question of Kratos about a code from a page of these origins.
func (t *recoveryTest) ask(flowID, identityID string, origins ...string) (int, string) {
	t.Helper()
	t.kratos.Lock()
	email := t.kratos.identities[identityID].email
	t.kratos.Unlock()
	question, err := json.Marshal(recoveryHookPayload{FlowID: flowID, IdentityID: identityID, Email: email, Origins: origins})
	if err != nil {
		t.Fatal(err)
	}
	status, _, answer := t.post(RecoveryHookPath, "Bearer "+hookToken, string(question))
	return status, answer
}

var mailedRecovery = regexp.MustCompile(`(?s)验证码：(\d{6})\n.*\?flow=([0-9a-f-]{36})\n`)

// mail waits for the next mail and returns the flow and the code in it.
func (t *recoveryTest) mail(address string) (flow, code string) {
	t.Helper()
	select {
	case mail := <-t.mails:
		t.kratos.Lock()
		defer t.kratos.Unlock()
		found := mailedRecovery.FindStringSubmatch(mail.message.Text)
		if mail.address != address || found == nil {
			t.Fatalf("mail to %s, want one to %s with a flow and a code:\n%s", mail.address, address, mail.message.Text)
		}
		if i := slices.Index(t.kratos.flows, found[2]); i < 0 || t.kratos.codes[i] != found[1] {
			t.Fatalf("the mail has flow %s with code %s, which Kratos did not make", found[2], found[1])
		}
		return found[2], found[1]
	case <-time.After(5 * time.Second):
		t.Fatalf("no mail to %s; log:\n%s", address, t.log)
		return "", ""
	}
}

func (t *recoveryTest) noMail() {
	t.Helper()
	select {
	case mail := <-t.mails:
		t.Fatalf("unexpected mail to %s", mail.address)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestBegunRecoveryIsAccepted(t *testing.T) {
	test := newRecoveryTest(t)
	for email, identity := range map[string]string{" Owner@Example.com ": owner, "newcomer@example.com": newcomer} {
		// Kratos marks nothing for a code of the admin API.
		test.kratos.identities[identity].verified, test.kratos.identities[identity].status = false, "sent"
		if status, _, answer := test.begin(email); status != fiber.StatusOK {
			t.Fatalf("begin = %d %s", status, answer)
		}
		flow, _ := test.mail(strings.ToLower(strings.TrimSpace(email)))
		if status, answer := test.ask(strings.ToUpper(flow), identity); status != fiber.StatusNoContent || answer != "" {
			t.Fatalf("%s: hook = %d %q, want 204", email, status, answer)
		}
		if marked := test.kratos.identities[identity]; !marked.verified || marked.status != "completed" {
			t.Fatalf("%s: the mailbox had the code, but the address is %+v", email, marked)
		}
	}
	for _, lifetime := range test.kratos.lifetimes {
		if lifetime != "30m0s" {
			t.Errorf("Kratos was told a lifetime of %s", lifetime)
		}
	}
	test.noMail()
}

func TestAnswerDoesNotTellWhetherThereIsAnAccount(t *testing.T) {
	test := newRecoveryTest(t)
	// Kratos does not answer at all until both requests are through.
	test.kratos.blocked = make(chan struct{})
	type reply struct {
		status           int
		retryAfter, body string
	}
	ask := func(email string) (replies []reply) {
		for range recoveryAddressLimit + 1 {
			status, header, body := test.begin(email)
			replies = append(replies, reply{status, header.Get("Retry-After"), body})
		}
		return replies
	}
	known, unknown := ask("owner@example.com"), ask("nobody@example.com")
	close(test.kratos.blocked)
	if fmt.Sprint(known) != fmt.Sprint(unknown) {
		t.Fatalf("answers differ:\n%v\n%v", known, unknown)
	}
	if known[0].status != fiber.StatusOK || known[recoveryAddressLimit].status != fiber.StatusTooManyRequests || known[recoveryAddressLimit].retryAfter != "600" {
		t.Fatalf("answers = %v", known)
	}
	for range recoveryAddressLimit {
		if mail := <-test.mails; mail.address != "owner@example.com" {
			t.Fatalf("mail to %s", mail.address)
		}
	}
	test.noMail()
}

// Whatever others ask for, the address has a mail that works.
func TestMailsStayGoodWhileTheLimitHolds(t *testing.T) {
	if recoveryMailLifetime <= recoveryLimitWindow {
		t.Fatal("a mail has to outlive the limit that keeps another one back")
	}
	test := newRecoveryTest(t)
	var flows []string
	for range recoveryAddressLimit {
		test.begin("owner@example.com")
		flow, _ := test.mail("owner@example.com")
		flows = append(flows, flow)
	}
	if status, _, _ := test.begin("owner@example.com"); status != fiber.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", status)
	}
	test.redis.FastForward(recoveryLimitWindow)
	for _, flow := range flows {
		if status, _ := test.ask(flow, owner); status != fiber.StatusNoContent {
			t.Fatalf("an earlier mail is refused at the end of the window: %d", status)
		}
	}
	if status, _, _ := test.begin("owner@example.com"); status != fiber.StatusOK {
		t.Fatalf("status = %d after the window, want 200", status)
	}
	test.mail("owner@example.com")
}

// A client that is over its limit sends nothing, so it must not use up the
// mails of an address.
func TestLimitedClientDoesNotCountForTheAddress(t *testing.T) {
	test := newRecoveryTest(t)
	for i := range 20 { // the documented number
		if status, _, _ := test.begin(fmt.Sprintf("nobody%d@example.com", i)); status != fiber.StatusOK {
			t.Fatalf("request %d = %d", i, status)
		}
	}
	for range 2 * recoveryAddressLimit {
		if status, _, _ := test.begin("owner@example.com"); status != fiber.StatusTooManyRequests {
			t.Fatalf("status = %d, want 429", status)
		}
	}
	if test.redis.Exists(test.service.addressLimit("owner@example.com").key) {
		t.Fatal("requests over the limit of the client count for the address")
	}
}

func TestClientsOfAnIPv6NetworkShareTheLimit(t *testing.T) {
	test := newRecoveryTest(t)
	test.app = fiber.New(fiber.Config{ProxyHeader: "X-Real-Ip", TrustProxy: true, TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{"0.0.0.0"}}})
	test.app.Post("/send", handleBeginRecovery(test.service, harukiCloudflare.NewClient(harukiCloudflare.Config{Bypass: true})))
	from := func(ip string, request int) int {
		req := httptest.NewRequest(http.MethodPost, "/send", strings.NewReader(fmt.Sprintf(`{"email":"nobody%d@example.com"}`, request)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Real-Ip", ip)
		resp, err := test.app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode
	}
	for i := range recoveryIPLimit {
		if status := from(fmt.Sprintf("2001:db8:0:1::%x", i+1), i); status != fiber.StatusOK {
			t.Fatalf("request %d = %d", i, status)
		}
	}
	for ip, want := range map[string]int{"2001:db8:0:1:ffff::1": fiber.StatusTooManyRequests, "2001:db8:0:2::1": fiber.StatusOK, "192.0.2.1": fiber.StatusOK} {
		if status := from(ip, 100); status != want {
			t.Errorf("%s = %d, want %d", ip, status, want)
		}
	}
}

func TestBeginRejects(t *testing.T) {
	test := newRecoveryTest(t)
	for _, body := range []string{"", "{", `{}`, `{"email":" "}`, `{"email":"nobody"}`, `{"email":"@example.com"}`, `{"email":"a b@example.com"}`} {
		if status, _, _ := test.post("/send", "", body); status != fiber.StatusBadRequest {
			t.Errorf("%q = %d, want 400", body, status)
		}
	}
	test.app.Post("/unchecked", handleBeginRecovery(test.service, nil))
	if status, _, _ := test.post("/unchecked", "", `{"email":"owner@example.com"}`); status != fiber.StatusServiceUnavailable {
		t.Errorf("without a captcha service = %d, want 503", status)
	}
	test.redis.Close()
	if status, _, _ := test.begin("owner@example.com"); status != fiber.StatusServiceUnavailable {
		t.Errorf("without Redis = %d, want 503", status)
	}
	test.noMail()
}

// failedChallenge is an answer of Turnstile, and not an error.
type failedChallenge struct{}

func (failedChallenge) Verify(context.Context, string, string) (*harukiCloudflare.TurnstileResponse, error) {
	return &harukiCloudflare.TurnstileResponse{Success: false}, nil
}

func TestFailedChallengeSendsNothing(t *testing.T) {
	test := newRecoveryTest(t)
	test.app.Post("/challenged", handleBeginRecovery(test.service, failedChallenge{}))
	if status, _, answer := test.post("/challenged", "", `{"email":"owner@example.com","challengeToken":"x"}`); status != fiber.StatusBadRequest {
		t.Fatalf("status = %d %s, want 400", status, answer)
	}
	if keys := test.redis.Keys(); len(keys) != 0 {
		t.Fatalf("the request counts: %q", keys)
	}
	test.noMail()
}

// Kratos gives an address to one identity only, so the two differ together in
// all other tests.
func TestRecordNamesTheIdentity(t *testing.T) {
	test := newRecoveryTest(t)
	test.begin("owner@example.com")
	flow, _ := test.mail("owner@example.com")
	for identity, want := range map[string]bool{owner: true, newcomer: false} {
		if began, err := test.service.began(t.Context(), flow, identity, "owner@example.com"); err != nil || began != want {
			t.Errorf("%s: began = %v %v, want %v", identity, began, err, want)
		}
	}
}

func TestOtherRecoveriesAreRefused(t *testing.T) {
	test := newRecoveryTest(t)
	check := func(flow, identity string) {
		t.Helper()
		status, answer := test.ask(flow, identity)
		var refusal recoveryRefusal
		if err := json.Unmarshal([]byte(answer), &refusal); err != nil || status != fiber.StatusForbidden {
			t.Fatalf("hook = %d %s, want a refusal", status, answer)
		}
		if message := refusal.Messages[0].Messages[0]; message.ID != recoveryRefusedMessageID || message.Text != recoveryRefusedMessage || message.Type != "error" {
			t.Fatalf("message = %+v", message)
		}
	}
	// One that Kratos began. The mail that follows works.
	check(uuid.NewString(), owner)
	flow, _ := test.mail("owner@example.com")
	if status, _ := test.ask(flow, owner); status != fiber.StatusNoContent {
		t.Fatalf("the mail after a refusal is refused: %d", status)
	}
	// One that was begun for somebody else.
	check(flow, newcomer)
	test.mail("newcomer@example.com")

	// The Toolbox knew the address of the owner, but not that of the newcomer.
	if identity := test.kratos.identities[owner]; !identity.verified || identity.status != "completed" {
		t.Errorf("the owner lost the verification: %+v", identity)
	}
	if identity := test.kratos.identities[newcomer]; identity.verified || identity.status != "sent" {
		t.Errorf("the newcomer kept the verification: %+v", identity)
	}

	// Over the limit it is refused as well, and the mails sent so far work.
	for range recoveryAddressLimit {
		check(uuid.NewString(), owner)
	}
	for range recoveryAddressLimit - 1 {
		test.mail("owner@example.com")
	}
	test.noMail()
}

func TestCodeFromThePageOfAnotherSiteIsRefused(t *testing.T) {
	test := newRecoveryTest(t)
	test.service.api.SessionHandler.ConfigureTrustedBrowserOrigins("https://toolbox.example.com/", "https://dev.example.com:8443")
	test.begin("owner@example.com")
	flow, _ := test.mail("owner@example.com")
	for _, origins := range [][]string{nil, {"https://toolbox.example.com"}, {"https://dev.example.com:8443"}} {
		if status, answer := test.ask(flow, owner, origins...); status != fiber.StatusNoContent {
			t.Errorf("%q: hook = %d %s, want 204", origins, status, answer)
		}
	}
	for _, origins := range [][]string{{"https://other.example.com"}, {"https://dev.example.com"}, {"null"}, {""}, {"https://toolbox.example.com", "https://other.example.com"}} {
		status, answer := test.ask(flow, owner, origins...)
		if status != fiber.StatusForbidden || !strings.Contains(answer, fmt.Sprint(foreignRecoveryMessageID)) {
			t.Errorf("%q: hook = %d %s, want a refusal", origins, status, answer)
		}
	}
	// The account asked for this mail and can still use it.
	test.noMail()
	if status, answer := test.ask(uuid.NewString(), owner, "https://other.example.com"); status != fiber.StatusForbidden || !strings.Contains(answer, fmt.Sprint(recoveryRefusedMessageID)) {
		t.Errorf("a recovery that the backend did not begin: hook = %d %s", status, answer)
	}
	test.mail("owner@example.com")
}

// An address that waits for its confirmation is not in the users table yet.
func TestChangedAddressLosesTheMark(t *testing.T) {
	test := newRecoveryTest(t)
	test.kratos.identities[owner].email = "next@example.com"
	test.ask(uuid.NewString(), owner)
	test.mail("next@example.com")
	if test.kratos.identities[owner].verified {
		t.Fatal("the unconfirmed address kept the verification")
	}
	// The former address no longer leads to the account.
	if status, _, _ := test.begin("owner@example.com"); status != fiber.StatusOK {
		t.Fatal(status)
	}
	test.noMail()
}

// The address may change while a mail is under way.
func TestMailToAFormerAddressOpensAndMarksNothing(t *testing.T) {
	test := newRecoveryTest(t)
	test.begin("owner@example.com")
	flow, _ := test.mail("owner@example.com")
	*test.kratos.identities[owner] = testIdentity{email: "next@example.com", status: "sent"}
	if status, answer := test.ask(flow, owner); status != fiber.StatusForbidden {
		t.Fatalf("hook = %d %s, want a refusal", status, answer)
	}
	test.mail("next@example.com")
	// And if it changes between the question and the mark.
	if _, _, err := test.service.confirm(t.Context(), owner, "owner@example.com"); err == nil {
		t.Fatal("no error for an address that the account does not have")
	}
	if identity := test.kratos.identities[owner]; identity.verified {
		t.Fatalf("the new address is verified: %+v", identity)
	}
}

func TestRefusalStandsWhateverFails(t *testing.T) {
	t.Run("Kratos", func(t *testing.T) {
		test := newRecoveryTest(t)
		test.kratos.down = true
		if status, _ := test.ask(uuid.NewString(), newcomer); status != fiber.StatusForbidden {
			t.Fatalf("status = %d, want 403", status)
		}
		test.noMail()
	})
	t.Run("database", func(t *testing.T) {
		test := newRecoveryTest(t)
		_ = test.db.Close()
		if status, _ := test.ask(uuid.NewString(), newcomer); status != fiber.StatusForbidden {
			t.Fatalf("status = %d, want 403", status)
		}
		test.mail("newcomer@example.com")
		if !test.kratos.identities[newcomer].verified {
			t.Fatal("the mark is gone although nobody could tell whether it was there before")
		}
	})
	t.Run("mail", func(t *testing.T) {
		test := newRecoveryTest(t)
		test.failMail("owner@example.com", func() {
			if status, _ := test.ask(uuid.NewString(), owner); status != fiber.StatusForbidden {
				t.Fatalf("status = %d, want 403", status)
			}
		})
	})
	t.Run("Redis", func(t *testing.T) {
		test := newRecoveryTest(t)
		test.begin("owner@example.com")
		flow, _ := test.mail("owner@example.com")
		test.redis.Close()
		for _, identity := range []string{owner, newcomer} {
			if status, _ := test.ask(flow, identity); status != fiber.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503", status)
			}
		}
		if !test.kratos.identities[owner].verified || test.kratos.identities[newcomer].verified {
			t.Fatalf("owner %+v, newcomer %+v; want only the owner verified", test.kratos.identities[owner], test.kratos.identities[newcomer])
		}
		test.noMail()
	})
}

// Kratos lets a recovery go on after some answers that are no 204.
func TestEveryRefusalHasAnErrorStatus(t *testing.T) {
	question := func(flow, identity, email, more string) string {
		return fmt.Sprintf(`{"flow_id":%q,"identity_id":%q,"email":%q%s}`, flow, identity, email, more)
	}
	for name, refused := range map[string]func(test *recoveryTest, flow string) (token, body string){
		"no token": func(_ *recoveryTest, flow string) (string, string) {
			return "", question(flow, owner, "owner@example.com", "")
		},
		"another token": func(_ *recoveryTest, flow string) (string, string) {
			return "x", question(flow, owner, "owner@example.com", "")
		},
		"no JSON": func(*recoveryTest, string) (string, string) { return hookToken, "flow" },
		"no flow": func(*recoveryTest, string) (string, string) {
			return hookToken, question("", owner, "owner@example.com", "")
		},
		"another flow": func(*recoveryTest, string) (string, string) {
			return hookToken, question(uuid.NewString(), owner, "owner@example.com", "")
		},
		"another identity": func(_ *recoveryTest, flow string) (string, string) {
			return hookToken, question(flow, newcomer, "newcomer@example.com", "")
		},
		"another address": func(_ *recoveryTest, flow string) (string, string) {
			return hookToken, question(flow, owner, "next@example.com", "")
		},
		"another site": func(_ *recoveryTest, flow string) (string, string) {
			return hookToken, question(flow, owner, "owner@example.com", `,"origins":["https://other.example.com"]`)
		},
		"no Kratos": func(test *recoveryTest, _ string) (string, string) {
			test.kratos.down = true
			return hookToken, question(uuid.NewString(), owner, "owner@example.com", "")
		},
		"no database": func(test *recoveryTest, _ string) (string, string) {
			_ = test.db.Close()
			return hookToken, question(uuid.NewString(), owner, "owner@example.com", "")
		},
		"no Redis": func(test *recoveryTest, flow string) (string, string) {
			test.redis.Close()
			return hookToken, question(flow, owner, "owner@example.com", "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			test := newRecoveryTest(t)
			test.begin("owner@example.com")
			flow, _ := test.mail("owner@example.com")
			if status, _, _ := test.post(RecoveryHookPath, "Bearer "+hookToken, question(flow, owner, "owner@example.com", "")); status != fiber.StatusNoContent {
				t.Fatalf("the mail itself = %d, want 204", status)
			}
			token, body := refused(test, flow)
			if status, _, answer := test.post(RecoveryHookPath, "Bearer "+token, body); status < 400 {
				t.Fatalf("hook = %d %s, which Kratos may take for a yes", status, answer)
			}
		})
	}
}

func TestHookRejectsRequests(t *testing.T) {
	test := newRecoveryTest(t)
	test.begin("owner@example.com")
	flow, _ := test.mail("owner@example.com")
	body := fmt.Sprintf(`{"flow_id":%q,"identity_id":%q,"email":"owner@example.com"}`, flow, owner)
	for _, authorization := range []string{"", "Bearer", "Bearer wrong", "Basic " + hookToken, hookToken} {
		if status, _, _ := test.post(RecoveryHookPath, authorization, body); status != fiber.StatusUnauthorized {
			t.Errorf("authorization %q = %d, want 401", authorization, status)
		}
	}
	for _, body := range []string{"", "{", "{}", `{"flow_id":"x","identity_id":"y","email":"owner@example.com"}`, fmt.Sprintf(`{"flow_id":%q,"identity_id":%q}`, flow, owner), body + strings.Repeat(" ", maxRecoveryHookBodyBytes)} {
		if status, _, _ := test.post(RecoveryHookPath, "Bearer "+hookToken, body); status != fiber.StatusBadRequest {
			t.Errorf("body %.40q = %d, want 400", body, status)
		}
	}
	test.noMail()
}

// The flow ID and the code are for the mailbox only.
func TestRecoveryCredentialsStayInTheMail(t *testing.T) {
	test := newRecoveryTest(t)
	var answers strings.Builder
	begin := func() {
		_, header, body := test.begin("owner@example.com")
		fmt.Fprintln(&answers, header, body)
	}
	begin()
	flow, code := test.mail("owner@example.com")
	failedFlow, failedCode := test.failMail("owner@example.com", begin)
	for _, identity := range []string{owner, newcomer} {
		_, answer := test.ask(flow, identity)
		fmt.Fprintln(&answers, answer)
	}
	refusedFlow, refusedCode := test.mail("newcomer@example.com")
	test.redis.SetError("Redis is ill")
	_, answer := test.ask(flow, owner)
	fmt.Fprintln(&answers, answer)
	test.redis.SetError("")

	var records strings.Builder
	for _, key := range test.redis.Keys() {
		value, _ := test.redis.Get(key)
		fmt.Fprintln(&records, key, value)
	}
	if strings.Contains(records.String(), "@") {
		t.Errorf("Redis has an address in clear:\n%s", &records)
	}
	for _, secret := range []string{flow, code, failedFlow, failedCode, refusedFlow, refusedCode, hookToken} {
		for place, text := range map[string]string{"the log": test.log.String(), "an answer": answers.String(), "Redis": records.String()} {
			if strings.Contains(text, secret) {
				t.Errorf("%s has %s:\n%s", place, secret, text)
			}
		}
	}
	if !strings.Contains(test.log.String(), "Refused a recovery") {
		t.Errorf("the log does not tell what happened:\n%s", test.log)
	}
}

// What Kratos sends is made by a template that only a live test runs, and which
// is no Go code. So this pins down which member comes from where. Whoever
// changes the template changes it here too and runs the live test.
func checkHookTemplate(t *testing.T, name string, payload reflect.Type, want map[string]string) {
	t.Helper()
	source, err := os.ReadFile("../../../external/kratos/" + name)
	if err != nil {
		t.Fatal(err)
	}
	code := regexp.MustCompile(`(?m)^\s*//.*\n`).ReplaceAllString(string(source), "")
	body, ok := strings.CutPrefix(strings.TrimSpace(code), "function(ctx) {\n")
	body, closed := strings.CutSuffix(body, "\n}")
	if !ok || !closed {
		t.Fatalf("the template is no longer one object made from ctx:\n%s", source)
	}
	sent := map[string]string{}
	for line := range strings.Lines(body) {
		name, value, ok := strings.Cut(strings.TrimSuffix(strings.TrimSpace(line), ","), ": ")
		if !ok {
			t.Fatalf("a line that is no member: %q", line)
		}
		sent[name] = value
	}
	if !maps.Equal(sent, want) {
		t.Errorf("the template sends\n%v\nwant\n%v", sent, want)
	}
	for field := range payload.Fields() {
		if name := field.Tag.Get("json"); want[name] == "" {
			t.Errorf("nothing sends %s", name)
		}
	}
	if payload.NumField() != len(want) {
		t.Errorf("the payload has %d fields, the template sends %d", payload.NumField(), len(want))
	}
}

func TestRecoveryTemplateSendsEveryFieldOfThePayload(t *testing.T) {
	checkHookTemplate(t, "recovery.jsonnet", reflect.TypeFor[recoveryHookPayload](), map[string]string{
		"flow_id":     "ctx.flow.id",
		"identity_id": "ctx.identity.id",
		"email":       "ctx.identity.traits.email",
		"origins":     "std.get(std.get(ctx, 'request_headers', {}), 'Origin', [])",
	})
}
