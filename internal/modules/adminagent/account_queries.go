package adminagent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/redact"

	"github.com/lib/pq"
)

var errNeedsPostgres = errors.New("this query needs PostgreSQL")

func (s *accountService) each(ctx context.Context, scan func(*sql.Rows) error, query string, args ...any) error {
	return eachRow(ctx, s.db, scan, query, args...)
}

// eachRow runs a query and scans every row.
func eachRow(ctx context.Context, client *postgresql.Client, scan func(*sql.Rows) error, query string, args ...any) error {
	db := client.PostgresSQLDB()
	if db == nil {
		return errNeedsPostgres
	}
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// An ID of a grant is whatever somebody typed, and old ones may have any length,
// so only its beginning leaves the database.
const grantsSQL = `
SELECT user_id, platform_id, platform, left(platform_user_id, 12), char_length(platform_user_id),
       btrim(platform_user_id) = '', btrim(platform_user_id)
         = ANY($2::text[])
  FROM authorize_social_platform_infos
 WHERE user_id = ANY($1::text[])
 ORDER BY user_id, platform_id
 LIMIT 5000`

func (s *accountService) grantsOf(ctx context.Context, userIDs []string) (map[string][]grantItem, error) {
	bots := make([]string, 0, len(s.officialBotQQ))
	for qq := range s.officialBotQQ {
		bots = append(bots, qq)
	}
	grants := make(map[string][]grantItem)
	err := s.each(ctx, func(rows *sql.Rows) error {
		var userID, platform, id string
		var length int
		var empty, bot bool
		var slot int
		if err := rows.Scan(&userID, &slot, &platform, &id, &length, &empty, &bot); err != nil {
			return err
		}
		item := grantItem{GrantID: strconv.Itoa(slot), Platform: knownPlatform(platform), FromUser: idFromUser{ID: shortID(id, length)}}
		problem := ""
		switch {
		case bot:
			problem = grantOfficialBot
		case empty:
			problem = grantEmpty
		case platform == string(harukiAPIHelper.SocialPlatformQQBot) && length < 32:
			problem = grantIncompleteQID
		}
		if problem != "" {
			item.Problem = &problem
		}
		grants[userID] = append(grants[userID], item)
		return nil
	}, grantsSQL, pq.Array(userIDs), pq.Array(bots))
	return grants, err
}

type gameAccountKey struct{ server, gameUserID string }

const lastSuccessesSQL = `
SELECT l.server, l.game_user_id, l.data_type, max(l.upload_time)
  FROM game_account_bindings b
  JOIN upload_logs l ON l.server = b.server AND l.game_user_id = b.game_user_id
 WHERE b.user_game_account_bindings = ANY($1::text[]) AND l.success
 GROUP BY 1, 2, 3`

// lastSuccessesOf returns the last accepted upload of every game account of the
// users, by kind.
func (s *accountService) lastSuccessesOf(ctx context.Context, userIDs []string) (map[gameAccountKey]map[string]time.Time, error) {
	successes := make(map[gameAccountKey]map[string]time.Time)
	err := s.each(ctx, func(rows *sql.Rows) error {
		var key gameAccountKey
		var dataType string
		var last time.Time
		if err := rows.Scan(&key.server, &key.gameUserID, &dataType, &last); err != nil {
			return err
		}
		if successes[key] == nil {
			successes[key] = make(map[string]time.Time)
		}
		successes[key][dataType] = seconds(last)
		return nil
	}, lastSuccessesSQL, pq.Array(userIDs))
	return successes, err
}

// errorPatterns take out of the message of a refused upload what is different
// every time, what somebody else has written and what tells of other servers.
// PostgreSQL applies them before it counts, so they must mean the same in its
// regular expressions and in those of Go, which the tests compare.
var errorPatterns = [][2]string{
	{`[[:space:]]+`, ` `},
	{`[A-Za-z][A-Za-z0-9+.-]*://[^ "]+`, `<url>`},
	{`"[^"]*("|$)`, `<text>`},
	{`(/[^ /<>:]+){2,}/?`, `<path>`},
	{`[^ <>"@]+@[^ <>"@]+`, `<mail>`},
	{`[[][0-9a-fA-F.]*:[0-9a-fA-F:.]*[]](:[0-9]+)?`, `<address>`},
	{`([0-9a-fA-F]{1,4}:){3,}[0-9a-fA-F:.]*`, `<address>`},
	{`[0-9]{1,3}([.][0-9]{1,3}){3}(:[0-9]+)?`, `<address>`},
	{`lookup [^ ]+`, `lookup <name>`},
	{`([A-Za-z0-9_-]+[.])+[A-Za-z]{2,}(:[0-9]+)?`, `<name>`},
	{`[A-Za-z][A-Za-z0-9_-]*:[0-9]{2,5}`, `<address>`},
	{`[0-9]{6,}`, `<id>`},
}

const (
	rawErrorRunes   = 600
	shownErrorRunes = 160
)

// cleanErrorSQL applies errorPatterns to a column. All of it is constant.
func cleanErrorSQL(column string) string {
	expression := fmt.Sprintf("left(coalesce(%s, ''), %d)", column, rawErrorRunes)
	for _, pattern := range errorPatterns {
		expression = fmt.Sprintf("regexp_replace(%s, %s, %s, 'g')", expression, pq.QuoteLiteral(pattern[0]), pq.QuoteLiteral(pattern[1]))
	}
	return fmt.Sprintf("btrim(left(%s, %d))", expression, shownErrorRunes)
}

// failedOfUsersSQL begins a query about the refused uploads that somebody sent, and
// those of the game accounts that are theirs now, each once. The few that were
// refused are read one time for all accounts.
const failedOfUsersSQL = `
WITH failed AS MATERIALIZED (
  SELECT id, server, data_type, upload_method, error_code, error_message, upload_time,
         game_user_id, claimed_game_user_id, toolbox_user_id, actor_user_id
    FROM upload_logs
   WHERE NOT success AND upload_time > $2
), accounts AS (
  SELECT user_game_account_bindings AS person, server, game_user_id
    FROM game_account_bindings
   WHERE user_game_account_bindings = ANY($1::text[])
), theirs AS (
  SELECT toolbox_user_id AS person, id FROM failed WHERE toolbox_user_id = ANY($1::text[])
  UNION SELECT actor_user_id, id FROM failed WHERE actor_user_id = ANY($1::text[])
  UNION SELECT a.person, f.id FROM accounts a JOIN failed f ON f.server = a.server AND f.game_user_id = a.game_user_id
  UNION SELECT a.person, f.id FROM accounts a JOIN failed f ON f.server = a.server AND f.claimed_game_user_id = a.game_user_id
)`

var failuresSQL = failedOfUsersSQL + `, reasons AS (
  SELECT t.person, f.server, f.data_type, f.upload_method, f.error_code, ` + cleanErrorSQL("f.error_message") + ` AS error,
         count(*) AS count, max(f.upload_time) AS last
    FROM theirs t JOIN failed f ON f.id = t.id
   GROUP BY 1, 2, 3, 4, 5, 6
)
SELECT person, server, data_type, upload_method, error_code, error, count, last
  FROM (SELECT *, row_number() OVER (PARTITION BY person ORDER BY last DESC, count DESC) AS place FROM reasons) ranked
 WHERE place <= $3
 ORDER BY person, place`

func (s *accountService) failuresOf(ctx context.Context, userIDs []string, since time.Time) (map[string][]failureItem, error) {
	failures := make(map[string][]failureItem)
	err := s.each(ctx, func(rows *sql.Rows) error {
		var userID, message string
		var item failureItem
		if err := rows.Scan(&userID, &item.Server, &item.DataType, &item.Method, &item.Code, &message, &item.Count, &item.LastAt); err != nil {
			return err
		}
		item.LastAt = seconds(item.LastAt)
		item.FromUser.Error = redact.Text(message)
		failures[userID] = append(failures[userID], item)
		return nil
	}, failuresSQL, pq.Array(userIDs), since, maxFailureReasons)
	return failures, err
}

const actionsSQL = `
SELECT actor_user_id, action, result, reason, count, last
  FROM (
    SELECT *, row_number() OVER (PARTITION BY actor_user_id ORDER BY last DESC, action) AS place
      FROM (
        SELECT actor_user_id, action, result, nullif(metadata->>'reason', 'ok') AS reason, count(*) AS count, max(event_time) AS last
          FROM system_logs
         WHERE actor_user_id = ANY($1::text[]) AND event_time > $2 AND action !~ 'login|session'
         GROUP BY 1, 2, 3, 4
      ) grouped
  ) ranked
 WHERE place <= $3
 ORDER BY actor_user_id, place`

func (s *accountService) actionsOf(ctx context.Context, userIDs []string, since time.Time) (map[string][]actionItem, error) {
	actions := make(map[string][]actionItem)
	err := s.each(ctx, func(rows *sql.Rows) error {
		var userID string
		var item actionItem
		if err := rows.Scan(&userID, &item.Action, &item.Result, &item.Reason, &item.Count, &item.LastAt); err != nil {
			return err
		}
		if item.Reason != nil && !actionReason.MatchString(*item.Reason) {
			other := "other"
			item.Reason = &other
		}
		item.LastAt = seconds(item.LastAt)
		actions[userID] = append(actions[userID], item)
		return nil
	}, actionsSQL, pq.Array(userIDs), since, maxActions)
	return actions, err
}

const accountInUseSQL = `
SELECT u.id, u.email, u.banned, u.created_at,
       (SELECT count(*) FROM game_account_bindings b WHERE b.user_game_account_bindings = u.id),
       (SELECT max(last.upload_time)
          FROM game_account_bindings b
         CROSS JOIN LATERAL (
           SELECT l.upload_time FROM upload_logs l
            WHERE l.server = b.server AND l.game_user_id = b.game_user_id AND l.success AND l.toolbox_user_id = u.id
            ORDER BY l.upload_time DESC LIMIT 1
         ) last
         WHERE b.user_game_account_bindings = u.id),
       (SELECT max(l.event_time) FROM system_logs l WHERE l.actor_user_id = u.id)
  FROM users u
 WHERE u.id = $1 AND u.role <> 'super_admin'`

// accountInUse returns nil for an account that does not exist for the agent. The
// whole mail address is for comparing only.
func (s *accountService) accountInUse(ctx context.Context, userID string) (account *accountInUse, email string, err error) {
	err = s.each(ctx, func(rows *sql.Rows) error {
		account = &accountInUse{}
		var registered, upload, action sql.NullTime
		if err := rows.Scan(&account.UserID, &email, &account.Banned, &registered, &account.GameAccounts, &upload, &action); err != nil {
			return err
		}
		account.RegisteredAt, account.LastUploadAt, account.LastActionAt = nullTime(registered), nullTime(upload), nullTime(action)
		account.FromUser.Email = maskedEmail(email)
		return nil
	}, accountInUseSQL, userID)
	if err != nil {
		return nil, "", fmt.Errorf("read an account: %w", err)
	}
	return account, email, nil
}

func nullTime(t sql.NullTime) *time.Time {
	if !t.Valid {
		return nil
	}
	return secondsOrNil(&t.Time)
}

type uploadFailuresAnswer struct {
	Since   time.Time       `json:"since"`
	Reasons []failureReason `json:"reasons"`
	Days    []uploadDay     `json:"unusualDays"`
}

type failureReason struct {
	Server   string  `json:"server"`
	DataType string  `json:"dataType"`
	Code     *string `json:"code"`
	Count    int     `json:"count"`
	// GameAccounts is how many different ones were refused for this reason.
	GameAccounts int           `json:"gameAccounts"`
	LastAt       time.Time     `json:"lastAt"`
	FromUser     errorFromUser `json:"fromUser"`
}

type uploadDay struct {
	Date      string `json:"date"`
	Server    string `json:"server"`
	DataType  string `json:"dataType"`
	Succeeded int    `json:"succeeded"`
	Failed    int    `json:"failed"`
}

var failureReasonsSQL = `
SELECT server, data_type, error_code, ` + cleanErrorSQL("error_message") + ` AS error,
       count(*), count(DISTINCT coalesce(game_user_id, claimed_game_user_id)), max(upload_time)
  FROM upload_logs
 WHERE NOT success AND upload_time > $1
 GROUP BY 1, 2, 3, 4
HAVING count(*) >= 3
 ORDER BY 5 DESC, 7 DESC
 LIMIT 30`

const uploadDaysSQL = `
SELECT to_char(upload_time AT TIME ZONE 'Asia/Shanghai', 'YYYY-MM-DD'), server, data_type,
       count(*) FILTER (WHERE success), count(*) FILTER (WHERE NOT success)
  FROM upload_logs
 WHERE upload_time > $1
 GROUP BY 1, 2, 3
 ORDER BY 1, 2, 3`

func (s *accountService) uploadFailures(ctx context.Context, days int) (*uploadFailuresAnswer, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	since := s.now().Add(-time.Duration(days) * 24 * time.Hour)
	answer := &uploadFailuresAnswer{Since: seconds(since), Reasons: []failureReason{}, Days: []uploadDay{}}
	err := s.each(ctx, func(rows *sql.Rows) error {
		var item failureReason
		var message string
		if err := rows.Scan(&item.Server, &item.DataType, &item.Code, &message, &item.Count, &item.GameAccounts, &item.LastAt); err != nil {
			return err
		}
		item.LastAt = seconds(item.LastAt)
		item.FromUser.Error = redact.Text(message)
		answer.Reasons = append(answer.Reasons, item)
		return nil
	}, failureReasonsSQL, since)
	if err != nil {
		return nil, fmt.Errorf("sum up refused uploads: %w", err)
	}
	err = s.each(ctx, func(rows *sql.Rows) error {
		var day uploadDay
		if err := rows.Scan(&day.Date, &day.Server, &day.DataType, &day.Succeeded, &day.Failed); err != nil {
			return err
		}
		answer.Days = append(answer.Days, day)
		return nil
	}, uploadDaysSQL, since)
	if err != nil {
		return nil, fmt.Errorf("count uploads by day: %w", err)
	}
	answer.Days = unusualDays(answer.Days)
	return answer, nil
}
