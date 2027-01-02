package adminagent

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/authorizesocialplatforminfo"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/gameaccountbinding"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/socialplatforminfo"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/redact"
)

// IdentityReader asks the identity provider about somebody.
type IdentityReader interface {
	KratosSignIn(ctx context.Context, identityID string) (*harukiAPIHelper.KratosSignIn, error)
	KratosMails(ctx context.Context, identityID string, limit int) (address string, mails []harukiAPIHelper.KratosMail, err error)
}

const (
	// diagnosisWindow is how far back refused uploads and actions are summed up.
	diagnosisWindow = 30 * 24 * time.Hour
	// signInBudget bounds the questions to the identity provider of one call, about
	// all of its accounts.
	signInBudget = 10 * time.Second
	// queryTimeout leaves time to answer within the deadline of the request.
	queryTimeout = 20 * time.Second

	maxFailureReasons = 6
	maxActions        = 12
	maxUserTickets    = 20
	maxGrantedBy      = 50
	maxMailboxes      = 5
)

// accountService answers questions about accounts. A super administrator is
// answered like somebody who does not exist. What it returns holds no whole mail
// address, no IP address and no credential.
type accountService struct {
	db            *postgresql.Client
	identities    IdentityReader
	tickets       TicketReader
	officialBotQQ map[string]struct{}
	now           func() time.Time
}

type emailFromUser struct {
	Email string `json:"email"`
}

type idFromUser struct {
	ID string `json:"id"`
}

type errorFromUser struct {
	// Error is the message of the backend. It can repeat parts of the upload.
	Error string `json:"error"`
}

type diagnosis struct {
	Users []diagnosedUser `json:"users"`
	// NotFound are IDs without an account that the agent may see.
	NotFound []string `json:"notFound"`
}

type diagnosedUser struct {
	UserID       string         `json:"userId"`
	Role         string         `json:"role"`
	Banned       bool           `json:"banned"`
	BanReason    *string        `json:"banReason"`
	RegisteredAt *time.Time     `json:"registeredAt"`
	FromUser     emailFromUser  `json:"fromUser"`
	SignIn       signInState    `json:"signIn"`
	Social       *socialBinding `json:"socialBinding"`
	Grants       []grantItem    `json:"grants"`
	GameAccounts []gameAccount  `json:"gameAccounts"`
	Failures     []failureItem  `json:"failures30d"`
	Actions      []actionItem   `json:"actions30d"`
	Tickets      []userTicket   `json:"tickets"`
	TicketCount  int            `json:"ticketCount"`
}

const (
	signInKnown       = "known"
	signInNoIdentity  = "no_identity"
	signInUnavailable = "unavailable"
)

type signInState struct {
	// State is known, no_identity, or unavailable when the identity provider did
	// not answer: then nothing is known, which is not the same as nothing set.
	State         string   `json:"state"`
	Methods       []string `json:"methods"`
	Providers     []string `json:"providers"`
	EmailVerified *bool    `json:"emailVerified"`
}

type socialBinding struct {
	Platform string `json:"platform"`
	Verified bool   `json:"verified"`
	// IsMailbox tells that the mail address of the account is this QQ's.
	IsMailbox bool       `json:"isMailbox"`
	FromUser  idFromUser `json:"fromUser"`
}

const (
	grantOfficialBot   = "official_bot"
	grantEmpty         = "empty"
	grantIncompleteQID = "incomplete_qid"
)

type grantItem struct {
	// GrantID is for action_request. A user has one of each number.
	GrantID  string `json:"grantId"`
	Platform string `json:"platform"`
	// Problem is official_bot, empty, incomplete_qid or null.
	Problem  *string    `json:"problem"`
	FromUser idFromUser `json:"fromUser"`
}

type gameAccount struct {
	Server        string `json:"server"`
	GameUserID    string `json:"gameUserId"`
	Verified      bool   `json:"verified"`
	PublicSuite   *bool  `json:"publicSuite"`
	PublicMysekai *bool  `json:"publicMysekai"`
	// LastSuccess is the last accepted upload by kind, as far as logs are kept.
	LastSuccess map[string]time.Time `json:"lastSuccess"`
}

type failureItem struct {
	Server   string        `json:"server"`
	DataType string        `json:"dataType"`
	Method   string        `json:"method"`
	Code     *string       `json:"code"`
	Count    int           `json:"count"`
	LastAt   time.Time     `json:"lastAt"`
	FromUser errorFromUser `json:"fromUser"`
}

type actionItem struct {
	Action string    `json:"action"`
	Result string    `json:"result"`
	Reason *string   `json:"reason"`
	Count  int       `json:"count"`
	LastAt time.Time `json:"lastAt"`
}

