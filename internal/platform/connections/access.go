package connections

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/runtimeconfig"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/authorizesocialplatforminfo"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/connection"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/connectionaccount"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/gameaccountbinding"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/predicate"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/socialplatforminfo"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"

	"entgo.io/ent/dialect/sql"
)

// Why an identity may not read. The bot tells its user what to do from these.
const (
	CodeConnectionRequired = "connection_required"
	CodeGrantNeedsConfirm  = "grant_needs_confirm"
	CodeAccountNotSelected = "account_not_selected"
	CodeDataNotSelected    = "data_type_not_selected"
	CodeOwnerBanned        = "owner_banned"
)

// Access is the answer to a read.
type Access struct {
	Allowed bool
	// Code says why not. It is empty for the accounts of a user who does not use
	// connections: the bot would point its user to a page that they do not have.
	Code string
	// NeedsConfirm reports that only a grant opened the account which stops
	// working unless the identity confirms it.
	NeedsConfirm bool
	// AbroadRender reports that pictures with this data may be made in Japan: the
	// owner has agreed to it for the connection that opened the account. Nothing
	// from before connections can say so.
	AbroadRender bool
	// unused is the connection that opened the account, if its last use is not
	// from today.
	unused int
}

// RecordUse notes that access was used, at most once a day for a connection.
func RecordUse(ctx context.Context, db *postgresql.Client, access Access, now time.Time) error {
	if access.unused == 0 {
		return nil
	}
	return db.Connection.Update().Where(connection.IDEQ(access.unused), unusedSince(now)).SetLastUsedAt(now).Exec(ctx)
}

func unusedSince(now time.Time) predicate.Connection {
	return connection.Or(connection.LastUsedAtIsNil(), connection.LastUsedAtLT(now.Add(-24*time.Hour)))
}

// Read decides whether identity may read dataType of the game account in
// binding, which is verified and loaded with its user and their
// social_platform_info.
func Read(ctx context.Context, db *postgresql.Client, policy Policy, binding *postgresql.GameAccountBinding, identity Identity, dataType utils.UploadDataType) (Access, error) {
	if binding == nil || binding.Edges.User == nil {
		return Access{}, errors.New("the game account has no owner")
	}
	owner := binding.Edges.User
	enabled := policy.EnabledFor(owner.ID)
	if enabled {
		found, err := db.Connection.Query().
			Where(append(active(identity), connection.UserIDEQ(owner.ID))...).
			WithAccounts(func(q *postgresql.ConnectionAccountQuery) {
				q.Where(connectionaccount.GameAccountBindingIDEQ(binding.ID))
			}).
			Only(ctx)
		if err == nil {
			return readConnection(found, dataType, policy.now), nil
		}
		if !postgresql.IsNotFound(err) {
			return Access{}, err
		}
	}
	if own := owner.Edges.SocialPlatformInfo; countsAsOwn(own) && own.Platform == identity.Platform && own.PlatformUserID == identity.PlatformUserID {
		return Access{Allowed: true}, nil
	}
	// allow_fast_verification is not asked for on purpose: it lets the identity
	// list the accounts, which is another question.
	grants := legacyGrants(db, enabled, identity).Where(authorizesocialplatforminfo.UserIDEQ(owner.ID))
	if !enabled {
		found, err := grants.Exist(ctx)
		return Access{Allowed: found}, err
	}
	rows, err := grants.Select(authorizesocialplatforminfo.FieldPlatform, authorizesocialplatforminfo.FieldPlatformUserID, authorizesocialplatforminfo.FieldConfirmation).All(ctx)
	switch {
	case err != nil:
		return Access{}, err
	case len(rows) == 0:
		return Access{Code: CodeConnectionRequired}, nil
	case !needsConfirmation(identity) || slices.ContainsFunc(rows, Confirmed):
		return Access{Allowed: true}, nil
	case policy.legacyEnded():
		return Access{Code: CodeGrantNeedsConfirm}, nil
	default:
		return Access{Allowed: true, NeedsConfirm: true}, nil
	}
}

// readConnection needs the accounts of the connection narrowed to the one asked
// for.
func readConnection(c *postgresql.Connection, dataType utils.UploadDataType, now time.Time) Access {
	if !opensData(c.DataTypes, dataType) {
		return Access{Code: CodeDataNotSelected}
	}
	if c.AccountScope != ScopeAll && (c.AccountScope != ScopeSelected || len(c.Edges.Accounts) == 0) {
		return Access{Code: CodeAccountNotSelected}
	}
	access := Access{Allowed: true, AbroadRender: c.AbroadConsentAt != nil}
	if c.LastUsedAt == nil || c.LastUsedAt.Before(now.Add(-24*time.Hour)) {
		access.unused = c.ID
	}
	return access
}

