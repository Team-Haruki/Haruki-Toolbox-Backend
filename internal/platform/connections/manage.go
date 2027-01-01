package connections

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/ent/toolbox/schema"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/authorizesocialplatforminfo"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/connection"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/connectionaccount"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/gameaccountbinding"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/socialplatforminfo"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
)

var (
	ErrInvalidChoice   = errors.New("the accounts or kinds of data are not valid")
	ErrAccountNotOwned = errors.New("a chosen game account does not belong to the user")
	ErrTooMany         = errors.New("too many connections")
	ErrVerifiedByOther = errors.New("another user has verified the QQ number")
	ErrNotFound        = errors.New("no such connection")
	ErrConsentRequired = errors.New("the user has to agree that the data leaves China")
)

// Why a connection ended.
const (
	RevokedByUser     = "user"
	RevokedByIdentity = "identity"
	RevokedByAdmin    = "admin"
)

// Subject is who is being connected and what is known about them.
type Subject struct {
	Identity
	BotID         string
	DisplayName   string
	IdentityGroup string
	Source        string
	// AbroadConsentAt is when the user agreed that the data passes platforms and
	// servers outside China. Only Discord and Telegram need it. What QQ users can
	// agree to is Choice.AbroadRender.
	AbroadConsentAt time.Time
}

// CheckConsent refuses, with ErrConsentRequired, to connect subject without the
// consent that its platform needs. A change of what is connected needs none.
func CheckConsent(subject Subject) error {
	if onlyConnected(subject.Platform) && subject.Source != "" && subject.AbroadConsentAt.IsZero() {
		return ErrConsentRequired
	}
	return nil
}

// Choice is what a user lets an identity do.
type Choice struct {
	AccountScope      string
	Accounts          []postgresql.GameAccountKey // for ScopeSelected
	DataTypes         []string
	AllowListAccounts bool
	Note              string
	// AbroadRender lets pictures with the data of the user be made in Japan, if
	// the operator of the bot wants that. Nothing else depends on it. Discord and
	// Telegram have no such choice: without the consent there is no connection.
	AbroadRender bool
}

// Everything is the choice that a grant from before connections stands for.
func Everything(allowList bool, note string) Choice {
	return Choice{AccountScope: ScopeAll, DataTypes: []string{DataSuite, DataMySekai}, AllowListAccounts: allowList, Note: note}
}

// CheckChoice refuses, with ErrInvalidChoice, what Connect would refuse without
// looking at the accounts.
func CheckChoice(choice Choice) error {
	if !choice.valid() {
		return ErrInvalidChoice
	}
	return nil
}

func (c Choice) valid() bool {
	if len(c.DataTypes) == 0 || len(c.Note) > postgresql.MaxSocialGrantCommentBytes {
		return false
	}
	for i, kind := range c.DataTypes {
		if (kind != DataSuite && kind != DataMySekai) || slices.Contains(c.DataTypes[:i], kind) {
			return false
		}
	}
	switch c.AccountScope {
	case ScopeAll:
		return len(c.Accounts) == 0
	case ScopeSelected:
		// None is possible: the chosen accounts may have left the user since.
		return len(c.Accounts) <= MaxListed
	default:
		return false
	}
}

// Result is a connection after a change.
type Result struct {
	Item Item
	// Widened reports that the owner is told by mail: the identity may do more
	// than before, or a code has connected it.
	Widened bool
}

// Change is Connect for an identity that is connected already, or has been from
// before connections: it only stores another choice.
func Change(ctx context.Context, db *postgresql.Client, policy Policy, userID string, identity Identity, choice Choice) (Result, error) {
	return Connect(ctx, db, policy, userID, Subject{Identity: identity}, choice)
}

