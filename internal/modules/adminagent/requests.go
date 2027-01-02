package adminagent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"entgo.io/ent/dialect/sql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/ent/toolbox/schema"
	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/gamebindings"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailtemplate"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/adminagentrequest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/predicate"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
)

const (
	requestLifetime  = 72 * time.Hour
	maxReasonRunes   = 500
	maxEvidenceRunes = 2000
	maxNoteRunes     = 500
	maxTicketIDs     = 10
)

var (
	errRequestNotFound   = errors.New("request not found")
	errRequestNotPending = errors.New("request is not waiting for a decision")
	errRequestChanged    = errors.New("the accounts are not as the request says")
	errRequestFailed     = errors.New("the request could not be carried out, nothing was changed")
	errAccountBusy       = errors.New("account change in progress")
)

// requestService keeps what the agent proposes, and carries it out once the
// administrator has approved it.
type requestService struct {
	manager *database.HarukiToolboxDBManager
	now     func() time.Time
	mail    func(userID, address string, email mailtemplate.Email)
}

func newRequestService(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) *requestService {
	return &requestService{manager: apiHelper.DBManager, now: time.Now, mail: func(userID, address string, email mailtemplate.Email) {
		adminCoreModule.MailAffectedUser(apiHelper, userID, address, email)
	}}
}

// stateOf is the state to show: a request ends with its time, without anybody
// writing that down.
func stateOf(row *postgresql.AdminAgentRequest, now time.Time) adminagentrequest.State {
	if row.State == adminagentrequest.StatePending && !now.Before(row.ExpiresAt) {
		return adminagentrequest.StateExpired
	}
	return row.State
}

func waiting(now time.Time) predicate.AdminAgentRequest {
	return adminagentrequest.And(adminagentrequest.StateEQ(adminagentrequest.StatePending), adminagentrequest.ExpiresAtGT(now))
}

// accountsOf returns the users a request is about.
func accountsOf(target schema.AdminAgentTarget) []string {
	return slices.DeleteFunc([]string{target.UserID, target.FromUserID, target.ToUserID}, func(id string) bool { return id == "" })
}

// validTarget reports whether the target has the fields of the type, each in the
// form of an identifier, and no others.
func validTarget(kind adminagentrequest.Type, given schema.AdminAgentTarget) bool {
	validUser := func(id string) bool { return userIDForm.MatchString(id) }
	validAccount := validGameAccount(gameAccountHolderInput{Server: given.Server, GameUserID: given.GameUserID})
	switch kind {
	case adminagentrequest.TypeClearQqBinding:
		return given == schema.AdminAgentTarget{UserID: given.UserID, QQ: given.QQ} && validUser(given.UserID) && qqNumber.MatchString(given.QQ)
	case adminagentrequest.TypeDeleteBotGrant:
		slot, err := strconv.Atoi(given.GrantID)
		return given == schema.AdminAgentTarget{UserID: given.UserID, GrantID: given.GrantID} && validUser(given.UserID) &&
			err == nil && slot > 0 && strconv.Itoa(slot) == given.GrantID
	case adminagentrequest.TypeReassignGameAccount:
		return given == schema.AdminAgentTarget{Server: given.Server, GameUserID: given.GameUserID, FromUserID: given.FromUserID, ToUserID: given.ToUserID} &&
			validAccount && validUser(given.FromUserID) && validUser(given.ToUserID) && given.FromUserID != given.ToUserID
	case adminagentrequest.TypeUnbindGameAccount:
		return given == schema.AdminAgentTarget{Server: given.Server, GameUserID: given.GameUserID, UserID: given.UserID} && validAccount && validUser(given.UserID)
	case adminagentrequest.TypeSetCnMysekaiUpload:
		return given == schema.AdminAgentTarget{UserID: given.UserID, Allow: given.Allow} && validUser(given.UserID) && given.Allow != nil
	}
	return false
}