func opensData(chosen []string, dataType utils.UploadDataType) bool {
	switch dataType {
	case utils.UploadDataTypeSuite:
		return slices.Contains(chosen, DataSuite)
	case utils.UploadDataTypeMysekai, utils.UploadDataTypeMysekaiBirthdayParty:
		return slices.Contains(chosen, DataMySekai)
	default:
		return false
	}
}

// Confirmed reports whether the identity that a grant names has confirmed it.
func Confirmed(grant *postgresql.AuthorizeSocialPlatformInfo) bool {
	c := grant.Confirmation
	return c != nil && c.Platform == grant.Platform && c.PlatformUserID == grant.PlatformUserID
}

func active(identity Identity) []predicate.Connection {
	return []predicate.Connection{
		connection.AppEQ(AppBot),
		connection.PlatformEQ(identity.Platform),
		connection.PlatformUserIDEQ(identity.PlatformUserID),
		connection.RevokedAtIsNil(),
	}
}

// countsAsOwn reports whether link, from before connections, proves that its
// user has the account at the app.
func countsAsOwn(link *postgresql.SocialPlatformInfo) bool {
	return link != nil && link.Verified && !onlyConnected(link.Platform)
}

// legacyGrants are the grants to identity that count. Users of connections need
// no QQ account of their own for them.
func legacyGrants(db *postgresql.Client, enabled bool, identity Identity) *postgresql.AuthorizeSocialPlatformInfoQuery {
	q := db.AuthorizeSocialPlatformInfo.Query().Where(
		authorizesocialplatforminfo.PlatformEQ(identity.Platform),
		authorizesocialplatforminfo.PlatformUserIDEQ(identity.PlatformUserID),
	)
	if onlyConnected(identity.Platform) {
		q.Where(func(s *sql.Selector) { s.Where(sql.False()) })
	}
	if enabled {
		postgresql.BoundSocialGrants(q)
	} else {
		postgresql.ActiveSocialGrants(q)
	}
	return q
}

// DormantGrants counts the earlier grants that open nothing now, because their
// owner has no verified QQ account of their own, and would open accounts as soon
// as the settings change from before to next. Nobody expects that of them, so
// they have to be deleted first. Owners who have had a connection are left out:
// for them the rules of connections have been in use already.
func DormantGrants(ctx context.Context, db *postgresql.Client, before, next Policy) (int, error) {
	if next.Off() || before.settings.Mode == runtimeconfig.ConnectionsOn {
		return 0, nil
	}
	q := db.AuthorizeSocialPlatformInfo.Query().Where(authorizesocialplatforminfo.HasUserWith(
		user.Not(user.HasSocialPlatformInfoWith(socialplatforminfo.VerifiedEQ(true))),
		user.Not(user.HasConnections()),
	))
	postgresql.BoundSocialGrants(q)
	if next.settings.Mode == runtimeconfig.ConnectionsTrial {
		q.Where(authorizesocialplatforminfo.UserIDIn(next.settings.TrialUserIDs...))
	}
	if before.settings.Mode == runtimeconfig.ConnectionsTrial {
		q.Where(authorizesocialplatforminfo.UserIDNotIn(before.settings.TrialUserIDs...))
	}
	return q.Count(ctx)
}

// ListedAccount is a game account that an identity can find without knowing its
// ID.
type ListedAccount struct {
	Server     string
	GameUserID string
	IsDefault  bool
	Source     string
}

// ErrOwnerBanned answers for an identity whose accounts belong to banned users.
var ErrOwnerBanned = errors.New("the owner of the accounts is banned")

