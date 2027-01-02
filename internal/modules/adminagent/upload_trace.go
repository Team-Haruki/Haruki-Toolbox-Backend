package adminagent

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/uploadtrace"
	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/gameaccountbinding"
	uploadTraceRow "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/uploadtrace"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/redact"

	"github.com/lib/pq"
)

// uploadWays are the ways to upload, in the order of the answer. The steps are
// those that uploadtrace notes; upload_logs knows the rest.
var uploadWays = []struct {
	method                  harukiUtils.UploadMethod
	module, script, arrived uploadtrace.Step
}{
	// The module of the proxy mode sends no upload code along, so nobody knows
	// whose request it is before the game account in it has been read.
	{method: harukiUtils.UploadMethodIOSProxy, module: uploadtrace.ModuleProxyFetched},
	{method: harukiUtils.UploadMethodIOSScript, module: uploadtrace.ModuleScriptFetched, script: uploadtrace.ScriptFetched, arrived: uploadtrace.IOSScriptArrived},
	{method: harukiUtils.UploadMethodHarukiProxy, arrived: uploadtrace.HarukiProxyArrived},
	{method: harukiUtils.UploadMethodManual, arrived: uploadtrace.ManualArrived},
	{method: harukiUtils.UploadMethodOAuth2, arrived: uploadtrace.OAuth2Arrived},
	// The system log has the start of every transfer.
	{method: harukiUtils.UploadMethodInherit},
}

const uploadTraceNote = "Fetches and arrivals are noted once in 10 minutes at most, and only since the backend does so: an older one is null. " +
	"Where everyRequestKnown is false, a request is only known to be the user's once its game account has been read, so one that was turned away earlier leaves nothing here. " +
	"Accepted uploads are those to game accounts that the user has bound now. A transfer (inherit) that stopped before it had any data shows as arrived only."

type uploadTraceAnswer struct {
	UserID string `json:"userId"`
	// GameAccounts is how many the user has bound. Without one nothing is
	// accepted.
	GameAccounts int         `json:"gameAccounts"`
	Ways         []uploadWay `json:"ways"`
	Note         string      `json:"note"`
}

type uploadWay struct {
	Way string `json:"way"`
	// Fetched has an entry for the module and one for the script, where there are
	// such.
	Fetched map[string]*time.Time `json:"fetched,omitempty"`
	// EveryRequestKnown is false where a request can arrive without being known as
	// one of this user.
	EveryRequestKnown bool           `json:"everyRequestKnown"`
	LastArrivedAt     *time.Time     `json:"lastArrivedAt"`
	LastAcceptedAt    *time.Time     `json:"lastAcceptedAt"`
	LastFailure       *uploadFailure `json:"lastFailure"`
}

type uploadFailure struct {
	At       time.Time     `json:"at"`
	Server   string        `json:"server"`
	DataType string        `json:"dataType"`
	Code     *string       `json:"code"`
	FromUser errorFromUser `json:"fromUser"`
}

// Somebody else can upload to a game account with the permission of its owner.
// That tells nothing about the owner's own way.
const lastAcceptedSQL = `
SELECT l.upload_method, max(l.upload_time)
  FROM game_account_bindings b
  JOIN upload_logs l ON l.server = b.server AND l.game_user_id = b.game_user_id
 WHERE b.user_game_account_bindings = $1 AND l.success
   AND l.toolbox_user_id = $1 AND (l.actor_user_id IS NULL OR l.actor_user_id = $1)
 GROUP BY 1`

var lastFailuresSQL = failedOfUsersSQL + `
SELECT upload_method, upload_time, server, data_type, error_code, ` + cleanErrorSQL("error_message") + `
  FROM (SELECT DISTINCT ON (f.upload_method) f.*
          FROM theirs t JOIN failed f ON f.id = t.id
         WHERE f.actor_user_id IS NULL OR f.actor_user_id = t.person
         ORDER BY f.upload_method, f.upload_time DESC) last`

const lastTransferSQL = `SELECT max(event_time) FROM system_logs WHERE actor_user_id = $1 AND action = 'inherit.job.create'`

