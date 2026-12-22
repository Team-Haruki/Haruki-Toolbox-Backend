package smtp

import (
	"bufio"
	"encoding/base64"
	"io"
	"mime"
	"mime/multipart"
	"net/mail"
	"strings"
	"testing"
	"time"
)

func TestBuildMIMESendsTextAndHTMLParts(t *testing.T) {
	msg := Message{
		Subject: "验证码 | Haruki 工具箱\r\nBcc: victim@example.com",
		HTML:    "<p>" + strings.Repeat("长", 400) + "</p>\n<p>second</p>",
		Text:    "第一行\n第二行",
	}
	raw, err := buildMIME(mail.Address{Name: "Haruki 工具箱", Address: "noreply@example.com"}, []string{"a@example.com", "b@example.com"}, msg, time.Date(2026, 10, 31, 6, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(raw), "\r\n") {
		if len(line) > 998 {
			t.Fatalf("line longer than the SMTP limit: %d", len(line))
		}
	}
	parsed, err := mail.ReadMessage(bufio.NewReader(strings.NewReader(string(raw))))
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Header.Get("Bcc") != "" {
		t.Fatal("header injection through the subject")
	}
	if to, err := parsed.Header.AddressList("To"); err != nil || len(to) != 2 || to[0].Address != "a@example.com" || to[1].Address != "b@example.com" {
		t.Fatalf("to = %v, %v", to, err)
	}
	decoder := new(mime.WordDecoder)
	subject, err := decoder.DecodeHeader(parsed.Header.Get("Subject"))
	if err != nil || subject != "验证码 | Haruki 工具箱 Bcc: victim@example.com" {
		t.Fatalf("subject = %q, %v", subject, err)
	}
	from, err := parsed.Header.AddressList("From")
	if err != nil || len(from) != 1 || from[0].Name != "Haruki 工具箱" || from[0].Address != "noreply@example.com" {
		t.Fatalf("from = %v, %v", from, err)
	}
	if id := parsed.Header.Get("Message-ID"); !strings.HasSuffix(id, "@example.com>") {
		t.Fatalf("Message-ID = %q", id)
	}
	mediaType, params, err := mime.ParseMediaType(parsed.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/alternative" {
		t.Fatalf("content type = %q, %v", mediaType, err)
	}
	reader := multipart.NewReader(parsed.Body, params["boundary"])
	var types []string
	bodies := map[string]string{}
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if part.Header.Get("Content-Transfer-Encoding") != "base64" {
			t.Fatalf("part encoding = %q", part.Header.Get("Content-Transfer-Encoding"))
		}
		decoded, err := io.ReadAll(base64.NewDecoder(base64.StdEncoding, part))
		if err != nil {
			t.Fatal(err)
		}
		partType, partParams, _ := mime.ParseMediaType(part.Header.Get("Content-Type"))
		if partParams["charset"] != "UTF-8" {
			t.Fatalf("charset = %q", partParams["charset"])
		}
		types = append(types, partType)
		bodies[partType] = string(decoded)
	}
	if strings.Join(types, ",") != "text/plain,text/html" {
		t.Fatalf("parts = %v", types)
	}
	if bodies["text/plain"] != "第一行\r\n第二行" || !strings.Contains(bodies["text/html"], "<p>second</p>") {
		t.Fatalf("bodies = %q", bodies)
	}
}

func TestValidRecipients(t *testing.T) {
	got, err := validRecipients([]string{" a@example.com ", "b@example.com"})
	if err != nil || strings.Join(got, ",") != "a@example.com,b@example.com" {
		t.Fatalf("validRecipients = %v, %v", got, err)
	}
	for _, bad := range [][]string{
		nil,
		{""},
		{"a@example.com", " "},
		{"b@example.com\r\nBcc: x@example.com"},
		{"Name <a@example.com>"},
		{"not-an-address"},
	} {
		if got, err := validRecipients(bad); err == nil {
			t.Errorf("validRecipients(%q) = %v, want error", bad, got)
		}
	}
}

func TestSendMessageRejectsBadInputBeforeDialing(t *testing.T) {
	// Port 1 on the loopback address refuses connections; a dial attempt
	// would surface as a different error.
	client := &HarukiSMTPClient{Addr: "127.0.0.1:1", From: "noreply@example.com", Timeout: time.Second}
	full := Message{Subject: "s", HTML: "<p>b</p>", Text: "b"}
	cases := map[string]struct {
		to  []string
		msg Message
	}{
		"bad recipient": {[]string{"a@example.com\r\nBcc: x@example.com"}, full},
		"no recipient":  {nil, full},
		"no text part":  {[]string{"a@example.com"}, Message{Subject: "s", HTML: "<p>b</p>"}},
		"no html part":  {[]string{"a@example.com"}, Message{Subject: "s", Text: "b"}},
		"no subject":    {[]string{"a@example.com"}, Message{HTML: "<p>b</p>", Text: "b"}},
	}
	for name, tc := range cases {
		err := client.SendMessage(tc.to, tc.msg, "")
		if err == nil || strings.Contains(err.Error(), "dial") {
			t.Errorf("%s: err = %v, want a validation error", name, err)
		}
	}
}

func TestSendMessageSendsNothingToInvalidDomains(t *testing.T) {
	client := &HarukiSMTPClient{Addr: "127.0.0.1:1", From: "noreply@example.com", Timeout: time.Second}
	msg := Message{Subject: "s", HTML: "<p>b</p>", Text: "b"}
	if err := client.SendMessage([]string{"1@unconfirmed.invalid", "2@Unconfirmed.INVALID"}, msg, ""); err != nil {
		t.Errorf("a message for nobody: %v", err)
	}
	if err := client.SendMessage([]string{"1@unconfirmed.invalid", "a@example.com"}, msg, ""); err == nil || !strings.Contains(err.Error(), "dial") {
		t.Errorf("err = %v, want an attempt to reach the other recipient", err)
	}
}

func TestSenderNameFallsBackToConfigThenDefault(t *testing.T) {
	client := &HarukiSMTPClient{DisplayName: "Configured"}
	if got := client.senderName("Haruki Bot"); got != "Haruki Bot" {
		t.Fatalf("explicit name = %q", got)
	}
	if got := client.senderName(" "); got != "Configured" {
		t.Fatalf("configured name = %q", got)
	}
	if got := (&HarukiSMTPClient{}).senderName(""); got != DefaultDisplayName {
		t.Fatalf("default name = %q", got)
	}
}
