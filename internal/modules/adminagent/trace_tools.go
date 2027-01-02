package adminagent

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type traceInput struct {
	UserID string `json:"userId" jsonschema:"the whole Toolbox user ID"`
}

// The trace tools show how far something got, for somebody who writes that
// nothing happens.
func (s *agentServer) addTraceTools(server *mcp.Server) {
	addReadTool(s, server, "upload_trace",
		"Shows for each way of uploading how far a user got: when the iOS module or script was last fetched with their upload code, when a request with data last arrived, when one was last accepted, and why the last one of the last 30 days failed. Times are null for what never happened or is not known. Use it when nothing uploads and user_diagnose shows no refused uploads.",
		ScopeUsersDiagnose, tracedUser,
		func(ctx context.Context, _ *caller, in traceInput) (any, error) {
			if !userIDForm.MatchString(in.UserID) {
				return nil, errNoWholeUserID
			}
			return s.accounts.uploadTrace(ctx, in.UserID)
		})
	addReadTool(s, server, "mail_trace",
		"Lists the mails of the last 30 days to a user and whether the mail server took them: codes that verify the address of the account (address_code), account recoveries, answers to tickets, codes for a QQ number (qq_code) and for a bot (bot_code), which go to the mailbox of that QQ. Use it when somebody gets no code by mail. An entry does not show that a mail reached the inbox. Codes for a game account are shown on the page and never mailed, and notices about changes of an account are not listed.",
		ScopeUsersDiagnose, tracedUser,
		func(ctx context.Context, _ *caller, in traceInput) (any, error) {
			if !userIDForm.MatchString(in.UserID) {
				return nil, errNoWholeUserID
			}
			return s.accounts.mailTrace(ctx, in.UserID)
		})
}

var errNoWholeUserID = invalidRequest("userId must be a whole user ID")

func tracedUser(in traceInput) map[string]any {
	if !userIDForm.MatchString(in.UserID) {
		return nil
	}
	return map[string]any{"userId": in.UserID}
}
