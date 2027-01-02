package adminagent

import (
	"context"
	"regexp"
	"slices"

	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	maxDiagnosedUsers = 40
	maxFailureDays    = 30
)

var (
	userIDForm     = regexp.MustCompile(`^[0-9A-Za-z_-]{1,64}$`)
	qqNumber       = regexp.MustCompile(`^[1-9][0-9]{4,11}$`)
	gameUserIDForm = regexp.MustCompile(`^[0-9]{1,30}$`)
)

type diagnoseInput struct {
	UserIDs []string `json:"userIds" jsonschema:"whole Toolbox user IDs, 1 to 40"`
}

type qqHolderInput struct {
	QQ string `json:"qq" jsonschema:"the whole QQ number"`
}

type gameAccountHolderInput struct {
	Server     string `json:"server" jsonschema:"jp, en, tw, kr or cn"`
	GameUserID string `json:"gameUserId" jsonschema:"the whole ID of the game account"`
}

type uploadFailuresInput struct {
	Days int `json:"days" jsonschema:"how many days to look back, 1 to 30"`
}

// The audit entry names what was asked for, once it has the form of an ID.
func (s *agentServer) addAccountTools(server *mcp.Server) {
	addReadTool(s, server, "user_diagnose",
		"Diagnoses Toolbox accounts by their exact IDs: role, ban, sign-in methods, QQ binding, bot grants and what is wrong with them, game accounts with the last successful upload of each kind, and of the last 30 days the refused uploads and actions, and the tickets. Mail addresses are masked.",
		ScopeUsersDiagnose,
		func(in diagnoseInput) map[string]any {
			if ids, ok := diagnosedIDs(in.UserIDs); ok {
				return map[string]any{"userIds": ids}
			}
			return nil
		},
		func(ctx context.Context, who *caller, in diagnoseInput) (any, error) {
			ids, ok := diagnosedIDs(in.UserIDs)
			if !ok {
				return nil, invalidRequest("userIds must be 1 to 40 whole user IDs")
			}
			return s.accounts.diagnose(ctx, who.role, ids)
		})
	addReadTool(s, server, "qq_holder",
		"Shows which account a QQ number is bound to and whether that account is in use, which accounts have the QQ mailbox as their address, and who granted this QQ access to their data.",
		ScopeUsersDiagnose,
		func(in qqHolderInput) map[string]any {
			if !qqNumber.MatchString(in.QQ) {
				return nil
			}
			return map[string]any{"qq": in.QQ}
		},
		func(ctx context.Context, _ *caller, in qqHolderInput) (any, error) {
			if !qqNumber.MatchString(in.QQ) {
				return nil, invalidRequest("qq must be a whole QQ number")
			}
			return s.accounts.qqHolder(ctx, in.QQ)
		})
	addReadTool(s, server, "game_account_holder",
		"Shows which account a game account is bound to, whether the binding is verified, when it last uploaded, and whether that account is in use.",
		ScopeUsersDiagnose,
		func(in gameAccountHolderInput) map[string]any {
			if !validGameAccount(in) {
				return nil
			}
			return map[string]any{"server": in.Server, "gameUserId": in.GameUserID}
		},
		func(ctx context.Context, _ *caller, in gameAccountHolderInput) (any, error) {
			if !validGameAccount(in) {
				return nil, invalidRequest("server must be jp, en, tw, kr or cn, and gameUserId a whole ID")
			}
			return s.accounts.gameAccountHolder(ctx, in.Server, in.GameUserID)
		})
	addReadTool(s, server, "upload_failures",
		"Sums up the refused uploads of all users by server, kind and reason (3 or more of the same), and names the days on which unusually many were refused. Days are those of China.",
		ScopeUsersDiagnose,
		func(in uploadFailuresInput) map[string]any { return map[string]any{"days": in.Days} },
		func(ctx context.Context, _ *caller, in uploadFailuresInput) (any, error) {
			if in.Days < 1 || in.Days > maxFailureDays {
				return nil, invalidRequest("days must be 1 to 30")
			}
			return s.accounts.uploadFailures(ctx, in.Days)
		})
}

// diagnosedIDs returns the IDs, each once.
func diagnosedIDs(raw []string) ([]string, bool) {
	if len(raw) == 0 || len(raw) > maxDiagnosedUsers {
		return nil, false
	}
	ids := make([]string, 0, len(raw))
	for _, id := range raw {
		if !userIDForm.MatchString(id) {
			return nil, false
		}
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids, true
}

func validGameAccount(in gameAccountHolderInput) bool {
	_, err := harukiUtils.ParseSupportedDataUploadServer(in.Server)
	return err == nil && gameUserIDForm.MatchString(in.GameUserID)
}