// Connect stores that userID lets subject do what choice says. It changes the
// connection that they have already, and replaces everything from before
// connections that opened accounts to the same identity. The caller holds the
// lock on the user and the identity.
func Connect(ctx context.Context, db *postgresql.Client, policy Policy, userID string, subject Subject, choice Choice) (Result, error) {
	if !choice.valid() {
		return Result{}, ErrInvalidChoice
	}
	if err := CheckConsent(subject); err != nil {
		return Result{}, err
	}
	var result Result
	byCode := subject.Source == SourceLinkCode
	err := inTx(ctx, db, func(tx *postgresql.Tx) error {
		bindings, err := ownBindings(ctx, tx, userID, choice)
		if err != nil {
			return err
		}
		existing, err := tx.Connection.Query().Where(append(active(subject.Identity), connection.UserIDEQ(userID))...).WithAccounts().Only(ctx)
		if err != nil && !postgresql.IsNotFound(err) {
			return err
		}
		old, err := deleteLegacy(ctx, tx, policy, userID, subject.Identity)
		if err != nil {
			return err
		}
		confirmedAt, createdAt := policy.now, policy.now
		if old.confirmation != nil {
			createdAt = old.confirmation.ConfirmedAt
		}
		change := subject.Source == ""
		switch {
		case old.verified:
			subject.Source = SourceQQMail
		case existing != nil && (change || isProven(existing.Source) && !isProven(subject.Source)):
			subject.Source, confirmedAt = existing.Source, existing.ConfirmedAt
		case !change:
		case old.confirmation != nil:
			c := old.confirmation
			confirmedAt = c.ConfirmedAt
			subject = Subject{Identity: subject.Identity, BotID: c.BotID, DisplayName: c.DisplayName, IdentityGroup: c.IdentityGroup, Source: SourceMigrated}
		case old.granted && !needsConfirmation(subject.Identity):
			subject.Source = SourceQQInput
		default:
			return ErrNotFound
		}
		if err := checkRoom(ctx, tx, userID, subject, existing); err != nil {
			return err
		}
		consentAt := consentAfter(existing, subject, choice, policy.now)
		id, verified := 0, subject.Source == SourceQQMail
		var before []*postgresql.ConnectionAccount
		if existing != nil {
			id, before = existing.ID, existing.Edges.Accounts
			result.Widened = widens(existing, choice, bindings)
			update := tx.Connection.UpdateOneID(id).
				SetSource(subject.Source).SetVerified(verified).SetConfirmedAt(confirmedAt).
				SetAccountScope(choice.AccountScope).SetDataTypes(choice.DataTypes).
				SetAllowListAccounts(choice.AllowListAccounts).SetNote(choice.Note)
			if subject.BotID != "" {
				update.SetBotID(subject.BotID).SetDisplayName(subject.DisplayName).SetIdentityGroup(subject.IdentityGroup)
			}
			if consentAt != nil {
				update.SetAbroadConsentAt(*consentAt)
			} else {
				update.ClearAbroadConsentAt()
			}
			if err := update.Exec(ctx); err != nil {
				return err
			}
		} else {
			result.Widened = byCode || !old.verified && !old.granted || choice.AllowListAccounts && !old.listed
			created, err := tx.Connection.Create().
				SetUserID(userID).SetApp(AppBot).
				SetPlatform(subject.Platform).SetPlatformUserID(subject.PlatformUserID).
				SetBotID(subject.BotID).SetDisplayName(subject.DisplayName).SetIdentityGroup(subject.IdentityGroup).
				SetSource(subject.Source).SetVerified(verified).SetCreatedAt(createdAt).SetConfirmedAt(confirmedAt).
				SetNillableAbroadConsentAt(consentAt).
				SetAccountScope(choice.AccountScope).SetDataTypes(choice.DataTypes).
				SetAllowListAccounts(choice.AllowListAccounts).SetNote(choice.Note).
				Save(ctx)
			if err != nil {
				return err
			}
			id = created.ID
		}
		if err := setAccounts(ctx, tx, id, before, bindings); err != nil {
			return err
		}
		row, err := tx.Connection.Query().Where(connection.IDEQ(id)).WithAccounts(stillOwnedBy(userID)).Only(ctx)
		if err != nil {
			return err
		}
		result.Item = connectionItem(row)
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	return result, nil
}

// consentAfter is when the user agreed that data leaves China, as it is after a
// change. Agreeing again to the same does not make the time a later one.
func consentAfter(existing *postgresql.Connection, subject Subject, choice Choice, now time.Time) *time.Time {
	var before *time.Time
	if existing != nil {
		before = existing.AbroadConsentAt
	}
	switch {
	case onlyConnected(subject.Platform):
		if subject.AbroadConsentAt.IsZero() {
			return before
		}
		return &subject.AbroadConsentAt
	case !choice.AbroadRender:
		return nil
	case before != nil:
		return before
	default:
		return &now
	}
}

// setAccounts writes only the difference. Writing a row locks its game account,
// and a change of that account in the meantime waits for the rows.
func setAccounts(ctx context.Context, tx *postgresql.Tx, id int, before []*postgresql.ConnectionAccount, bindings []int) error {
	added := slices.Clone(bindings)
	var removed []int
	for _, account := range before {
		if i := slices.Index(added, account.GameAccountBindingID); i >= 0 {
			added = slices.Delete(added, i, i+1)
		} else {
			removed = append(removed, account.ID)
		}
	}
	if len(removed) > 0 {
		if _, err := tx.ConnectionAccount.Delete().Where(connectionaccount.IDIn(removed...)).Exec(ctx); err != nil {
			return err
		}
	}
	if len(added) == 0 {
		return nil
	}
	rows := make([]*postgresql.ConnectionAccountCreate, 0, len(added))
	for _, binding := range added {
		rows = append(rows, tx.ConnectionAccount.Create().SetConnectionID(id).SetGameAccountBindingID(binding))
	}
	err := tx.ConnectionAccount.CreateBulk(rows...).Exec(ctx)
	if postgresql.IsConstraintError(err) {
		return ErrAccountNotOwned // unbound a moment ago
	}
	return err
}

func ownBindings(ctx context.Context, tx *postgresql.Tx, userID string, choice Choice) ([]int, error) {
	if choice.AccountScope != ScopeSelected {
		return nil, nil
	}
	rows, err := tx.GameAccountBinding.Query().
		Where(gameaccountbinding.HasUserWith(user.IDEQ(userID)), gameaccountbinding.VerifiedEQ(true)).All(ctx)
	if err != nil {
		return nil, err
	}
	owned := make(map[postgresql.GameAccountKey]int, len(rows))
	for _, row := range rows {
		owned[postgresql.GameAccountKey{Server: row.Server, GameUserID: row.GameUserID}] = row.ID
	}
	ids := make([]int, 0, len(choice.Accounts))
	for _, account := range choice.Accounts {
		id, ok := owned[account]
		if !ok {
			return nil, ErrAccountNotOwned
		}
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// checkRoom refuses a connection beyond the limits, and a second user for one
// verified QQ number.
func checkRoom(ctx context.Context, tx *postgresql.Tx, userID string, subject Subject, existing *postgresql.Connection) error {
	if subject.Source == SourceQQMail {
		others, err := VerifiedByOther(ctx, tx.Client(), userID, subject.Identity)
		if err == nil && !others {
			others, err = tx.SocialPlatformInfo.Query().Where(
				socialplatforminfo.PlatformEQ(subject.Platform),
				socialplatforminfo.PlatformUserIDEQ(subject.PlatformUserID),
				socialplatforminfo.UserSocialPlatformInfoNEQ(userID),
				socialplatforminfo.VerifiedEQ(true),
			).Exist(ctx)
		}
		if err != nil {
			return err
		}
		if others {
			return ErrVerifiedByOther
		}
	}
	if existing == nil {
		if err := RoomForUser(ctx, tx.Client(), userID); err != nil {
			return err
		}
	}
	if subject.Source != SourceQQInput && (existing == nil || existing.Source == SourceQQInput) {
		full, err := identityFull(ctx, tx.Client(), subject.Identity)
		if err != nil {
			return err
		}
		if full {
			return ErrTooMany
		}
	}
	return nil
}

// VerifiedByOther reports whether another user has a connection with the QQ
// number that they have verified. The caller holds the lock on the identity,
// and looks at the links from before connections itself.
func VerifiedByOther(ctx context.Context, db *postgresql.Client, userID string, identity Identity) (bool, error) {
	return db.Connection.Query().
		Where(append(active(identity), connection.UserIDNEQ(userID), connection.VerifiedEQ(true))...).Exist(ctx)
}

// RoomForUser refuses, with ErrTooMany, a user who has all the connections they
// may have.
func RoomForUser(ctx context.Context, db *postgresql.Client, userID string) error {
	count, err := db.Connection.Query().Where(connection.UserIDEQ(userID), connection.AppEQ(AppBot), connection.RevokedAtIsNil()).Count(ctx)
	if err == nil && count >= MaxPerUser {
		return ErrTooMany
	}
	return err
}

// RoomFor refuses, with ErrTooMany, an identity that has all the connections it
// may have.
func RoomFor(ctx context.Context, db *postgresql.Client, identity Identity) error {
	full, err := identityFull(ctx, db, identity)
	if err == nil && full {
		return ErrTooMany
	}
	return err
}

func identityFull(ctx context.Context, db *postgresql.Client, identity Identity) (bool, error) {
	count, err := db.Connection.Query().Where(append(active(identity), connection.SourceNEQ(SourceQQInput))...).Count(ctx)
	return count >= MaxPerIdentity, err
}

func widens(before *postgresql.Connection, after Choice, bindings []int) bool {
	if after.AllowListAccounts && !before.AllowListAccounts {
		return true
	}
	for _, kind := range after.DataTypes {
		if !slices.Contains(before.DataTypes, kind) {
			return true
		}
	}
	if before.AccountScope == ScopeAll {
		return false
	}
	return after.AccountScope == ScopeAll || slices.ContainsFunc(bindings, func(id int) bool {
		return !slices.ContainsFunc(before.Edges.Accounts, func(a *postgresql.ConnectionAccount) bool { return a.GameAccountBindingID == id })
	})
}

// legacy is what a user had for an identity before connections, as far as it
// still opened anything.
type legacy struct {
	rows         int // all of them
	verified     bool
	granted      bool
	listed       bool // the identity could list the accounts
	confirmation *schema.GrantConfirmation
}

func deleteLegacy(ctx context.Context, tx *postgresql.Tx, policy Policy, userID string, identity Identity) (legacy, error) {
	var found legacy
	link, err := tx.SocialPlatformInfo.Query().Where(
		socialplatforminfo.UserSocialPlatformInfoEQ(userID),
		socialplatforminfo.PlatformEQ(identity.Platform),
		socialplatforminfo.PlatformUserIDEQ(identity.PlatformUserID),
	).Only(ctx)
	if err != nil && !postgresql.IsNotFound(err) {
		return found, err
	}
	if link != nil {
		found.rows, found.verified, found.listed = 1, countsAsOwn(link), countsAsOwn(link)
		if err := tx.SocialPlatformInfo.DeleteOne(link).Exec(ctx); err != nil {
			return found, err
		}
	}
	grants, err := legacyGrants(tx.Client(), true, identity).Where(authorizesocialplatforminfo.UserIDEQ(userID)).All(ctx)
	if err != nil {
		return found, err
	}
	for _, grant := range grants {
		if status := policy.grantStatus(grant); status == StatusInvalid || status == StatusEnded {
			continue
		}
		found.granted = true
		found.listed = found.listed || grant.AllowFastVerification
		if Confirmed(grant) && (found.confirmation == nil || grant.Confirmation.ConfirmedAt.Before(found.confirmation.ConfirmedAt)) {
			found.confirmation = grant.Confirmation
		}
	}
	deleted, err := tx.AuthorizeSocialPlatformInfo.Delete().Where(
		authorizesocialplatforminfo.UserIDEQ(userID),
		authorizesocialplatforminfo.PlatformEQ(identity.Platform),
		authorizesocialplatforminfo.PlatformUserIDEQ(identity.PlatformUserID),
	).Exec(ctx)
	found.rows += deleted
	return found, err
}

// Revoke ends everything that lets identity read data of userID, and reports
// whether there was anything. The caller holds the lock on the user.
func Revoke(ctx context.Context, db *postgresql.Client, userID string, identity Identity, reason string, now time.Time) (bool, error) {
	ended := false
	err := inTx(ctx, db, func(tx *postgresql.Tx) error {
		revoked, err := tx.Connection.Update().Where(append(active(identity), connection.UserIDEQ(userID))...).
			SetRevokedAt(now).SetRevokedReason(reason).Save(ctx)
		if err != nil {
			return err
		}
		old, err := deleteLegacy(ctx, tx, Policy{}, userID, identity)
		ended = revoked > 0 || old.rows > 0
		return err
	})
	return ended && err == nil, err
}

// ChangeLegacy runs change, which removes or rewrites rows of userID from before
// connections. If that takes the last such row for an identity away, it ends the
// connection with the identity as well, and returns how many it ended: whoever
// withdraws access means all of it, and a connection that is not in use while
// they are switched off would open the accounts again later. The caller holds
// the lock on the user, and change uses the client that it gets.
func ChangeLegacy(ctx context.Context, db *postgresql.Client, userID, reason string, now time.Time, change func(*postgresql.Client) error) (int, error) {
	connected, err := db.Connection.Query().
		Where(connection.UserIDEQ(userID), connection.AppEQ(AppBot), connection.RevokedAtIsNil()).All(ctx)
	if err != nil {
		return 0, err
	}
	if len(connected) == 0 {
		return 0, change(db)
	}
	var ended []int
	err = inTx(ctx, db, func(tx *postgresql.Tx) error {
		before, err := legacyIdentities(ctx, tx, userID)
		if err != nil {
			return err
		}
		if err := change(tx.Client()); err != nil {
			return err
		}
		after, err := legacyIdentities(ctx, tx, userID)
		if err != nil {
			return err
		}
		for _, c := range connected {
			if identity := (Identity{c.Platform, c.PlatformUserID}); before[identity] && !after[identity] {
				ended = append(ended, c.ID)
			}
		}
		if len(ended) == 0 {
			return nil
		}
		return tx.Connection.Update().Where(connection.IDIn(ended...)).SetRevokedAt(now).SetRevokedReason(reason).Exec(ctx)
	})
	if err != nil {
		return 0, err
	}
	return len(ended), nil
}

// legacyIdentities are those that a row from before connections names.
func legacyIdentities(ctx context.Context, tx *postgresql.Tx, userID string) (map[Identity]bool, error) {
	named := map[Identity]bool{}
	links, err := tx.SocialPlatformInfo.Query().
		Where(socialplatforminfo.UserSocialPlatformInfoEQ(userID), socialplatforminfo.VerifiedEQ(true)).All(ctx)
	if err != nil {
		return nil, err
	}
	for _, link := range links {
		named[Identity{link.Platform, link.PlatformUserID}] = true
	}
	grants, err := tx.AuthorizeSocialPlatformInfo.Query().Where(authorizesocialplatforminfo.UserIDEQ(userID)).
		Select(authorizesocialplatforminfo.FieldPlatform, authorizesocialplatforminfo.FieldPlatformUserID).All(ctx)
	if err != nil {
		return nil, err
	}
	for _, grant := range grants {
		named[Identity{grant.Platform, grant.PlatformUserID}] = true
	}
	return named, nil
}

// Revoked counts what RevokeAll ended.
type Revoked struct{ Connections, Links, Grants int }

// RevokeAll ends every access that userID has given to an identity. The caller
// holds the lock on the user.
func RevokeAll(ctx context.Context, db *postgresql.Client, userID, reason string, now time.Time) (Revoked, error) {
	var ended Revoked
	err := inTx(ctx, db, func(tx *postgresql.Tx) (err error) {
		if ended.Connections, err = tx.Connection.Update().Where(connection.UserIDEQ(userID), connection.RevokedAtIsNil()).
			SetRevokedAt(now).SetRevokedReason(reason).Save(ctx); err != nil {
			return err
		}
		if ended.Links, err = tx.SocialPlatformInfo.Delete().Where(socialplatforminfo.UserSocialPlatformInfoEQ(userID)).Exec(ctx); err != nil {
			return err
		}
		ended.Grants, err = tx.AuthorizeSocialPlatformInfo.Delete().Where(authorizesocialplatforminfo.UserIDEQ(userID)).Exec(ctx)
		return err
	})
	if err != nil {
		return Revoked{}, err
	}
	return ended, nil
}

// ConfirmGrants records that a bot user has confirmed the grants made to it
// before connections. It returns how many users that is new for and how many
// there are. Repeating it changes nothing.
func ConfirmGrants(ctx context.Context, db *postgresql.Client, policy Policy, subject Subject, now time.Time) (confirmed, total int, err error) {
	rows, err := legacyGrants(db, true, subject.Identity).All(ctx)
	if err != nil {
		return 0, 0, err
	}
	owners := map[string]bool{} // whether the grants of the user are confirmed already
	for _, row := range rows {
		if policy.EnabledFor(row.UserID) {
			owners[row.UserID] = owners[row.UserID] || Confirmed(row)
		}
	}
	record := &schema.GrantConfirmation{
		Platform: subject.Platform, PlatformUserID: subject.PlatformUserID,
		BotID: subject.BotID, DisplayName: subject.DisplayName, IdentityGroup: subject.IdentityGroup, ConfirmedAt: now,
	}
	for _, row := range rows {
		if !policy.EnabledFor(row.UserID) || Confirmed(row) {
			continue
		}
		// The row says itself for whom it is, so it needs no lock on the user.
		if err := db.AuthorizeSocialPlatformInfo.Update().Where(
			authorizesocialplatforminfo.IDEQ(row.ID),
			authorizesocialplatforminfo.PlatformEQ(subject.Platform),
			authorizesocialplatforminfo.PlatformUserIDEQ(subject.PlatformUserID),
		).SetConfirmation(record).Exec(ctx); err != nil {
			return 0, 0, err
		}
	}
	for _, before := range owners {
		if !before {
			confirmed++
		}
	}
	return confirmed, len(owners), nil
}

func inTx(ctx context.Context, db *postgresql.Client, change func(*postgresql.Tx) error) error {
	tx, err := db.Tx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := change(tx); err != nil {
		return err
	}
	return tx.Commit()
}