type userTicket struct {
	TicketID string `json:"ticketId"`
	Status   string `json:"status"`
}

// diagnose reports on these users, in the order of ids.
func (s *accountService) diagnose(ctx context.Context, actorRole string, ids []string) (*diagnosis, error) {
	dbCtx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	rows, err := s.db.User.Query().
		Where(userSchema.IDIn(ids...), userSchema.RoleNEQ(userSchema.RoleSuperAdmin)).
		WithSocialPlatformInfo().
		WithGameAccountBindings(func(q *postgresql.GameAccountBindingQuery) {
			q.Order(gameaccountbinding.ByServer(), gameaccountbinding.ByGameUserID())
		}).
		Select(userSchema.FieldID, userSchema.FieldRole, userSchema.FieldBanned, userSchema.FieldBanReason,
			userSchema.FieldEmail, userSchema.FieldKratosIdentityID, userSchema.FieldCreatedAt).
		All(dbCtx)
	if err != nil {
		return nil, fmt.Errorf("read accounts: %w", err)
	}
	answer := &diagnosis{Users: make([]diagnosedUser, 0, len(rows)), NotFound: []string{}}
	byID := make(map[string]*postgresql.User, len(rows))
	for _, row := range rows {
		byID[row.ID] = row
	}
	found := make([]string, 0, len(rows))
	for _, id := range ids {
		if byID[id] == nil {
			answer.NotFound = append(answer.NotFound, id)
			continue
		}
		found = append(found, id)
	}
	if len(found) == 0 {
		return answer, nil
	}

	grants, err := s.grantsOf(dbCtx, found)
	if err != nil {
		return nil, fmt.Errorf("read grants: %w", err)
	}
	successes, err := s.lastSuccessesOf(dbCtx, found)
	if err != nil {
		return nil, fmt.Errorf("read the last uploads: %w", err)
	}
	since := s.now().Add(-diagnosisWindow)
	failures, err := s.failuresOf(dbCtx, found, since)
	if err != nil {
		return nil, fmt.Errorf("sum up refused uploads: %w", err)
	}
	actions, err := s.actionsOf(dbCtx, found, since)
	if err != nil {
		return nil, fmt.Errorf("sum up actions: %w", err)
	}
	tickets, err := s.tickets.AgentTicketsOf(dbCtx, actorRole, found)
	if err != nil {
		return nil, fmt.Errorf("list the tickets of accounts: %w", err)
	}
	signIns := s.signInsOf(ctx, found, byID)

	for _, id := range found {
		row := byID[id]
		user := diagnosedUser{
			UserID:       row.ID,
			Role:         string(row.Role),
			Banned:       row.Banned,
			RegisteredAt: secondsOrNil(row.CreatedAt),
			FromUser:     emailFromUser{Email: maskedEmail(row.Email)},
			SignIn:       signIns[id],
			Social:       socialBindingOf(row),
			Grants:       orEmpty(grants[id]),
			GameAccounts: make([]gameAccount, 0, len(row.Edges.GameAccountBindings)),
			Failures:     orEmpty(failures[id]),
			Actions:      orEmpty(actions[id]),
			Tickets:      []userTicket{},
		}
		if row.BanReason != nil && *row.BanReason != "" {
			reason := redact.Text(*row.BanReason)
			user.BanReason = &reason
		}
		for _, binding := range row.Edges.GameAccountBindings {
			user.GameAccounts = append(user.GameAccounts, gameAccountOf(binding, successes))
		}
		for _, ticket := range tickets {
			if ticket.CreatorUserID != id {
				continue
			}
			if user.TicketCount++; user.TicketCount <= maxUserTickets {
				user.Tickets = append(user.Tickets, userTicket{TicketID: ticket.TicketID, Status: string(ticket.Status)})
			}
		}
		answer.Users = append(answer.Users, user)
	}
	return answer, nil
}

func orEmpty[T any](items []T) []T {
	if items == nil {
		return []T{}
	}
	return items
}

// signInsOf asks the identity provider about one account after the other. When
// it does not answer, the rest of the diagnosis is still worth having.
func (s *accountService) signInsOf(ctx context.Context, ids []string, users map[string]*postgresql.User) map[string]signInState {
	ctx, cancel := context.WithTimeout(ctx, signInBudget)
	defer cancel()
	states := make(map[string]signInState, len(ids))
	failed := 0
	var failure error
	for _, id := range ids {
		state := signInState{State: signInNoIdentity, Methods: []string{}, Providers: []string{}}
		if identity := users[id].KratosIdentityID; identity != nil && strings.TrimSpace(*identity) != "" {
			signIn, err := s.identities.KratosSignIn(ctx, *identity)
			if err != nil {
				state.State = signInUnavailable
				failed, failure = failed+1, err
			} else {
				state = signInState{State: signInKnown, Methods: orEmpty(signIn.Methods), Providers: orEmpty(signIn.Providers), EmailVerified: signIn.EmailVerified}
			}
		}
		states[id] = state
	}
	if failure != nil {
		harukiLogger.Warnf("The sign-in methods of %d of %d diagnosed accounts could not be read: %s", failed, len(ids), redact.Cause(failure))
	}
	return states
}

