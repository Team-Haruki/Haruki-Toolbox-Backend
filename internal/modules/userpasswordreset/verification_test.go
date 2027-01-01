package userpasswordreset

import (
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiCloudflare "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/cloudflare"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"
	harukiSMTP "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/smtp"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
)

const newcomerAddress = "newcomer@example.com"

// unverified takes the mark from both addresses, as after a registration.
func (t *recoveryTest) unverified() {
	t.kratos.Lock()
	defer t.kratos.Unlock()
	for _, identity := range t.kratos.identities {
		identity.verified, identity.status = false, "pending"
	}
}

func (t *recoveryTest) moved(id, email string) {
	t.set(id, testIdentity{email: email, status: "pending"})
}

func (t *recoveryTest) as(identity, path, body string) (int, http.Header, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("X-Test-Identity", identity)
	return t.do(req)
}

func (t *recoveryTest) requestCode(identity string) (int, http.Header, string) {
	t.Helper()
	return t.as(identity, "/address/send", `{"challengeToken":"x"}`)
}

func (t *recoveryTest) enterCode(identity, code string) (int, http.Header, string) {
	t.Helper()
	return t.as(identity, "/address/verify", fmt.Sprintf(`{"code":%q}`, code))
}

var mailedAddressCode = regexp.MustCompile(`验证码：(\d{8})\n`)

// addressCode waits for the next mail and returns the code in it.
func (t *recoveryTest) addressCode(address string) string {
	t.Helper()
	select {
	case mail := <-t.mails:
		found := mailedAddressCode.FindStringSubmatch(mail.message.Text)
		if mail.address != address || found == nil {
			t.Fatalf("mail to %s, want one to %s with a code:\n%s", mail.address, address, mail.message.Text)
		}
		return found[1]
	case <-time.After(5 * time.Second):
		t.Fatalf("no mail to %s; log:\n%s", address, t.log)
		return ""
	}
}

// mailedCode asks for a code and takes it from the mailbox.
func (t *recoveryTest) mailedCode(identity, address string) string {
	t.Helper()
	if status, _, answer := t.requestCode(identity); status != fiber.StatusOK {
		t.Fatalf("send = %d %s", status, answer)
	}
	return t.addressCode(address)
}

// otherCode is a code of the right form that is not in the mailbox.
func otherCode(codes ...string) string {
	for n := 0; ; n++ {
		if code := fmt.Sprintf("%0*d", addressCodeDigits, n); !slices.Contains(codes, code) {
			return code
		}
	}
}

func (t *recoveryTest) wantAnswer(status int, message string, gotStatus int, answer string) {
	t.Helper()
	var got struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal([]byte(answer), &got); err != nil || gotStatus != status || got.Message != message {
		t.Fatalf("answer = %d %s, want %d %q", gotStatus, answer, status, message)
	}
}

func (t *recoveryTest) wantEmailInfo(answer, email string, verified bool) {
	t.Helper()
	var got struct {
		Data struct {
			EmailInfo harukiAPIHelper.EmailInfo `json:"emailInfo"`
		} `json:"updatedData"`
	}
	if err := json.Unmarshal([]byte(answer), &got); err != nil || got.Data.EmailInfo != (harukiAPIHelper.EmailInfo{Email: email, Verified: verified}) {
		t.Fatalf("answer = %s, want %s with verified %v", answer, email, verified)
	}
}

func TestMailedCodeVerifiesTheAddress(t *testing.T) {
	test := newRecoveryTest(t)
	test.unverified()
	status, _, answer := test.requestCode(newcomer)
	test.wantAnswer(fiber.StatusOK, "verification code sent", status, answer)
	test.wantEmailInfo(answer, newcomerAddress, false)
	code := test.addressCode(newcomerAddress)
	if got := test.identity(newcomer); got.verified || got.status != "pending" {
		t.Fatalf("the mail alone changed the address: %+v", got)
	}

	status, _, answer = test.enterCode(newcomer, " "+code[:4]+" "+code[4:]+" ")
	test.wantAnswer(fiber.StatusOK, "email address verified", status, answer)
	test.wantEmailInfo(answer, newcomerAddress, true)
	if got := test.identity(newcomer); !got.verified || got.status != "completed" {
		t.Fatalf("the address is %+v", got)
	}
	if test.identity(owner).verified {
		t.Fatal("somebody else's address is verified as well")
	}

	// A form that is sent twice, or a page that does not know yet.
	for _, again := range []func() (int, http.Header, string){
		func() (int, http.Header, string) { return test.enterCode(newcomer, code) },
		func() (int, http.Header, string) { return test.requestCode(newcomer) },
	} {
		status, _, answer = again()
		test.wantAnswer(fiber.StatusOK, "email address is already verified", status, answer)
		test.wantEmailInfo(answer, newcomerAddress, true)
	}
	if len(test.kratos.patches) != 1 {
		t.Errorf("%d changes in Kratos, want 1", len(test.kratos.patches))
	}
	test.noMail()
}

