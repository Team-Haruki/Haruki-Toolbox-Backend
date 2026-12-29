package smtp

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
)

const defaultSMTPTimeout = 10 * time.Second

// ErrMessageNotAccepted marks failures known to precede SMTP acceptance.
var ErrMessageNotAccepted = errors.New("SMTP message was not accepted")

// ErrRecipientRefused marks a message that cannot be delivered to this address: a later
// try will fail as well, another address may work. It comes with ErrMessageNotAccepted.
var ErrRecipientRefused = errors.New("mail recipient was refused")

// recipientRefusal finds the reasons that concern the address itself: the enhanced status
// codes for an unknown, invalid, moved or disabled mailbox, and the codes that Tencent Cloud
// SES puts into a general 554 reply. A limit or a refused sender or text is not among them.
var recipientRefusal = regexp.MustCompile(`(?:^|\s)5\.(?:1\.[1236]|2\.1)\s|\b(?:RejectedByRecipients|EmailAddrInBlacklist|ReceiverEmailInvalid)\b`)

func messageNotAccepted(err error) error {
	return fmt.Errorf("%w: %w", ErrMessageNotAccepted, err)
}

// messageRefused is messageNotAccepted for a reply that may concern the recipient.
func messageRefused(err error) error {
	var reply *textproto.Error
	if errors.As(err, &reply) && reply.Code >= 500 && reply.Code < 600 && recipientRefusal.MatchString(reply.Msg+" ") {
		return fmt.Errorf("%w: %w", ErrRecipientRefused, messageNotAccepted(err))
	}
	return messageNotAccepted(err)
}

func normalizeSMTPTimeout(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return defaultSMTPTimeout
	}
	return timeout
}

func SendMailTLS(addr string, auth smtp.Auth, from string, to []string, msg []byte, timeout time.Duration) error {
	timeout = normalizeSMTPTimeout(timeout)
	host := strings.Split(addr, ":")[0]
	client, err := dialSMTPImplicitTLS(addr, host, timeout)
	if err != nil {
		if shouldFallbackToStartTLS(err) {
			client, err = dialSMTPStartTLS(addr, host, timeout)
			if err != nil {
				return messageNotAccepted(fmt.Errorf("failed to dial SMTP via implicit TLS and STARTTLS fallback: %w", err))
			}
		} else {
			return messageNotAccepted(err)
		}
	}
	defer func() {
		_ = client.Close()
	}()

	if err := sendMailWithClient(client, auth, from, to, msg); err != nil {
		return err
	}
	return nil
}

func sendMailWithClient(client *smtp.Client, auth smtp.Auth, from string, to []string, msg []byte) error {
	if err := client.Auth(auth); err != nil {
		return messageNotAccepted(fmt.Errorf("failed to authenticate: %w", err))
	}
	if err := client.Mail(from); err != nil {
		return messageNotAccepted(fmt.Errorf("failed to set mail from: %w", err))
	}
	for i, recipient := range to {
		if err := client.Rcpt(recipient); err != nil {
			_, domain, _ := strings.Cut(recipient, "@")
			return messageRefused(fmt.Errorf("failed to set recipient %d of %d at %s: %w", i+1, len(to), domain, withoutAddresses(err, to)))
		}
	}
	wc, err := client.Data()
	if err != nil {
		return messageNotAccepted(fmt.Errorf("failed to get data writer: %w", withoutAddresses(err, to)))
	}
	if _, err := wc.Write(msg); err != nil {
		return messageNotAccepted(fmt.Errorf("failed to write message: %w", err))
	}
	if err := wc.Close(); err != nil {
		var reply *textproto.Error
		if errors.As(err, &reply) && reply.Code >= 400 && reply.Code < 600 {
			return messageRefused(fmt.Errorf("failed to close data writer: %w", withoutAddresses(err, to)))
		}
		// The server may have accepted the message before the reply was lost.
		return fmt.Errorf("failed to close data writer: %w", err)
	}
	// The positive DATA reply confirms acceptance. QUIT only closes the session.
	_ = client.Quit()
	return nil
}

// withoutAddresses takes the recipients out of a reply of the server, which often
// repeats them. Errors end up in logs.
func withoutAddresses(err error, recipients []string) error {
	var reply *textproto.Error
	if !errors.As(err, &reply) {
		return err
	}
	text := reply.Msg
	for _, recipient := range recipients {
		if recipient != "" {
			text = regexp.MustCompile("(?i)"+regexp.QuoteMeta(recipient)).ReplaceAllString(text, "(recipient)")
		}
	}
	return &textproto.Error{Code: reply.Code, Msg: text}
}