// pendingTarget names what a request would change. A game account is one target,
// whatever is to happen to it.
func pendingTarget(kind adminagentrequest.Type, target schema.AdminAgentTarget) string {
	if target.GameUserID != "" {
		return "game_account:" + target.Server + ":" + target.GameUserID
	}
	return string(kind) + ":" + target.UserID + ":" + target.GrantID
}

// plainText trims a text that somebody else will read before they decide. ok is
// false for one that is too long, or that could look like something else there:
// it may have several lines, and no other character that controls how it is shown.
func plainText(raw string, maxRunes int) (text string, ok bool) {
	text = strings.TrimSpace(raw)
	return text, utf8.ValidString(text) && utf8.RuneCountInString(text) <= maxRunes && !strings.ContainsFunc(text, func(r rune) bool {
		return unicode.IsControl(r) && r != '\n' || unicode.Is(unicode.Bidi_Control, r)
	})
}

// create stores what the agent proposes, and changes nothing else. What the agent
// can do something about is a *toolError.
func (s *requestService) create(ctx context.Context, token *postgresql.AdminAgentToken, role string, in actionRequestInput, tickets TicketReader) (*postgresql.AdminAgentRequest, error) {
	kind := adminagentrequest.Type(in.Type)
	if !validTarget(kind, in.Target) {
		return nil, invalidRequest("type must be one of the five, and target must have the fields of this type, each a whole ID or value, and no others")
	}
	reason, reasonOK := plainText(in.Reason, maxReasonRunes)
	evidence, evidenceOK := plainText(in.Evidence, maxEvidenceRunes)
	if !reasonOK || !evidenceOK || reason == "" {
		return nil, invalidRequest("reason must be 1 to 500 characters and evidence at most 2000, without control characters other than line breaks")
	}
	if in.Target.GameUserID != "" && evidence == "" {
		return nil, invalidRequest("evidence is needed to move or unbind a game account: how is it known whose it is?")
	}
	ticketIDs, err := existingTickets(ctx, tickets, role, in.TicketIDs)
	if err != nil {
		return nil, err
	}

	target := schema.AdminAgentRequestTarget{AdminAgentTarget: in.Target}
	current, err := s.presentState(ctx, target.AdminAgentTarget)
	if err != nil {
		return nil, err
	}
	if difference := current.complete(token.UserID, role, kind, &target); difference != "" {
		return nil, &toolError{Code: string(difference), Message: map[adminagentrequest.ResultReason]string{
			adminagentrequest.ResultReasonUserUnavailable: "an account of this target does not exist, is banned or may not be changed",
			adminagentrequest.ResultReasonTargetGone:      "there is no such binding or grant",
			adminagentrequest.ResultReasonValueChanged:    "it has another owner or value than the target says, or is already as asked for",
		}[difference]}
	}
	// Old grants may have any length. The administrator has to see the whole of it.
	if id := target.PlatformUserID; id != nil && len(*id) > postgresql.MaxSocialGrantUserIDBytes {
		return nil, invalidRequest("this grant is too long to be shown in a request; the administrator can delete it on the page of the user")
	}

	db := s.manager.DB.AdminAgentRequest
	now := s.now().UTC()
	pending := pendingTarget(kind, in.Target)
	// A request whose time is over no longer stands in the way.
	err = db.Update().
		Where(adminagentrequest.PendingTargetEQ(pending), adminagentrequest.ExpiresAtLTE(now)).
		SetState(adminagentrequest.StateExpired).ClearPendingTarget().
		Exec(ctx)
	if err != nil {
		return nil, fmt.Errorf("end an expired request: %w", err)
	}
	// The unique column below decides. This only saves a proposal of the day.
	exists, err := db.Query().Where(adminagentrequest.PendingTargetEQ(pending)).Exist(ctx)
	if err != nil {
		return nil, fmt.Errorf("look for a request about the same target: %w", err)
	}
	if exists {
		return nil, alreadyPending()
	}
	retryAfter, err := (&limiter{redis: s.manager.Redis}).takeRequest(ctx, token.UserID)
	if err != nil {
		return nil, &toolError{Code: toolErrorUnavailable}
	}
	if retryAfter > 0 {
		return nil, &toolError{Code: toolErrorRateLimited, RetryAfterSeconds: wholeSeconds(retryAfter)}
	}
	create := db.Create().
		SetUserID(token.UserID).SetTokenID(token.ID).SetTokenName(token.Name).
		SetType(kind).SetTarget(target).SetPendingTarget(pending).
		SetReason(reason).SetTicketIds(ticketIDs).
		SetCreatedAt(now).SetExpiresAt(now.Add(requestLifetime))
	if evidence != "" {
		create.SetEvidence(evidence)
	}
	row, err := create.Save(ctx)
	if postgresql.IsConstraintError(err) {
		return nil, alreadyPending()
	}
	if err != nil {
		return nil, fmt.Errorf("store a request: %w", err)
	}
	return row, nil
}