// Whatever was asked for since, the address has a code that works.
func TestAddressCodesStayGoodWhileTheLimitHolds(t *testing.T) {
	if addressCodeLifetime <= recoveryLimitWindow {
		t.Fatal("a code has to outlive the limit that keeps another mail back")
	}
	test := newRecoveryTest(t)
	test.unverified()
	var codes []string
	for range recoveryAddressLimit {
		codes = append(codes, test.mailedCode(newcomer, newcomerAddress))
	}
	status, header, answer := test.requestCode(newcomer)
	test.wantAnswer(fiber.StatusTooManyRequests, "too many verification emails requested", status, answer)
	if got := header.Get("Retry-After"); got != "600" {
		t.Errorf("Retry-After = %q, want 600", got)
	}
	test.noMail()
	test.redis.FastForward(recoveryLimitWindow)
	for _, code := range codes {
		if status, _, answer := test.enterCode(newcomer, code); status != fiber.StatusOK || !test.identity(newcomer).verified {
			t.Fatalf("an earlier code at the end of the window = %d %s", status, answer)
		}
		test.unverified() // as by a change in the settings that ends late
	}
	test.mailedCode(newcomer, newcomerAddress)
}

func TestExpiredCodeIsRefused(t *testing.T) {
	test := newRecoveryTest(t)
	test.unverified()
	first, second := test.mailedCode(newcomer, newcomerAddress), test.mailedCode(newcomer, newcomerAddress)
	keys := test.service.redis().KeyBuilder()
	key, digest := keys.BuildAddressCodesKey(newcomer), keys.AddressCodeDigest(newcomer, newcomerAddress, first)
	until, err := test.redis.ZScore(key, digest)
	if err != nil {
		t.Fatal(err)
	}
	if left := time.Until(time.UnixMilli(int64(until))); left > addressCodeLifetime || left < addressCodeLifetime-time.Minute {
		t.Errorf("a code is valid for %v", left)
	}
	if ttl := test.redis.TTL(key); ttl != addressCodeLifetime {
		t.Errorf("the record is kept for %v", ttl)
	}
	if _, err := test.redis.ZAdd(key, float64(time.Now().Add(-time.Millisecond).UnixMilli()), digest); err != nil {
		t.Fatal(err)
	}
	status, _, answer := test.enterCode(newcomer, first)
	test.wantAnswer(fiber.StatusBadRequest, "invalid verification code", status, answer)

	third := test.mailedCode(newcomer, newcomerAddress)
	if left, _ := test.redis.ZMembers(key); len(left) != 2 {
		t.Errorf("%d codes on record, want the two that are valid", len(left))
	}
	test.redis.FastForward(addressCodeLifetime)
	for _, code := range []string{second, third} {
		status, _, answer = test.enterCode(newcomer, code)
		test.wantAnswer(fiber.StatusBadRequest, "verification code expired or not found", status, answer)
	}
	if test.identity(newcomer).verified {
		t.Fatal("an expired code verified the address")
	}
}