func dialSMTPImplicitTLS(addr, host string, timeout time.Duration) (*smtp.Client, error) {
	dialer := &net.Dialer{Timeout: timeout}
	conn, err := tls.DialWithDialer(dialer, "tcp", addr, &tls.Config{
		InsecureSkipVerify: false,
		ServerName:         host,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to dial TLS: %w", err)
	}
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("failed to set SMTP deadline: %w", err)
	}
	client, err := smtp.NewClient(conn, host) // NOSONAR -- conn is already a verified TLS connection
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("failed to create SMTP client: %w", err)
	}
	return client, nil
}

func dialSMTPStartTLS(addr, host string, timeout time.Duration) (*smtp.Client, error) {
	// STARTTLS necessarily begins with an SMTP greeting on a plain TCP socket.
	// No credentials, sender, recipients, or message data are sent before the
	// mandatory STARTTLS capability check and successful TLS upgrade below.
	conn, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return nil, fmt.Errorf("failed to dial SMTP: %w", err)
	}
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("failed to set SMTP deadline: %w", err)
	}
	client, err := smtp.NewClient(conn, host) // NOSONAR -- protocol negotiation only; no sensitive data sent
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("failed to create SMTP client: %w", err)
	}
	if ok, _ := client.Extension("STARTTLS"); !ok {
		_ = client.Close()
		return nil, fmt.Errorf("SMTP server does not support STARTTLS")
	}
	if err := client.StartTLS(&tls.Config{
		InsecureSkipVerify: false,
		ServerName:         host,
	}); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("failed to start TLS: %w", err)
	}
	return client, nil
}

func shouldFallbackToStartTLS(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "first record does not look like a tls handshake")
}

// DefaultDisplayName is the sender name used when neither the caller nor the
// configuration (user_system.smtp.mail_name) names one.
const DefaultDisplayName = "Haruki 工具箱"

type HarukiSMTPClient struct {
	Addr        string
	Auth        smtp.Auth
	From        string
	DisplayName string
	Timeout     time.Duration
}

func NewSMTPClient(cfg config.SMTPConfig) *HarukiSMTPClient {
	addr := fmt.Sprintf("%s:%d", cfg.SMTPAddr, cfg.SMTPPort)
	auth := smtp.PlainAuth("", cfg.SMTPMail, cfg.SMTPPass, cfg.SMTPAddr)
	timeout := normalizeSMTPTimeout(time.Duration(cfg.TimeoutSeconds) * time.Second)
	return &HarukiSMTPClient{
		Addr:        addr,
		Auth:        auth,
		From:        cfg.SMTPMail,
		DisplayName: strings.TrimSpace(cfg.MailName),
		Timeout:     timeout,
	}
}

// SendMessage sends msg as a multipart/alternative email. An empty
// displayName falls back to the configured sender name.
// The same validated recipient list is used for the envelope and the To
// header. Addresses under .invalid are left out, and a message for nobody else
// is not sent.
func (c *HarukiSMTPClient) SendMessage(to []string, msg Message, displayName string) error {
	recipients, err := validRecipients(to)
	if err != nil {
		return messageNotAccepted(err)
	}
	if err := msg.validate(); err != nil {
		return messageNotAccepted(err)
	}
	recipients = slices.DeleteFunc(recipients, isReservedInvalid)
	if len(recipients) == 0 {
		return nil
	}
	body, err := buildMIME(mail.Address{Name: c.senderName(displayName), Address: c.From}, recipients, msg, time.Now())
	if err != nil {
		return messageNotAccepted(err)
	}
	return SendMailTLS(c.Addr, c.Auth, c.From, recipients, body, c.Timeout)
}

// isReservedInvalid reports whether address is under the top-level domain that
// never exists (RFC 2606). Accounts without a confirmed address have such one.
func isReservedInvalid(address string) bool {
	return strings.HasSuffix(strings.ToLower(address), ".invalid")
}

func (c *HarukiSMTPClient) senderName(displayName string) string {
	if name := strings.TrimSpace(singleLine(displayName)); name != "" {
		return name
	}
	if name := strings.TrimSpace(singleLine(c.DisplayName)); name != "" {
		return name
	}
	return DefaultDisplayName
}
