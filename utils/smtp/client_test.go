package smtp

import (
	"errors"
	"fmt"
	"net"
	stdsmtp "net/smtp"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
)

func TestNormalizeSMTPTimeout(t *testing.T) {
	t.Parallel()

	if got := normalizeSMTPTimeout(0); got != defaultSMTPTimeout {
		t.Fatalf("normalizeSMTPTimeout(0) = %v, want %v", got, defaultSMTPTimeout)
	}
	custom := 3 * time.Second
	if got := normalizeSMTPTimeout(custom); got != custom {
		t.Fatalf("normalizeSMTPTimeout(custom) = %v, want %v", got, custom)
	}
}

func TestSendMailClassifiesDataAcceptance(t *testing.T) {
	for _, tc := range []struct {
		name, rejectCommand, dataReply, quitReply string
		failureStage                              string
		definiteRejection, recipientRefused       bool
	}{
		{name: "authentication refused", rejectCommand: "AUTH PLAIN ", failureStage: "authenticate", definiteRejection: true},
		{name: "sender refused", rejectCommand: "MAIL FROM:", failureStage: "mail from", definiteRejection: true},
		{name: "recipient refused", rejectCommand: "RCPT TO:", failureStage: "recipient", definiteRejection: true},
		{name: "data command refused", rejectCommand: "DATA", failureStage: "get data writer", definiteRejection: true},
		{name: "data rejected", dataReply: "550 rejected for recipient@example.test", failureStage: "close data writer", definiteRejection: true},
		{name: "address refused with the data", dataReply: "554 5.1.1 recipient@example.test unknown", failureStage: "close data writer", definiteRejection: true, recipientRefused: true},
		{name: "reply lost after data", failureStage: "close data writer"},
		{name: "quit failed after accepted data", dataReply: "250 queued", quitReply: "421 closing"},
		{name: "accepted", dataReply: "250 queued", quitReply: "221 closing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clientConn, serverConn := net.Pipe()
			defer clientConn.Close()
			defer serverConn.Close()
			deadline := time.Now().Add(3 * time.Second)
			_ = clientConn.SetDeadline(deadline)
			_ = serverConn.SetDeadline(deadline)
			serverResult := make(chan error, 1)
			go func() {
				defer serverConn.Close()
				serverResult <- simulateSMTPAcceptance(textproto.NewConn(serverConn), tc.rejectCommand, tc.dataReply, tc.quitReply)
			}()

			client, err := stdsmtp.NewClient(clientConn, "localhost")
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			err = sendMailWithClient(client, stdsmtp.PlainAuth("", "fixture", "fixture", "localhost"),
				"sender@example.test", []string{"recipient@example.test"}, []byte("fixture message"))
			if tc.failureStage == "" {
				if err != nil {
					t.Fatalf("accepted message returned an error: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.failureStage) || errors.Is(err, ErrMessageNotAccepted) != tc.definiteRejection || errors.Is(err, ErrRecipientRefused) != tc.recipientRefused {
				t.Fatalf("unexpected classification: %v", err)
			} else if strings.Contains(strings.ToLower(err.Error()), "recipient@") {
				t.Fatalf("the error names the recipient: %v", err)
			}
			if err := <-serverResult; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestMessageRefusedTellsAnAddressFromOtherRefusals(t *testing.T) {
	t.Parallel()

	ses := func(code string) string {
		return `5.0.0 Error: transaction failed. Detailed error:  ##SES-response-json:{"Response":{"RequestId":"fixture","Error":{"Code":"` + code + `","Message":"fixture"}}}`
	}
	for _, tc := range []struct {
		name  string
		err   error
		match bool
	}{
		{"mailbox refuses", &textproto.Error{Code: 554, Msg: ses("FailedOperation.RejectedByRecipients")}, true},
		{"address on the list of failed ones", &textproto.Error{Code: 554, Msg: ses("FailedOperation.EmailAddrInBlacklist")}, true},
		{"invalid address", &textproto.Error{Code: 554, Msg: ses("InvalidParameterValue.ReceiverEmailInvalid")}, true},
		{"unknown mailbox", &textproto.Error{Code: 550, Msg: "5.1.1 User unknown"}, true},
		{"unknown domain", &textproto.Error{Code: 550, Msg: "5.1.2 Bad destination"}, true},
		{"disabled mailbox", &textproto.Error{Code: 550, Msg: "5.2.1"}, true},
		{"too many mails", &textproto.Error{Code: 554, Msg: ses("FailedOperation.FrequencyLimit")}, false},
		{"quota used up", &textproto.Error{Code: 554, Msg: ses("FailedOperation.ExceedSendLimit")}, false},
		{"refused text", &textproto.Error{Code: 550, Msg: "5.7.1 Message refused"}, false},
		{"full mailbox", &textproto.Error{Code: 552, Msg: "5.2.2 Mailbox full"}, false},
		{"another code that contains one", &textproto.Error{Code: 550, Msg: "15.1.1.9 fixture 5.1.10 fixture"}, false},
		{"refused for now", &textproto.Error{Code: 450, Msg: ses("FailedOperation.RejectedByRecipients")}, false},
		{"no reply of the server", errors.New("RejectedByRecipients"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := messageRefused(fmt.Errorf("fixture: %w", tc.err))
			if errors.Is(err, ErrRecipientRefused) != tc.match || !errors.Is(err, ErrMessageNotAccepted) {
				t.Fatalf("unexpected classification: %v", err)
			}
		})
	}
}

func simulateSMTPAcceptance(server *textproto.Conn, rejectCommand, dataReply, quitReply string) error {
	if err := server.PrintfLine("220 fixture"); err != nil {
		return err
	}
	exchanges := []struct{ command, reply string }{
		{"EHLO ", "250 AUTH PLAIN"},
		{"AUTH PLAIN ", "235 authenticated"},
		{"MAIL FROM:", "250 sender accepted"},
		{"RCPT TO:", "250 recipient accepted"},
		{"DATA", "354 send data"},
	}
	for _, exchange := range exchanges {
		line, err := server.ReadLine()
		if err != nil || !strings.HasPrefix(line, exchange.command) {
			return fmt.Errorf("waiting for %s: unexpected command or read error %v", exchange.command, err)
		}
		if exchange.command == rejectCommand {
			if rejectCommand == "RCPT TO:" || rejectCommand == "DATA" { // servers like to repeat the address
				return server.PrintfLine("550 <Recipient@example.test> refused")
			}
			return server.PrintfLine("550 refused")
		}
		if err := server.PrintfLine("%s", exchange.reply); err != nil {
			return err
		}
	}
	if _, err := server.ReadDotBytes(); err != nil || dataReply == "" {
		return err
	}
	if err := server.PrintfLine("%s", dataReply); err != nil || quitReply == "" {
		return err
	}
	line, err := server.ReadLine()
	if err != nil || line != "QUIT" {
		return fmt.Errorf("waiting for QUIT: unexpected command or read error %v", err)
	}
	return server.PrintfLine("%s", quitReply)
}

func TestNewSMTPClientTimeout(t *testing.T) {
	t.Parallel()

	client := NewSMTPClient(config.SMTPConfig{
		SMTPAddr: "smtp.example.com",
		SMTPPort: 465,
		SMTPMail: "noreply@example.com",
		SMTPPass: "secret",
	})
	if client.Timeout != defaultSMTPTimeout {
		t.Fatalf("NewSMTPClient default timeout = %v, want %v", client.Timeout, defaultSMTPTimeout)
	}

	client = NewSMTPClient(config.SMTPConfig{
		SMTPAddr:       "smtp.example.com",
		SMTPPort:       465,
		SMTPMail:       "noreply@example.com",
		SMTPPass:       "secret",
		MailName:       " Haruki 工具箱 ",
		TimeoutSeconds: 25,
	})
	if client.DisplayName != "Haruki 工具箱" {
		t.Fatalf("NewSMTPClient display name = %q", client.DisplayName)
	}
	if client.Timeout != 25*time.Second {
		t.Fatalf("NewSMTPClient configured timeout = %v, want %v", client.Timeout, 25*time.Second)
	}
}
