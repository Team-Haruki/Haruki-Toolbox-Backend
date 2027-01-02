package adminagent

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailnotify"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/redact"

	"github.com/lib/pq"
)

const maxTracedMails = 20

const mailTraceNote = "accepted means that the mail server took the mail over. It does not mean that the mail reached the inbox: it can lie in the spam folder, and a mailbox provider can drop or return it later, of which nothing is known here. " +
	"refused means that the mailbox does not exist or takes no mail. failed means that the mail was not handed over, or that nobody knows. rate_limited means that none was sent, because of too many requests. waiting means that Kratos still tries. " +
	"An account recovery for an address that no account has, or one that was asked for too often, leaves nothing here."

// What became of a mail.
const (
	mailAccepted    = "accepted"
	mailRefused     = "refused"
	mailFailed      = "failed"
	mailRateLimited = "rate_limited"
	mailWaiting     = "waiting"
)

const addressCodeAction = "user.email_verification.send"

// mailKinds are the actions in system_logs that stand for a mail.
var mailKinds = map[string]string{
	addressCodeAction:                "address_code",
	mailnotify.RecordAccountRecovery: "account_recovery",
	mailnotify.RecordTicketReply:     "ticket_reply",
	mailnotify.RecordQQCode:          "qq_code",
	mailnotify.RecordBotCode:         "bot_code",
}

type mailTraceAnswer struct {
	UserID string `json:"userId"`
	// FromUser has the address that the identity provider mails to, or the one in
	// the Toolbox if that is not known.
	FromUser emailFromUser `json:"fromUser"`
	Since    time.Time     `json:"since"`
	Mails    []tracedMail  `json:"mails"`
	// More is true when there are more than those shown, which are the latest.
	More bool `json:"more"`
	// Kratos is known, no_identity, or unavailable when it did not answer: then
	// its own mails are missing.
	Kratos string `json:"kratos"`
	Note   string `json:"note"`
}

type tracedMail struct {
	Kind string `json:"kind"`
	// By is toolbox or kratos, which sends some codes itself.
	By     string    `json:"by"`
	At     time.Time `json:"at"`
	Result string    `json:"result"`
}

// A code that verifies an address is usually asked for before there is an account.
// Its entry then names the identity. No index helps with that, so only the entries
// of this one action are read for it.
const mailsSQL = `
SELECT action, event_time, result, coalesce(metadata->>'reason', '')
  FROM (
    SELECT id, action, event_time, result, metadata FROM system_logs
     WHERE target_type = 'user' AND target_id = $1 AND action = ANY($3::text[]) AND event_time > $5
    UNION ALL
    SELECT id, action, event_time, result, metadata FROM system_logs
     WHERE action = $4 AND event_time > $5 AND target_id IS NULL AND $2 <> '' AND metadata->>'identityId' = $2
  ) mails
 ORDER BY event_time DESC, id DESC
 LIMIT $6`

func (s *accountService) mailTrace(ctx context.Context, userID string) (*mailTraceAnswer, error) {
	dbCtx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	user, err := s.tracedAccount(dbCtx, userID)
	if err != nil {
		return nil, err
	}
	identityID := ""
	if user.KratosIdentityID != nil {
		identityID = strings.TrimSpace(*user.KratosIdentityID)
	}
	since := s.now().Add(-diagnosisWindow)
	answer := &mailTraceAnswer{UserID: user.ID, Since: seconds(since), Mails: []tracedMail{}, Kratos: signInNoIdentity, Note: mailTraceNote}
	actions := make([]string, 0, len(mailKinds))
	for action := range mailKinds {
		actions = append(actions, action)
	}
	err = s.each(dbCtx, func(rows *sql.Rows) error {
		var action, result, reason string
		var at time.Time
		if err := rows.Scan(&action, &at, &result, &reason); err != nil {
			return err
		}
		answer.Mails = append(answer.Mails, tracedMail{Kind: mailKinds[action], By: "toolbox", At: seconds(at), Result: recordedResult(result, reason)})
		return nil
	}, mailsSQL, user.ID, identityID, pq.Array(actions), addressCodeAction, since, maxTracedMails+1)
	if err != nil {
		return nil, fmt.Errorf("read the mails to a user: %w", err)
	}

	email := user.Email
	if identityID != "" {
		answer.Kratos = signInKnown
		kratosCtx, cancel := context.WithTimeout(ctx, signInBudget)
		defer cancel()
		address, mails, err := s.identities.KratosMails(kratosCtx, identityID, maxTracedMails+1)
		if err != nil {
			answer.Kratos = signInUnavailable
			harukiLogger.Warnf("The mails of Kratos to an account could not be read: %s", redact.Cause(err))
		}
		if address != "" {
			email = address
		}
		for _, mail := range mails {
			if mail.CreatedAt.After(since) {
				answer.Mails = append(answer.Mails, kratosMailOf(mail))
			}
		}
	}
	answer.FromUser.Email = maskedEmail(email)
	slices.SortStableFunc(answer.Mails, func(a, b tracedMail) int { return b.At.Compare(a.At) })
	if len(answer.Mails) > maxTracedMails {
		answer.Mails, answer.More = answer.Mails[:maxTracedMails], true
	}
	return answer, nil
}

func recordedResult(result, reason string) string {
	switch {
	case result == harukiAPIHelper.SystemLogResultSuccess:
		return mailAccepted
	case reason == mailnotify.ReasonMailboxRefused:
		return mailRefused
	case reason == "rate_limited":
		return mailRateLimited
	}
	return mailFailed
}

// kratosMailOf passes on none of the words of Kratos.
func kratosMailOf(mail harukiAPIHelper.KratosMail) tracedMail {
	item := tracedMail{Kind: "other", By: "kratos", At: seconds(mail.CreatedAt), Result: mailFailed}
	for prefix, kind := range map[string]string{
		"verification_": "address_code",
		// The Toolbox accepts no recovery of Kratos itself and sends one of its own.
		"recovery_":     "account_recovery",
		"login_":        "sign_in_code",
		"registration_": "registration_code",
	} {
		if strings.HasPrefix(mail.Template, prefix) {
			item.Kind = kind
		}
	}
	switch mail.Status {
	case "sent":
		item.Result = mailAccepted
	case "queued", "processing":
		item.Result = mailWaiting
	}
	return item
}