func TestCodeCountsForItsAccountAndAddressOnly(t *testing.T) {
	test := newRecoveryTest(t)
	test.unverified()
	code := test.mailedCode(newcomer, newcomerAddress)
	test.mailedCode(owner, "owner@example.com")
	wrong := func(identity string) {
		t.Helper()
		status, _, answer := test.enterCode(identity, code)
		test.wantAnswer(fiber.StatusBadRequest, "invalid verification code", status, answer)
		if test.identity(identity).verified {
			t.Fatalf("%s is verified with a code that is not for it", identity)
		}
	}
	wrong(owner)
	test.moved(newcomer, "next@example.com")
	wrong(newcomer)
	test.moved(owner, newcomerAddress) // which is free now
	wrong(owner)
	status, _, answer := test.enterCode(uuid.NewString(), code)
	test.wantAnswer(fiber.StatusUnauthorized, "invalid user session", status, answer)

	// The one that asked, at the address it was mailed to.
	test.moved(owner, "owner@example.com")
	test.moved(newcomer, newcomerAddress)
	if status, _, answer := test.enterCode(newcomer, code); status != fiber.StatusOK || !test.identity(newcomer).verified {
		t.Fatalf("the code = %d %s", status, answer)
	}
}

// Between the check of the code and the mark the account can get another address.
func TestAddressThatChangesMeanwhileGetsNoMark(t *testing.T) {
	test := newRecoveryTest(t)
	test.unverified()
	code := test.mailedCode(newcomer, newcomerAddress)
	test.kratos.refuse = func(method, _ string) bool {
		if method == http.MethodPatch {
			*test.kratos.identities[newcomer] = testIdentity{email: "next@example.com", status: "pending"}
		}
		return false
	}
	status, _, answer := test.enterCode(newcomer, code)
	test.wantAnswer(fiber.StatusConflict, "the email address has changed, please request a new code", status, answer)
	if got := test.identity(newcomer); got.verified || got.email != "next@example.com" {
		t.Fatalf("the address is %+v", got)
	}
}

func TestEnteredCodesCountForTheAddress(t *testing.T) {
	test := newRecoveryTest(t)
	test.unverified()
	// Something that no code can be does not count.
	code := test.mailedCode(newcomer, newcomerAddress)
	for _, entered := range []string{"", "1234567", "123456789", "1234567a", "１２３４５６７８", "-1234567"} {
		status, _, answer := test.enterCode(newcomer, entered)
		test.wantAnswer(fiber.StatusBadRequest, "invalid verification code", status, answer)
	}

	codes, former := []string{code}, newcomer
	for try := range addressTryLimit {
		switch try {
		case 3: // a new mail does not start anew
			codes = append(codes, test.mailedCode(newcomer, newcomerAddress))
		case 6: // and neither does another account that has the address by now
			test.moved(newcomer, "next@example.com")
			test.moved(owner, newcomerAddress)
			former = owner
			codes = append(codes, test.mailedCode(owner, newcomerAddress))
		}
		status, _, answer := test.enterCode(former, otherCode(codes...))
		test.wantAnswer(fiber.StatusBadRequest, "invalid verification code", status, answer)
	}
	right := codes[len(codes)-1]
	test.redis.FastForward(addressCodeLifetime / 2)
	for range 3 { // a refused one does not begin the window anew
		status, header, answer := test.enterCode(owner, right)
		test.wantAnswer(fiber.StatusTooManyRequests, "too many verification attempts", status, answer)
		if got := header.Get("Retry-After"); got != "2700" {
			t.Fatalf("Retry-After = %q, want 2700", got)
		}
	}
	if test.identity(owner).verified {
		t.Fatal("verified although no more codes are taken")
	}
	// Another address is not concerned.
	if status, _, answer := test.enterCode(newcomer, test.mailedCode(newcomer, "next@example.com")); status != fiber.StatusOK {
		t.Fatalf("another address = %d %s", status, answer)
	}
	test.redis.FastForward(addressTryWindow - addressCodeLifetime/2)
	if status, _, answer := test.enterCode(owner, test.mailedCode(owner, newcomerAddress)); status != fiber.StatusOK {
		t.Fatalf("after the window = %d %s", status, answer)
	}
}