func alreadyPending() error {
	return &toolError{Code: toolErrorAlreadyPending, Message: "a request about the same account, grant or switch is waiting for a decision"}
}

// existingTickets returns the ticket IDs, each once.
func existingTickets(ctx context.Context, tickets TicketReader, role string, raw []string) ([]string, error) {
	ids := []string{}
	for _, id := range raw {
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return ids, nil
	}
	if len(ids) > maxTicketIDs || slices.ContainsFunc(ids, func(id string) bool { return !ticketIDForm.MatchString(id) }) {
		return nil, invalidRequest("ticketIds must be at most 10 whole ticket IDs")
	}
	found, err := tickets.AgentTicketIDs(ctx, role, ids)
	if err != nil {
		return nil, fmt.Errorf("look for tickets: %w", err)
	}
	if len(found) != len(ids) {
		return nil, &toolError{Code: toolErrorNotFound, Message: "one of the ticketIds does not exist"}
	}
	return ids, nil
}

// list returns one page of the requests to this administrator, the newest first,
// and how many there are.
func (s *requestService) list(ctx context.Context, userID string, closed bool, now time.Time, page, pageSize int) (rows []*postgresql.AdminAgentRequest, total int, err error) {
	shown := waiting(now.UTC())
	if closed {
		shown = adminagentrequest.Not(shown)
	}
	query := s.manager.DB.AdminAgentRequest.Query().Where(adminagentrequest.UserIDEQ(userID), shown)
	if total, err = query.Clone().Count(ctx); err != nil {
		return nil, 0, err
	}
	rows, err = query.
		Order(adminagentrequest.ByCreatedAt(sql.OrderDesc()), adminagentrequest.ByID(sql.OrderDesc())).
		Offset((page - 1) * pageSize).Limit(pageSize).
		All(ctx)
	return rows, total, err
}

// own returns a request to this administrator. Those to others do not exist.
func (s *requestService) own(ctx context.Context, userID, requestID string) (*postgresql.AdminAgentRequest, error) {
	id, err := strconv.Atoi(requestID)
	if err != nil {
		return nil, errRequestNotFound
	}
	row, err := s.manager.DB.AdminAgentRequest.Query().Where(adminagentrequest.IDEQ(id), adminagentrequest.UserIDEQ(userID)).Only(ctx)
	if postgresql.IsNotFound(err) {
		return nil, errRequestNotFound
	}
	return row, err
}

// decision is how a request ends.
type decision struct {
	state  adminagentrequest.State
	reason adminagentrequest.ResultReason
	note   string
	at     time.Time
}

// end writes a decision down. That the request is still waiting is a condition
// of this one statement, and of nothing else: it is what lets a request be
// decided, and so be carried out, a single time.
func (d decision) end(ctx context.Context, db *postgresql.Client, id int) error {
	update := db.AdminAgentRequest.Update().
		Where(adminagentrequest.IDEQ(id), waiting(d.at)).
		SetState(d.state).SetDecidedAt(d.at).ClearPendingTarget()
	if d.reason != "" {
		update.SetResultReason(d.reason)
	}
	if d.note != "" {
		update.SetNote(d.note)
	}
	count, err := update.Save(ctx)
	if err == nil && count == 0 {
		return errRequestNotPending
	}
	return err
}