// List returns the accounts that identity can find: first those that it or the
// user has proven to belong together, the latest first.
func List(ctx context.Context, db *postgresql.Client, policy Policy, identity Identity) ([]ListedAccount, error) {
	withAccounts := func(q *postgresql.UserQuery) {
		q.WithGameAccountBindings(func(q *postgresql.GameAccountBindingQuery) {
			q.Where(gameaccountbinding.VerifiedEQ(true)).Order(gameaccountbinding.ByID())
		})
	}
	own, err := db.SocialPlatformInfo.Query().
		Where(
			socialplatforminfo.PlatformEQ(identity.Platform),
			socialplatforminfo.PlatformUserIDEQ(identity.PlatformUserID),
			socialplatforminfo.VerifiedEQ(true),
		).
		WithUser(withAccounts).Only(ctx)
	if err != nil && !postgresql.IsNotFound(err) {
		return nil, err
	}
	if !countsAsOwn(own) {
		own = nil
	}
	grants := legacyGrants(db, !policy.Off(), identity).
		Where(authorizesocialplatforminfo.AllowFastVerificationEQ(true)).
		Order(authorizesocialplatforminfo.ByID())
	rows, err := grants.WithUser(func(q *postgresql.UserQuery) {
		withAccounts(q)
		q.WithSocialPlatformInfo()
	}).All(ctx)
	if err != nil {
		return nil, err
	}
	var connected []*postgresql.Connection
	decided := map[string]bool{} // users whose connection decides, not their earlier rows
	if !policy.Off() {
		owners := make([]string, 0, len(rows)+1)
		if own != nil {
			owners = append(owners, own.UserSocialPlatformInfo)
		}
		for _, row := range rows {
			owners = append(owners, row.UserID)
		}
		if len(owners) > 0 {
			ids, err := db.Connection.Query().Where(append(active(identity), connection.UserIDIn(owners...))...).
				Select(connection.FieldUserID).Strings(ctx)
			if err != nil {
				return nil, err
			}
			for _, id := range ids {
				decided[id] = policy.EnabledFor(id)
			}
		}
		connected, err = db.Connection.Query().
			Where(append(active(identity), connection.AllowListAccountsEQ(true))...).
			Order(provenFirst, connection.ByConfirmedAt(sql.OrderDesc()), connection.ByID(sql.OrderDesc())).
			Limit(2 * MaxPerIdentity).
			WithUser(withAccounts).
			WithAccounts().
			All(ctx)
		if err != nil {
			return nil, err
		}
	}

	result := make([]ListedAccount, 0, 8)
	seen := map[int]bool{}
	counted := 0 // the accounts of users of connections: only they are limited
	add := func(owner *postgresql.User, source string, opens func(*postgresql.GameAccountBinding) bool) {
		limited := policy.EnabledFor(owner.ID)
		for _, b := range owner.Edges.GameAccountBindings {
			if limited && counted == MaxListed {
				return
			}
			if !seen[b.ID] && opens(b) {
				seen[b.ID] = true
				if limited {
					counted++
				}
				result = append(result, ListedAccount{Server: b.Server, GameUserID: b.GameUserID, IsDefault: b.IsDefault, Source: source})
			}
		}
	}
	all := func(*postgresql.GameAccountBinding) bool { return true }
	banned := false
	addConnections := func(proven bool) {
		for _, c := range connected {
			owner := c.Edges.User
			if owner == nil || !policy.EnabledFor(owner.ID) || isProven(c.Source) != proven {
				continue
			}
			if owner.Banned {
				banned = true
				continue
			}
			add(owner, c.Source, func(b *postgresql.GameAccountBinding) bool { return opensAccount(c, b) })
		}
	}
	addConnections(true)
	if own != nil && own.Edges.User != nil && !decided[own.Edges.User.ID] {
		if own.Edges.User.Banned {
			return nil, ErrOwnerBanned
		}
		add(own.Edges.User, SourceQQMail, all)
	}
	addConnections(false)
	// Anybody can grant access to any QQ number, so a banned grantor only takes
	// their own accounts out of the answer.
	for _, row := range rows {
		owner := row.Edges.User
		if owner == nil || owner.Banned || decided[owner.ID] {
			continue
		}
		if policy.EnabledFor(owner.ID) {
			if needsConfirmation(identity) && !Confirmed(row) && policy.legacyEnded() {
				continue
			}
		} else if link := owner.Edges.SocialPlatformInfo; link == nil || !link.Verified {
			continue
		}
		add(owner, SourceLegacy, all)
	}
	if len(result) == 0 && banned {
		return nil, ErrOwnerBanned
	}
	return result, nil
}

// isProven reports whether the identity or its mailbox took part in connecting.
func isProven(source string) bool { return source == SourceLinkCode || source == SourceQQMail }

func provenFirst(s *sql.Selector) {
	s.OrderExpr(sql.ExprP("CASE WHEN " + s.C(connection.FieldSource) + " IN ('" + SourceLinkCode + "', '" + SourceQQMail + "') THEN 0 ELSE 1 END"))
}