func (s *accountService) uploadTrace(ctx context.Context, userID string) (*uploadTraceAnswer, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	user, err := s.tracedAccount(ctx, userID)
	if err != nil {
		return nil, err
	}
	answer := &uploadTraceAnswer{UserID: user.ID, Ways: make([]uploadWay, 0, len(uploadWays)), Note: uploadTraceNote}
	if answer.GameAccounts, err = s.db.GameAccountBinding.Query().Where(gameaccountbinding.HasUserWith(userSchema.IDEQ(user.ID))).Count(ctx); err != nil {
		return nil, fmt.Errorf("count the game accounts of a user: %w", err)
	}
	steps := make(map[uploadtrace.Step]*time.Time)
	rows, err := s.db.UploadTrace.Query().Where(uploadTraceRow.UserIDEQ(user.ID)).All(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the steps of a user: %w", err)
	}
	for _, row := range rows {
		steps[row.Step] = secondsOrNil(&row.LastAt)
	}
	accepted := make(map[string]*time.Time)
	err = s.each(ctx, func(rows *sql.Rows) error {
		var method string
		var at time.Time
		if err := rows.Scan(&method, &at); err != nil {
			return err
		}
		accepted[method] = secondsOrNil(&at)
		return nil
	}, lastAcceptedSQL, user.ID)
	if err != nil {
		return nil, fmt.Errorf("read the accepted uploads of a user: %w", err)
	}
	failures := make(map[string]*uploadFailure)
	err = s.each(ctx, func(rows *sql.Rows) error {
		var method, message string
		item := &uploadFailure{}
		if err := rows.Scan(&method, &item.At, &item.Server, &item.DataType, &item.Code, &message); err != nil {
			return err
		}
		item.At = seconds(item.At)
		item.FromUser.Error = redact.Text(message)
		failures[method] = item
		return nil
	}, lastFailuresSQL, pq.Array([]string{user.ID}), s.now().Add(-diagnosisWindow))
	if err != nil {
		return nil, fmt.Errorf("read the refused uploads of a user: %w", err)
	}
	var transfer sql.NullTime
	if err := s.each(ctx, func(rows *sql.Rows) error { return rows.Scan(&transfer) }, lastTransferSQL, user.ID); err != nil {
		return nil, fmt.Errorf("read the transfers of a user: %w", err)
	}

	for _, known := range uploadWays {
		way := uploadWay{
			Way:               string(known.method),
			EveryRequestKnown: known.method != harukiUtils.UploadMethodIOSProxy,
			LastArrivedAt:     steps[known.arrived],
			LastAcceptedAt:    accepted[string(known.method)],
			LastFailure:       failures[string(known.method)],
		}
		if known.method == harukiUtils.UploadMethodInherit {
			way.LastArrivedAt = nullTime(transfer)
		}
		if known.module != "" {
			way.Fetched = map[string]*time.Time{"module": steps[known.module]}
		}
		if known.script != "" {
			way.Fetched["script"] = steps[known.script]
		}
		// What was accepted or refused has arrived, and its time is exact.
		way.LastArrivedAt = later(way.LastArrivedAt, way.LastAcceptedAt)
		if way.LastFailure != nil {
			way.LastArrivedAt = later(way.LastArrivedAt, &way.LastFailure.At)
		}
		answer.Ways = append(answer.Ways, way)
	}
	return answer, nil
}

func later(a, b *time.Time) *time.Time {
	if a == nil || b != nil && b.After(*a) {
		return b
	}
	return a
}

// tracedAccount returns the account with what the traces need of it.
func (s *accountService) tracedAccount(ctx context.Context, userID string) (*postgresql.User, error) {
	user, err := s.db.User.Query().
		Where(userSchema.IDEQ(userID), userSchema.RoleNEQ(userSchema.RoleSuperAdmin)).
		Select(userSchema.FieldID, userSchema.FieldEmail, userSchema.FieldKratosIdentityID).
		Only(ctx)
	if postgresql.IsNotFound(err) {
		return nil, &toolError{Code: toolErrorNotFound, Message: "there is no such account"}
	}
	if err != nil {
		return nil, fmt.Errorf("read an account: %w", err)
	}
	return user, nil
}