// Somebody who goes on trying for a year, with a new mail whenever one is to be
// had, has a chance below one in a hundred.
func TestAddressCodeBudget(t *testing.T) {
	if fmt.Sprint(addressCodeSpace) != "1"+strings.Repeat("0", addressCodeDigits) {
		t.Fatalf("%d codes do not fit %d digits", addressCodeSpace, addressCodeDigits)
	}
	tries := float64(365*24*time.Hour) / float64(addressTryWindow) * addressTryLimit
	valid := float64(addressCodeLifetime) / float64(recoveryLimitWindow) * recoveryAddressLimit
	if chance := tries * valid / addressCodeSpace; chance >= 0.01 {
		t.Fatalf("the chance is %.4f", chance)
	}
	seen := map[string]bool{}
	for range 1000 {
		code, err := newAddressCode()
		if err != nil || !isAddressCode(code) {
			t.Fatalf("code %q, %v", code, err)
		}
		seen[code[:1]] = true
	}
	if len(seen) != 10 {
		t.Fatalf("the codes begin with %d different digits", len(seen))
	}
}

func TestAddressMailsHaveLimitsOfTheirOwn(t *testing.T) {
	test := newRecoveryTest(t)
	test.unverified()
	for range recoveryAddressLimit {
		test.mailedCode(owner, "owner@example.com")
	}
	// Whoever used them up, the owner can still recover the account.
	if status, _, answer := test.begin("owner@example.com"); status != fiber.StatusOK {
		t.Fatalf("recovery = %d %s", status, answer)
	}
	test.mail("owner@example.com")

	// One client gets as many mails as for recoveries, whatever the addresses.
	for i := recoveryAddressLimit; i < recoveryIPLimit; i++ {
		address := fmt.Sprintf("newcomer%d@example.com", i)
		test.moved(newcomer, address)
		test.mailedCode(newcomer, address)
	}
	test.moved(newcomer, newcomerAddress)
	for range 2 * recoveryAddressLimit {
		if status, _, _ := test.requestCode(newcomer); status != fiber.StatusTooManyRequests {
			t.Fatalf("status = %d, want 429", status)
		}
	}
	if test.redis.Exists(test.service.addressCodeLimit(newcomerAddress).key) {
		t.Error("requests over the limit of the client count for the address")
	}
	if one, other := addressClientLimit("2001:db8::1"), addressClientLimit("2001:db8:0:0:ffff::1"); one != other || one == addressClientLimit("2001:db8:0:1::1") || one == clientLimit("2001:db8::1") {
		t.Errorf("the counters of clients are %+v and %+v", one, other)
	}
	test.noMail()
}