// maskedEmail keeps at most two characters of the name. The domain helps to see
// what kind of address it is.
func maskedEmail(email string) string {
	at := strings.LastIndexByte(email, '@')
	if at < 0 {
		return "…"
	}
	name := []rune(email[:at])
	return string(name[:min(2, len(name)/2)]) + "…" + email[at:]
}

func isMailboxOf(email, qq string) bool {
	return strings.EqualFold(email, qq+"@qq.com")
}

func socialBindingOf(row *postgresql.User) *socialBinding {
	social := row.Edges.SocialPlatformInfo
	if social == nil {
		return nil
	}
	return &socialBinding{
		Platform:  knownPlatform(social.Platform),
		Verified:  social.Verified,
		IsMailbox: social.Platform == string(harukiAPIHelper.SocialPlatformQQ) && isMailboxOf(row.Email, social.PlatformUserID),
		FromUser:  idFromUser{ID: shortID(social.PlatformUserID, utf8.RuneCountInString(social.PlatformUserID))},
	}
}

// knownPlatform keeps the names that the backend has set.
func knownPlatform(platform string) string {
	switch harukiAPIHelper.SocialPlatform(platform) {
	case harukiAPIHelper.SocialPlatformQQ, harukiAPIHelper.SocialPlatformQQBot, harukiAPIHelper.SocialPlatformDiscord, harukiAPIHelper.SocialPlatformTelegram:
		return platform
	}
	return "other"
}

// shownIDRunes is how long an ID may be to be shown whole. A QQ number is
// shorter; the ID of somebody at the official bot is longer, and is all that the
// bot asks for.
const shownIDRunes = 12

// shortID takes at least the beginning of an ID and its whole length.
func shortID(id string, length int) string {
	if length <= shownIDRunes {
		return id
	}
	return string([]rune(id)[:6]) + "…"
}

func gameAccountOf(binding *postgresql.GameAccountBinding, successes map[gameAccountKey]map[string]time.Time) gameAccount {
	account := gameAccount{
		Server:      binding.Server,
		GameUserID:  binding.GameUserID,
		Verified:    binding.Verified,
		LastSuccess: successes[gameAccountKey{binding.Server, binding.GameUserID}],
	}
	if account.LastSuccess == nil {
		account.LastSuccess = map[string]time.Time{}
	}
	if binding.Suite != nil {
		account.PublicSuite = &binding.Suite.AllowPublicApi
	}
	if binding.Mysekai != nil {
		account.PublicMysekai = &binding.Mysekai.AllowPublicApi
	}
	return account
}

// actionReason is the form of the reasons that the backend writes. Anything else
// could repeat what somebody has sent.
var actionReason = regexp.MustCompile(`^[a-z0-9_.:-]{1,64}$`)

// accountInUse helps to judge whether the account that holds something is still
// somebody's.
type accountInUse struct {
	UserID       string     `json:"userId"`
	Banned       bool       `json:"banned"`
	RegisteredAt *time.Time `json:"registeredAt"`
	GameAccounts int        `json:"gameAccounts"`
	// LastUploadAt is the last accepted upload to one of the game accounts that
	// the account has now.
	LastUploadAt *time.Time    `json:"lastUploadAt"`
	LastActionAt *time.Time    `json:"lastActionAt"`
	FromUser     emailFromUser `json:"fromUser"`
}

type qqHolderAnswer struct {
	// OfficialBot tells that this is the number of the official bot.
	OfficialBot bool            `json:"officialBot"`
	Holder      *qqHolderItem   `json:"holder"`
	Mailbox     []mailboxHolder `json:"accountsWithThisMailbox"`
	GrantedBy   []grantedBy     `json:"grantedBy"`
	// MoreGrants is true when grantedBy is not complete.
	MoreGrants bool `json:"moreGrants"`
}

type qqHolderItem struct {
	accountInUse
	Verified  bool `json:"verified"`
	IsMailbox bool `json:"isMailbox"`
}

type mailboxHolder struct {
	UserID       string     `json:"userId"`
	RegisteredAt *time.Time `json:"registeredAt"`
}

