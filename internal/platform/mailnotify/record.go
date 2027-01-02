package mailnotify

import (
	"context"
	"errors"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/redact"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/smtp"
)

// The actions that Record writes into system_logs. The code that verifies the
// address of an account has its own entry, user.email_verification.send.
const (
	RecordPrefix = "mail."

	RecordAccountRecovery = RecordPrefix + "account_recovery"
	RecordTicketReply     = RecordPrefix + "ticket_reply"
	RecordQQCode          = RecordPrefix + "qq_code"
	RecordBotCode         = RecordPrefix + "bot_code"
)

// The reasons of these entries, as user.email_verification.send has them.
const (
	ReasonAccepted       = "ok"
	ReasonMailboxRefused = "mailbox_refused"
	ReasonFailed         = "mail_failed"
)

const recordTimeout = 3 * time.Second

// Record keeps for support that a mail for a user was handed to the mail server,
// and whether the server took it: failed is the error of sending. Nothing of the
// mail is kept, not even the address. Users are not shown these entries.
//
// Somebody who is not signed in must not learn from a mail whether an account
// exists. What is recorded for them has to be recorded after the answer.
func Record(ctx context.Context, db *postgresql.Client, userID, action string, failed error) {
	if db == nil || userID == "" {
		return
	}
	result, reason := systemlog.ResultSuccess, ReasonAccepted
	switch {
	case errors.Is(failed, smtp.ErrRecipientRefused):
		result, reason = systemlog.ResultFailure, ReasonMailboxRefused
	case failed != nil:
		result, reason = systemlog.ResultFailure, ReasonFailed
	}
	// Sending may have taken all the time there was.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	err := db.SystemLog.Create().SetEventTime(time.Now().UTC()).SetActorType(systemlog.ActorTypeSystem).
		SetAction(action).SetTargetType("user").SetTargetID(userID).
		SetResult(result).SetMetadata(map[string]any{"reason": reason}).Exec(ctx)
	if err != nil {
		logger.Warnf("Failed to record a mail: action=%s err=%s", action, redact.Cause(err))
	}
}