func opensAccount(c *postgresql.Connection, b *postgresql.GameAccountBinding) bool {
	switch c.AccountScope {
	case ScopeAll:
		return true
	case ScopeSelected:
		return slices.ContainsFunc(c.Edges.Accounts, func(a *postgresql.ConnectionAccount) bool { return a.GameAccountBindingID == b.ID })
	default:
		return false
	}
}

// QQFeatures reports whether userID may use what is kept for people with a QQ
// account, such as uploading MySekai data: a QQ number whose mailbox they can
// read, or a user of an official bot who confirmed the connection. A number
// that was only typed proves nothing. One identity opens it for one user, the
// first it confirmed.
func QQFeatures(ctx context.Context, db *postgresql.Client, policy Policy, userID string) (bool, error) {
	verified, err := db.SocialPlatformInfo.Query().Where(
		socialplatforminfo.UserSocialPlatformInfoEQ(userID),
		socialplatforminfo.PlatformEQ(PlatformQQ),
		socialplatforminfo.VerifiedEQ(true),
	).Exist(ctx)
	if err != nil || verified || !policy.EnabledFor(userID) {
		return verified, err
	}
	candidates, err := db.Connection.Query().Where(
		connection.UserIDEQ(userID),
		connection.AppEQ(AppBot),
		connection.RevokedAtIsNil(),
		connection.Or(
			connection.And(connection.PlatformEQ(PlatformQQ), connection.VerifiedEQ(true)),
			confirmedByBot(),
		),
	).All(ctx)
	if err != nil {
		return false, err
	}
	var mine []confirmation
	for _, c := range candidates {
		if c.Verified {
			return true, nil
		}
		mine = append(mine, confirmation{userID, Identity{c.Platform, c.PlatformUserID}, c.CreatedAt.UnixNano()})
	}
	grants, err := db.AuthorizeSocialPlatformInfo.Query().Where(
		authorizesocialplatforminfo.UserIDEQ(userID),
		authorizesocialplatforminfo.PlatformEQ(PlatformQQBot),
		authorizesocialplatforminfo.ConfirmationNotNil(),
	).All(ctx)
	if err != nil {
		return false, err
	}
	mine = append(mine, confirmations(grants)...)
	for _, c := range mine {
		first, err := firstConfirmed(ctx, db, c.identity)
		if err != nil {
			return false, err
		}
		if first == userID {
			return true, nil
		}
	}
	return false, nil
}

// confirmedByBot leaves out Discord and Telegram: a user of theirs has no QQ
// account to stand for.
func confirmedByBot() predicate.Connection {
	return connection.And(connection.PlatformEQ(PlatformQQBot), connection.SourceIn(SourceLinkCode, SourceMigrated))
}

type confirmation struct {
	userID   string
	identity Identity
	at       int64
}

func confirmations(grants []*postgresql.AuthorizeSocialPlatformInfo) []confirmation {
	var found []confirmation
	for _, g := range grants {
		if Confirmed(g) {
			found = append(found, confirmation{g.UserID, Identity{g.Platform, g.PlatformUserID}, g.Confirmation.ConfirmedAt.UnixNano()})
		}
	}
	return found
}

// firstConfirmed is the user whose connection or grant the bot user confirmed
// first.
func firstConfirmed(ctx context.Context, db *postgresql.Client, identity Identity) (string, error) {
	var all []confirmation
	connected, err := db.Connection.Query().Where(append(active(identity), confirmedByBot())...).
		Order(connection.ByCreatedAt(), connection.ByUserID()).Limit(1).All(ctx)
	if err != nil {
		return "", err
	}
	for _, c := range connected {
		all = append(all, confirmation{c.UserID, identity, c.CreatedAt.UnixNano()})
	}
	grants, err := db.AuthorizeSocialPlatformInfo.Query().Where(
		authorizesocialplatforminfo.PlatformEQ(identity.Platform),
		authorizesocialplatforminfo.PlatformUserIDEQ(identity.PlatformUserID),
		authorizesocialplatforminfo.ConfirmationNotNil(),
	).All(ctx)
	if err != nil {
		return "", err
	}
	all = append(all, confirmations(grants)...)
	if len(all) == 0 {
		return "", nil
	}
	return slices.MinFunc(all, func(a, b confirmation) int {
		return cmp.Or(cmp.Compare(a.at, b.at), cmp.Compare(a.userID, b.userID))
	}).userID, nil
}