// of returns the request as the decision has left it.
func (d decision) of(row *postgresql.AdminAgentRequest) *postgresql.AdminAgentRequest {
	ended := *row
	ended.State, ended.DecidedAt = d.state, &d.at
	if d.note != "" {
		ended.Note = &d.note
	}
	return &ended
}

func (s *requestService) reject(ctx context.Context, userID, requestID, note string) (*postgresql.AdminAgentRequest, error) {
	row, err := s.own(ctx, userID, requestID)
	if err != nil {
		return nil, err
	}
	rejected := decision{state: adminagentrequest.StateRejected, note: note, at: s.now().UTC()}
	if err := rejected.end(ctx, s.manager.DB, row.ID); err != nil {
		return row, err
	}
	return rejected.of(row), nil
}

// approve carries a request out if everything is still as it says. The accounts
// are reserved in the order of the admin pages (the game account, then the users)
// before the present state is read. The request comes with every error but that it
// does not exist.
//
// The change and the end of the request are one transaction. What follows it, the
// audit entry, the notice and the caches, comes after the change on the admin
// pages too. An error that is none of those above leaves open what has happened:
// the request in the database tells.
func (s *requestService) approve(ctx context.Context, actorID, actorRole, requestID string) (*postgresql.AdminAgentRequest, *accountChange, error) {
	row, err := s.own(ctx, actorID, requestID)
	if err != nil {
		return nil, nil, err
	}
	target := row.Target.AdminAgentTarget
	accounts := accountsOf(target)
	var reservation *gamebindings.Reservation
	if target.GameUserID != "" {
		if reservation, err = gamebindings.Reserve(ctx, s.manager, target.Server, target.GameUserID, accounts...); err == nil {
			defer reservation.Release()
		}
	} else {
		var release func()
		if release, err = s.manager.DB.LockUserMutations(ctx, accounts...); err == nil {
			defer release()
		}
	}
	if err != nil {
		return row, nil, fmt.Errorf("%w: %w", errAccountBusy, err)
	}

	current, err := s.presentState(ctx, target)
	if err != nil {
		return row, nil, err
	}
	endAs := func(state adminagentrequest.State, reason adminagentrequest.ResultReason) error {
		ctx, cancel := harukiAPIHelper.CleanupContext(ctx)
		defer cancel()
		return decision{state: state, reason: reason, at: s.now().UTC()}.end(ctx, s.manager.DB, row.ID)
	}
	difference := current.difference(actorID, actorRole, row.Type, row.Target)
	if difference == "" {
		done := decision{state: adminagentrequest.StateDone, at: s.now().UTC()}
		change, err := s.carryOut(ctx, row, current, reservation, func(db *postgresql.Client) error { return done.end(ctx, db, row.ID) })
		switch {
		case err == nil:
			return done.of(row), change, nil
		case errors.Is(err, errRequestNotPending):
			return row, nil, err
		case !errors.Is(err, errRequestChanged):
			// This waits for the transaction to end when it is not yet clear
			// whether it has been committed, and finds the request still waiting
			// only when it has not.
			if endErr := endAs(adminagentrequest.StateFailed, adminagentrequest.ResultReasonInternalError); endErr != nil {
				return row, nil, fmt.Errorf("it is not known whether request %d was carried out: %w (and then: %v)", row.ID, err, endErr)
			}
			return row, nil, fmt.Errorf("%w: %w", errRequestFailed, err)
		}
		difference = adminagentrequest.ResultReasonValueChanged
	}
	if err := endAs(adminagentrequest.StateChanged, difference); err != nil {
		return row, nil, err
	}
	row.ResultReason = &difference
	return row, nil, errRequestChanged
}

