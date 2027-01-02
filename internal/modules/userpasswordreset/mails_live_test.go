//go:build kratos_live

package userpasswordreset

import (
	"bufio"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"

	json "encoding/json/v2"
)

// liveMailServer takes every mail but those to refused, and returns its address.
func liveMailServer(t *testing.T, refused string) string {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	serve := func(conn net.Conn) {
		defer func() { _ = conn.Close() }()
		say := func(line string) { _, _ = conn.Write([]byte(line + "\r\n")) }
		say("220 live")
		inData := false
		for lines := bufio.NewScanner(conn); lines.Scan(); {
			switch line := lines.Text(); {
			case inData && line != ".":
			case inData:
				inData = false
				say("250 taken")
			case strings.HasPrefix(line, "RCPT") && strings.Contains(line, refused):
				say("550 no such mailbox")
			case line == "DATA":
				inData = true
				say("354 go on")
			case line == "QUIT":
				say("221 bye")
				return
			default:
				say("250 ok")
			}
		}
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serve(conn)
		}
	}()
	return listener.Addr().String()
}

// What support sees of the mails of Kratos itself. An upgrade may change the
// names of the templates, how an address is looked up, or what is hidden.
func TestMailsOfKratosLive(t *testing.T) {
	live := newRecoveryLive(t)
	taken, refused := live.account(true), live.account(true)
	live.sendMails(liveMailServer(t, refused.email))
	sessions := live.backend.service.api.SessionHandler
	mails := func(account liveAccount, status string) []harukiAPIHelper.KratosMail {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
			address, mails, err := sessions.KratosMails(t.Context(), account.id, 20)
			if err != nil || address != strings.ToLower(account.email) {
				t.Fatalf("mails = %s %+v, %v", address, mails, err)
			}
			if len(mails) != 0 && mails[0].Status == status {
				return mails
			}
			if time.Now().After(deadline) {
				t.Fatalf("no mail gets the status %s: %+v", status, mails)
			}
		}
	}
	_, code := live.browser().oldPage(taken)
	live.browser().oldPage(refused)
	for account, status := range map[*liveAccount]string{&taken: "sent", &refused: "abandoned"} {
		if got := mails(*account, status); len(got) != 1 || got[0].Template != "recovery_code_valid" || time.Since(got[0].CreatedAt).Abs() > time.Minute {
			t.Errorf("mails = %+v", got)
		}
	}

	var answer []map[string]any
	if status := live.call(http.MethodGet, live.admin+"/admin/courier/messages?recipient="+url.QueryEscape(taken.email), nil, &answer); status != http.StatusOK || len(answer) != 1 {
		t.Fatalf("%d %+v", status, answer)
	}
	if text, _ := json.Marshal(answer); strings.Contains(string(text), code) {
		t.Errorf("Kratos shows the code: %s", text)
	}

	// Kratos compares the address as it is written. This one is in capitals.
	capital := live.moveTo(taken, "Live."+strings.ToUpper(taken.email))
	if address, got, err := sessions.KratosMails(t.Context(), capital.id, 20); err != nil || address != strings.ToLower(capital.email) || len(got) != 0 {
		t.Errorf("before any mail to the new address: %s %+v, %v", address, got, err)
	}
	browser := live.browser()
	browser.open(browser.send(browser.begin(), url.Values{"email": {capital.email}}))
	mails(capital, "sent")
	nobody := live.account(false)
	if address, got, err := sessions.KratosMails(t.Context(), nobody.id, 20); err != nil || address != nobody.email || len(got) != 0 {
		t.Errorf("without any mail: %s %+v, %v", address, got, err)
	}
}