func TestVerificationThatFails(t *testing.T) {
	const unavailable = "verification service unavailable"
	t.Run("challenge", func(t *testing.T) {
		test := newRecoveryTest(t)
		test.unverified()
		test.app.Post("/challenged", handleSendAddressCode(test.service, failedChallenge{}))
		test.app.Post("/unchecked", handleSendAddressCode(test.service, nil))
		status, _, answer := test.as(newcomer, "/challenged", `{"challengeToken":"x"}`)
		test.wantAnswer(fiber.StatusBadRequest, "captcha verify failed", status, answer)
		status, _, answer = test.as(newcomer, "/unchecked", `{"challengeToken":"x"}`)
		test.wantAnswer(fiber.StatusServiceUnavailable, "captcha service unavailable", status, answer)
		if keys := test.redis.Keys(); len(keys) != 0 {
			t.Fatalf("the request counts: %q", keys)
		}
		test.noMail()
	})
	t.Run("payload", func(t *testing.T) {
		test := newRecoveryTest(t)
		for _, path := range []string{"/address/send", "/address/verify"} {
			if status, _, _ := test.as(newcomer, path, "{"); status != fiber.StatusBadRequest {
				t.Errorf("%s = %d, want 400", path, status)
			}
		}
	})
	t.Run("Kratos", func(t *testing.T) {
		test := newRecoveryTest(t)
		test.unverified()
		code := test.mailedCode(newcomer, newcomerAddress)
		test.kratos.refuse = func(method, _ string) bool { return method == http.MethodPatch }
		status, _, answer := test.enterCode(newcomer, code)
		test.wantAnswer(fiber.StatusServiceUnavailable, unavailable, status, answer)
		test.kratos.refuse, test.kratos.down = nil, true
		for _, ask := range []func() (int, http.Header, string){
			func() (int, http.Header, string) { return test.enterCode(newcomer, code) },
			func() (int, http.Header, string) { return test.requestCode(newcomer) },
		} {
			status, _, answer = ask()
			test.wantAnswer(fiber.StatusServiceUnavailable, unavailable, status, answer)
		}
		test.kratos.down = false
		if status, _, answer := test.enterCode(newcomer, code); status != fiber.StatusOK {
			t.Fatalf("the code is lost: %d %s", status, answer)
		}
		test.noMail()
	})
	t.Run("Redis", func(t *testing.T) {
		test := newRecoveryTest(t)
		test.unverified()
		code := test.mailedCode(newcomer, newcomerAddress)
		test.redis.SetError("Redis is ill")
		status, _, answer := test.enterCode(newcomer, code)
		test.wantAnswer(fiber.StatusServiceUnavailable, unavailable, status, answer)
		status, _, answer = test.requestCode(newcomer)
		test.wantAnswer(fiber.StatusServiceUnavailable, unavailable, status, answer)
		if test.identity(newcomer).verified {
			t.Fatal("verified without a look at the record")
		}
		test.noMail()
	})
	t.Run("mail", func(t *testing.T) {
		test := newRecoveryTest(t)
		test.unverified()
		err := errors.New("no mail today")
		test.mailErr.Store(&err)
		status, _, answer := test.requestCode(newcomer)
		test.wantAnswer(fiber.StatusServiceUnavailable, "failed to send verification email", status, answer)
		if !strings.Contains(test.log.String(), err.Error()) {
			t.Errorf("the log does not say why:\n%s", test.log)
		}
	})
	t.Run("mailbox", func(t *testing.T) {
		test := newRecoveryTest(t)
		test.unverified()
		err := fmt.Errorf("%w: %w", harukiSMTP.ErrRecipientRefused, harukiSMTP.ErrMessageNotAccepted)
		test.mailErr.Store(&err)
		status, _, answer := test.requestCode(newcomer)
		test.wantAnswer(fiber.StatusUnprocessableEntity, harukiAPIHelper.MessageMailboxRefused, status, answer)
		if log := test.log.String(); !strings.Contains(log, err.Error()) || strings.Contains(log, "ERROR") {
			t.Errorf("the log has to give the reason, and not as an error:\n%s", log)
		}
	})
	t.Run("database", func(t *testing.T) {
		test := newRecoveryTest(t)
		test.unverified()
		code := test.mailedCode(newcomer, newcomerAddress)
		_ = test.db.Close()
		status, _, answer := test.requestCode(newcomer)
		test.wantAnswer(fiber.StatusServiceUnavailable, unavailable, status, answer)
		status, _, answer = test.enterCode(newcomer, code)
		test.wantAnswer(fiber.StatusServiceUnavailable, unavailable, status, answer)
		test.noMail()
	})
}

func TestAddressCodesStayInTheMail(t *testing.T) {
	test := newRecoveryTest(t)
	test.unverified()
	var answers strings.Builder
	keep := func(_ int, header http.Header, body string) { fmt.Fprintln(&answers, header, body) }
	keep(test.requestCode(newcomer))
	code := test.addressCode(newcomerAddress)
	err := errors.New("no mail today")
	test.mailErr.Store(&err)
	keep(test.requestCode(newcomer))
	failed := test.addressCode(newcomerAddress)
	test.mailErr.Store(nil)

	var records strings.Builder
	for _, key := range test.redis.Keys() {
		value, _ := test.redis.Get(key)
		members, _ := test.redis.ZMembers(key)
		fmt.Fprintln(&records, key, value, members)
	}
	if text := records.String(); strings.Contains(text, "@") || strings.Contains(text, newcomer) || strings.Count(text, "\n") != 3 {
		t.Errorf("Redis has\n%s", text)
	}
	test.kratos.refuse = func(method, _ string) bool { return method == http.MethodPatch }
	keep(test.enterCode(newcomer, code))
	test.kratos.refuse = nil
	keep(test.enterCode(newcomer, otherCode(code, failed)))
	keep(test.enterCode(newcomer, code))
	keep(test.enterCode(newcomer, failed))

	var entries strings.Builder
	for _, entry := range test.db.SystemLog.Query().AllX(t.Context()) {
		text, err := json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(&entries, string(text))
	}
	for place, text := range map[string]string{"the log": test.log.String(), "an answer": answers.String(), "Redis": records.String(), "the audit log": entries.String()} {
		for _, secret := range []string{code, failed} {
			if strings.Contains(text, secret) {
				t.Errorf("%s has %s:\n%s", place, secret, text)
			}
		}
	}
	if strings.Contains(entries.String()+test.log.String(), newcomerAddress) {
		t.Errorf("a log has the address:\n%s%s", &entries, test.log)
	}
}