// accountChange is the audit entry of a change, as the admin pages write it.
type accountChange struct {
	action, targetType, targetID string
	metadata                     map[string]any
}

// carryOut makes the change, and ends the request in the same transaction. It
// returns errRequestChanged when there is nothing to change any more.
func (s *requestService) carryOut(ctx context.Context, row *postgresql.AdminAgentRequest, current *presentState, reservation *gamebindings.Reservation, end func(*postgresql.Client) error) (*accountChange, error) {
	target := row.Target
	onAccount := func(action, userID string, metadata map[string]any) *accountChange {
		return &accountChange{action, adminCoreModule.AuditTargetTypeUser, userID, metadata}
	}
	onGameAccount := func(action string, metadata map[string]any) *accountChange {
		return &accountChange{action, adminCoreModule.AuditTargetTypeGameAccount, target.Server + ":" + target.GameUserID, metadata}
	}
	binding := current.bindings[gameAccountKey{target.Server, target.GameUserID}]
	var change *accountChange
	var err error
	switch row.Type {
	case adminagentrequest.TypeClearQqBinding:
		err = s.inTx(ctx, end, func(tx *postgresql.Tx) (int, error) {
			links, grants, err := tx.ClearSocialLinkAndGrants(ctx, target.UserID)
			change = onAccount(adminCoreModule.AuditActionUserSocialClear, target.UserID, map[string]any{"deleted": true, "deletedGrants": grants})
			return links, err
		})
	case adminagentrequest.TypeDeleteBotGrant:
		slot := slotOf(target.GrantID)
		change = onAccount(adminCoreModule.AuditActionUserAuthorizedSocialDelete, target.UserID, map[string]any{"platformID": slot})
		err = s.inTx(ctx, end, func(tx *postgresql.Tx) (int, error) { return tx.Client().DeleteSocialGrant(ctx, target.UserID, slot) })
	case adminagentrequest.TypeSetCnMysekaiUpload:
		change = onAccount(adminCoreModule.AuditActionUserAllowCNMysekaiUpdate, target.UserID, map[string]any{"allowCNMysekai": *target.Allow})
		// The admin page does not reserve the account for this switch.
		err = s.inTx(ctx, end, func(tx *postgresql.Tx) (int, error) {
			return tx.User.Update().Where(userSchema.IDEQ(target.UserID), userSchema.AllowCnMysekaiNEQ(*target.Allow)).SetAllowCnMysekai(*target.Allow).Save(ctx)
		})
	case adminagentrequest.TypeReassignGameAccount:
		change = onGameAccount(adminCoreModule.AuditActionGameAccountBindingReassign, map[string]any{"sourceUserID": target.FromUserID, "targetUserID": target.ToUserID, "changed": true})
		if err = reservation.Transfer(ctx, binding, target.ToUserID, end); err == nil {
			s.mail(target.FromUserID, binding.Edges.User.Email, mailtemplate.GameAccountMovedByAdmin(target.Server, target.GameUserID, s.now()))
		}
	case adminagentrequest.TypeUnbindGameAccount:
		change = onGameAccount(adminCoreModule.AuditActionGameAccountBindingDelete, map[string]any{"sourceUserID": target.UserID})
		err = reservation.Unbind(ctx, binding, end)
	default:
		err = fmt.Errorf("unknown type of request %q", row.Type)
	}
	if postgresql.IsNotFound(err) {
		err = errRequestChanged
	}
	return change, err
}

// inTx ends the request and makes the change. write returns how much it has
// changed.
func (s *requestService) inTx(ctx context.Context, end func(*postgresql.Client) error, write func(*postgresql.Tx) (int, error)) error {
	tx, err := s.manager.DB.Tx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := end(tx.Client()); err != nil {
		return err
	}
	count, err := write(tx)
	if err != nil {
		return err
	}
	if count == 0 {
		return errRequestChanged
	}
	return tx.Commit()
}