type grantedBy struct {
	UserID   string `json:"userId"`
	Platform string `json:"platform"`
}

func (s *accountService) qqHolder(ctx context.Context, qq string) (*qqHolderAnswer, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	_, officialBot := s.officialBotQQ[qq]
	answer := &qqHolderAnswer{OfficialBot: officialBot, Mailbox: []mailboxHolder{}, GrantedBy: []grantedBy{}}
	binding, err := s.db.SocialPlatformInfo.Query().
		Where(socialplatforminfo.PlatformEQ(string(harukiAPIHelper.SocialPlatformQQ)), socialplatforminfo.PlatformUserIDEQ(qq)).
		Only(ctx)
	if err != nil && !postgresql.IsNotFound(err) {
		return nil, fmt.Errorf("read a QQ binding: %w", err)
	}
	if err == nil {
		account, email, err := s.accountInUse(ctx, binding.UserSocialPlatformInfo)
		if err != nil {
			return nil, err
		}
		if account != nil {
			answer.Holder = &qqHolderItem{accountInUse: *account, Verified: binding.Verified, IsMailbox: isMailboxOf(email, qq)}
		}
	}
	mailboxes, err := s.db.User.Query().
		Where(userSchema.EmailEqualFold(qq+"@qq.com"), userSchema.RoleNEQ(userSchema.RoleSuperAdmin)).
		Order(userSchema.ByID()).Limit(maxMailboxes).
		Select(userSchema.FieldID, userSchema.FieldCreatedAt).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("find the account of a mailbox: %w", err)
	}
	for _, row := range mailboxes {
		answer.Mailbox = append(answer.Mailbox, mailboxHolder{UserID: row.ID, RegisteredAt: secondsOrNil(row.CreatedAt)})
	}
	if officialBot {
		return answer, nil // many have granted it something by mistake
	}
	grants, err := s.db.AuthorizeSocialPlatformInfo.Query().
		Where(authorizesocialplatforminfo.PlatformUserIDEQ(qq), authorizesocialplatforminfo.HasUserWith(userSchema.RoleNEQ(userSchema.RoleSuperAdmin))).
		Order(authorizesocialplatforminfo.ByUserID(), authorizesocialplatforminfo.ByPlatformID()).
		Limit(maxGrantedBy+1).
		Select(authorizesocialplatforminfo.FieldUserID, authorizesocialplatforminfo.FieldPlatform).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the grants to a QQ: %w", err)
	}
	if len(grants) > maxGrantedBy {
		grants, answer.MoreGrants = grants[:maxGrantedBy], true
	}
	for _, grant := range grants {
		answer.GrantedBy = append(answer.GrantedBy, grantedBy{UserID: grant.UserID, Platform: knownPlatform(grant.Platform)})
	}
	return answer, nil
}

type gameAccountHolderAnswer struct {
	Holder *gameAccountHolderItem `json:"holder"`
}

type gameAccountHolderItem struct {
	accountInUse
	Verified bool `json:"verified"`
	// LastSuccess is the last accepted upload of this game account by kind,
	// whoever held it then.
	LastSuccess map[string]time.Time `json:"lastSuccess"`
}

func (s *accountService) gameAccountHolder(ctx context.Context, server, gameUserID string) (*gameAccountHolderAnswer, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	binding, err := s.db.GameAccountBinding.Query().
		Where(gameaccountbinding.ServerEQ(server), gameaccountbinding.GameUserIDEQ(gameUserID)).
		WithUser(func(q *postgresql.UserQuery) { q.Select(userSchema.FieldID) }).
		Only(ctx)
	if postgresql.IsNotFound(err) {
		return &gameAccountHolderAnswer{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read a game account: %w", err)
	}
	if binding.Edges.User == nil {
		return nil, errors.New("a game account without an owner")
	}
	account, _, err := s.accountInUse(ctx, binding.Edges.User.ID)
	if err != nil || account == nil {
		return &gameAccountHolderAnswer{}, err
	}
	successes, err := s.lastSuccessesOf(ctx, []string{account.UserID})
	if err != nil {
		return nil, fmt.Errorf("read the last uploads: %w", err)
	}
	return &gameAccountHolderAnswer{Holder: &gameAccountHolderItem{
		accountInUse: *account,
		Verified:     binding.Verified,
		LastSuccess:  gameAccountOf(binding, successes).LastSuccess,
	}}, nil
}

// unusualDays keeps the days on which at least 20 uploads were refused, and more
// than a quarter of those that were accepted.
func unusualDays(days []uploadDay) []uploadDay {
	return slices.DeleteFunc(days, func(day uploadDay) bool {
		return day.Failed < 20 || 4*day.Failed <= day.Succeeded
	})
}