func TestVerificationIsInTheAuditLog(t *testing.T) {
	test := newRecoveryTest(t)
	test.unverified()
	for _, identity := range []string{newcomer, owner} {
		address := test.identity(identity).email
		code := test.mailedCode(identity, address)
		test.enterCode(identity, otherCode(code))
		test.enterCode(identity, code)
	}
	var got []string
	for _, entry := range test.db.SystemLog.Query().Order(systemlog.ByID()).AllX(t.Context()) {
		actor := "nobody"
		if entry.ActorUserID != nil && entry.TargetID != nil && *entry.ActorUserID == *entry.TargetID {
			actor = *entry.ActorUserID
		}
		got = append(got, fmt.Sprint(entry.Action, " ", entry.Result, " ", actor, " ", entry.Metadata["reason"], " ", entry.Metadata["identityId"]))
	}
	want := []string{
		"user.email_verification.send success nobody ok " + newcomer,
		"user.email_verification.verify failure nobody code_wrong " + newcomer,
		"user.email_verification.verify success nobody ok " + newcomer,
		"user.email_verification.send success 1000000001 ok <nil>",
		"user.email_verification.verify failure 1000000001 code_wrong <nil>",
		"user.email_verification.verify success 1000000001 ok <nil>",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("entries\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// Only the gateway says who is signed in, and nothing in the request can. Most of
// them have no account of the Toolbox yet.
func TestVerificationNeedsASession(t *testing.T) {
	test := newRecoveryTest(t)
	test.unverified()
	sessions := test.service.api.SessionHandler
	sessions.ConfigureAuthProxy(true, "", "proxy-test-secret", "", "", "", "", "")
	sessions.ConfigureTrustedBrowserOrigins("https://toolbox.example.com")
	RegisterUserResetPasswordRoutes(test.service.api, harukiCloudflare.NewClient(harukiCloudflare.Config{Bypass: true}))
	want := func(status int, message, action string, header map[string]string) {
		t.Helper()
		body := fmt.Sprintf(`{"challengeToken":"x","code":"1","identityId":%q,"email":%q}`, newcomer, newcomerAddress)
		req := httptest.NewRequest(http.MethodPost, "/api/user/me/email-verification/"+action, strings.NewReader(body))
		for name, value := range header {
			req.Header.Set(name, value)
		}
		got, _, answer := test.do(req)
		test.wantAnswer(status, message, got, answer)
	}
	as := func(identity, origin string) map[string]string {
		return map[string]string{"X-Auth-Proxy-Secret": "proxy-test-secret", "X-Kratos-Identity-Id": identity, "Origin": origin}
	}
	const page = "https://toolbox.example.com"
	reached := map[string]struct {
		status  int
		message string
	}{
		"send":   {fiber.StatusServiceUnavailable, "failed to send verification email"}, // there is no mail server here
		"verify": {fiber.StatusBadRequest, "invalid verification code"},
	}
	for action, answer := range reached {
		want(fiber.StatusUnauthorized, "missing auth proxy identity", action, map[string]string{"X-Kratos-Identity-Id": newcomer, "X-Test-Identity": newcomer})
		want(fiber.StatusForbidden, "untrusted request origin", action, as(newcomer, "https://assets.example.com"))
		want(answer.status, answer.message, action, as(newcomer, page))
		want(answer.status, answer.message, action, as(owner, page))
	}
	test.db.User.UpdateOneID("1000000001").SetBanned(true).SetBanReason("test").ExecX(t.Context())
	for action, answer := range reached {
		want(fiber.StatusForbidden, "Your account has been banned: test", action, as(owner, page))
		want(answer.status, answer.message, action, as(newcomer, page))
	}
	_ = test.db.Close()
	for action := range reached {
		want(fiber.StatusServiceUnavailable, "failed to validate user status", action, as(newcomer, page))
	}
	test.noMail()
}
