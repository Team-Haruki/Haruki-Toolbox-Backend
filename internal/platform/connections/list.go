package connections

import (
	"cmp"
	"context"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/authorizesocialplatforminfo"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/connection"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/gameaccountbinding"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/socialplatforminfo"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"

	"entgo.io/ent/dialect/sql"
)

const (
	StatusActive         = "active"
	StatusNeedsMigration = "needsMigration" // works, but the bot user has to confirm it
	StatusEnded          = "ended"          // the same after the date for it
	StatusInvalid        = "invalid"        // names nobody, so it never worked
)

// Item is one identity that a user has connected, with what it may do. Rows
// from before connections look the same.
type Item struct {
	ID                string
	Identity          Identity
	DisplayName       string
	Note              string
	Source            string
	Status            string
	AccountScope      string
	Accounts          []postgresql.GameAccountKey
	DataTypes         []string
	AllowListAccounts bool
	AbroadRender      bool // see Choice; always true for Discord and Telegram
	ConfirmedAt       *time.Time
	LastUsedAt        *time.Time
}

// Choice is what the user has chosen for the identity.
func (i Item) Choice() Choice {
	return Choice{AccountScope: i.AccountScope, Accounts: i.Accounts, DataTypes: i.DataTypes, AllowListAccounts: i.AllowListAccounts, Note: i.Note, AbroadRender: i.AbroadRender}
}

// The IDs name the table as well. Nobody else reads them.
func connectionID(id int) string { return "c" + strconv.Itoa(id) }
func grantID(id int) string      { return "g" + strconv.Itoa(id) }
func linkID(id int) string       { return "s" + strconv.Itoa(id) }

// IsGrantID reports whether id is that of a grant from before connections. The
// ID of a connection stays the same until it ends.
func IsGrantID(id string) bool { return strings.HasPrefix(id, "g") }

// stillOwnedBy loads the game accounts of a choice that belong to userID now.
func stillOwnedBy(userID string) func(*postgresql.ConnectionAccountQuery) {
	return func(q *postgresql.ConnectionAccountQuery) {
		q.WithGameAccountBinding(func(q *postgresql.GameAccountBindingQuery) {
			q.Where(gameaccountbinding.HasUserWith(user.IDEQ(userID)), gameaccountbinding.VerifiedEQ(true))
		})
	}
}

// connectionItem needs a row with its accounts from stillOwnedBy.
func connectionItem(row *postgresql.Connection) Item {
	item := Item{
		ID: connectionID(row.ID), Identity: Identity{row.Platform, row.PlatformUserID},
		DisplayName: row.DisplayName, Note: row.Note, Source: row.Source, Status: StatusActive,
		AccountScope: row.AccountScope, DataTypes: row.DataTypes, AllowListAccounts: row.AllowListAccounts,
		AbroadRender: row.AbroadConsentAt != nil, ConfirmedAt: &row.ConfirmedAt, LastUsedAt: row.LastUsedAt,
	}
	for _, account := range row.Edges.Accounts {
		if b := account.Edges.GameAccountBinding; b != nil {
			item.Accounts = append(item.Accounts, postgresql.GameAccountKey{Server: b.Server, GameUserID: b.GameUserID})
		}
	}
	return item
}

// latestFirst orders by the time of the confirmation, with those that nobody has
// confirmed at the end.
func latestFirst(a, b *time.Time) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return 1
	case b == nil:
		return -1
	default:
		return b.Compare(*a)
	}
}

// ForUser lists the identities of userID, the one that was confirmed last first.
func ForUser(ctx context.Context, db *postgresql.Client, policy Policy, userID string) ([]Item, error) {
	rows, err := db.Connection.Query().
		Where(connection.UserIDEQ(userID), connection.AppEQ(AppBot), connection.RevokedAtIsNil()).
		WithAccounts(stillOwnedBy(userID)).
		Order(connection.ByConfirmedAt(sql.OrderDesc()), connection.ByID(sql.OrderDesc())).All(ctx)
	if err != nil {
		return nil, err
	}
	items := make([]Item, 0, len(rows))
	at := map[Identity]int{}
	for _, row := range rows {
		item := connectionItem(row)
		at[item.Identity] = len(items)
		items = append(items, item)
	}
	connected := len(items)

	link, err := db.SocialPlatformInfo.Query().
		Where(socialplatforminfo.UserSocialPlatformInfoEQ(userID), socialplatforminfo.VerifiedEQ(true)).Only(ctx)
	if err != nil && !postgresql.IsNotFound(err) {
		return nil, err
	}
	if link != nil {
		identity := Identity{link.Platform, link.PlatformUserID}
		if _, ok := at[identity]; !ok {
			at[identity] = len(items)
			status := StatusActive
			if !countsAsOwn(link) {
				status = StatusInvalid
			}
			items = append(items, legacyItem(linkID(link.ID), identity, SourceQQMail, status, Everything(true, "")))
		}
	}
	grants := db.AuthorizeSocialPlatformInfo.Query().Where(authorizesocialplatforminfo.UserIDEQ(userID)).Order(authorizesocialplatforminfo.ByID())
	postgresql.BoundSocialGrants(grants)
	old, err := grants.All(ctx)
	if err != nil {
		return nil, err
	}
	// Several grants to one identity count as one.
	for _, grant := range old {
		identity := Identity{grant.Platform, grant.PlatformUserID}
		i, ok := at[identity]
		if !ok {
			i = len(items)
			at[identity] = i
			items = append(items, legacyItem(grantID(grant.ID), identity, SourceLegacy, policy.legacyStatus(identity), Everything(false, "")))
		}
		if i < connected {
			continue
		}
		items[i].AllowListAccounts = items[i].AllowListAccounts || grant.AllowFastVerification
		items[i].Note = cmp.Or(items[i].Note, grant.Comment)
		if Confirmed(grant) && items[i].Status != StatusInvalid {
			items[i].Status, items[i].DisplayName = StatusActive, grant.Confirmation.DisplayName
			items[i].ConfirmedAt = &grant.Confirmation.ConfirmedAt
		}
	}
	slices.SortStableFunc(items, func(a, b Item) int { return latestFirst(a.ConfirmedAt, b.ConfirmedAt) })
	return items, nil
}

func legacyItem(id string, identity Identity, source, status string, choice Choice) Item {
	return Item{ID: id, Identity: identity, Source: source, Status: status, AccountScope: choice.AccountScope,
		DataTypes: choice.DataTypes, AllowListAccounts: choice.AllowListAccounts, Note: choice.Note}
}

func (p Policy) legacyStatus(identity Identity) string {
	switch {
	case !identity.wellFormed():
		return StatusInvalid
	case !needsConfirmation(identity):
		return StatusActive
	case p.legacyEnded():
		return StatusEnded
	default:
		return StatusNeedsMigration
	}
}

func (p Policy) grantStatus(grant *postgresql.AuthorizeSocialPlatformInfo) string {
	status := p.legacyStatus(Identity{grant.Platform, grant.PlatformUserID})
	if status != StatusInvalid && Confirmed(grant) {
		return StatusActive
	}
	return status
}

var botUserID = regexp.MustCompile(`^[0-9a-f]{64}_[0-9]+$`)

func (i Identity) wellFormed() bool {
	switch i.Platform {
	case PlatformQQ:
		return ValidQQ(i.PlatformUserID)
	case PlatformQQBot:
		return botUserID.MatchString(i.PlatformUserID)
	default:
		return false
	}
}

// ValidQQ reports whether number can be a QQ number.
func ValidQQ(number string) bool { return isNumber(number, 5, 11) }

// ValidAppUserID reports whether id can be the ID of a user of Discord or
// Telegram. Both are numbers of at most 64 bits.
func ValidAppUserID(id string) bool { return isNumber(id, 1, 20) }

func isNumber(s string, shortest, longest int) bool {
	if len(s) < shortest || len(s) > longest || s[0] == '0' {
		return false
	}
	return !slices.ContainsFunc([]byte(s), func(c byte) bool { return c < '0' || c > '9' })
}

// Partner is a user whose data an identity can read.
type Partner struct {
	ID           string
	UserID       string
	Name         string
	AccountCount int
	Source       string
	NeedsConfirm bool
	confirmedAt  *time.Time
}

// ForIdentity lists the users of connections who let identity read their data,
// the latest first.
func ForIdentity(ctx context.Context, db *postgresql.Client, policy Policy, identity Identity) ([]Partner, error) {
	if policy.Off() {
		return nil, nil
	}
	withAccounts := func(q *postgresql.UserQuery) {
		q.WithGameAccountBindings(func(q *postgresql.GameAccountBindingQuery) { q.Where(gameaccountbinding.VerifiedEQ(true)) })
	}
	rows, err := db.Connection.Query().Where(active(identity)...).
		Order(connection.ByConfirmedAt(sql.OrderDesc()), connection.ByID(sql.OrderDesc())).
		Limit(2 * MaxPerIdentity).WithAccounts().WithUser(withAccounts).All(ctx)
	if err != nil {
		return nil, err
	}
	partners := make([]Partner, 0, len(rows))
	seen := map[string]int{}
	for _, row := range rows {
		owner := row.Edges.User
		if owner == nil || !policy.EnabledFor(owner.ID) {
			continue
		}
		count := 0
		for _, b := range owner.Edges.GameAccountBindings {
			if opensAccount(row, b) {
				count++
			}
		}
		seen[owner.ID] = -1
		partners = append(partners, Partner{ID: connectionID(row.ID), UserID: owner.ID, Name: owner.Name, AccountCount: count, Source: row.Source, confirmedAt: &row.ConfirmedAt})
	}
	grants, err := legacyGrants(db, true, identity).
		Order(authorizesocialplatforminfo.ByID(sql.OrderDesc())).Limit(2 * MaxPerIdentity).WithUser(withAccounts).All(ctx)
	if err != nil {
		return nil, err
	}
	for _, grant := range grants {
		owner := grant.Edges.User
		if owner == nil || !policy.EnabledFor(owner.ID) {
			continue
		}
		i, ok := seen[owner.ID]
		if !ok {
			i = len(partners)
			seen[owner.ID] = i
			partners = append(partners, Partner{ID: grantID(grant.ID), UserID: owner.ID, Name: owner.Name,
				AccountCount: len(owner.Edges.GameAccountBindings), Source: SourceLegacy, NeedsConfirm: needsConfirmation(identity)})
		}
		if i >= 0 && Confirmed(grant) {
			partners[i].NeedsConfirm, partners[i].confirmedAt = false, &grant.Confirmation.ConfirmedAt
		}
	}
	slices.SortStableFunc(partners, func(a, b Partner) int { return latestFirst(a.confirmedAt, b.confirmedAt) })
	return partners, nil
}

// OwnerOf finds the user behind an ID that ForIdentity gave to identity. It
// returns "" when that is no longer connected.
func OwnerOf(ctx context.Context, db *postgresql.Client, identity Identity, id string) (string, error) {
	if len(id) < 2 {
		return "", nil
	}
	number, err := strconv.Atoi(id[1:])
	if err != nil {
		return "", nil
	}
	var owner string
	switch id[0] {
	case 'c':
		owner, err = db.Connection.Query().Where(append(active(identity), connection.IDEQ(number))...).QueryUser().Select(user.FieldID).String(ctx)
	case 'g':
		owner, err = db.AuthorizeSocialPlatformInfo.Query().Where(
			authorizesocialplatforminfo.IDEQ(number),
			authorizesocialplatforminfo.PlatformEQ(identity.Platform),
			authorizesocialplatforminfo.PlatformUserIDEQ(identity.PlatformUserID),
		).QueryUser().Select(user.FieldID).String(ctx)
	}
	if postgresql.IsNotFound(err) {
		return "", nil
	}
	return owner, err
}

// VerifiedIdentity is the social account that userID has verified as their own,
// or the zero Identity. The link from before connections comes first: it is the
// one that the user sees and that the older endpoints change. After it comes the
// QQ number that was verified last.
func VerifiedIdentity(ctx context.Context, db *postgresql.Client, userID string) (Identity, error) {
	link, err := db.SocialPlatformInfo.Query().
		Where(socialplatforminfo.UserSocialPlatformInfoEQ(userID), socialplatforminfo.VerifiedEQ(true)).Only(ctx)
	if err == nil {
		return Identity{link.Platform, link.PlatformUserID}, nil
	}
	if !postgresql.IsNotFound(err) {
		return Identity{}, err
	}
	row, err := db.Connection.Query().
		Where(connection.UserIDEQ(userID), connection.AppEQ(AppBot), connection.VerifiedEQ(true), connection.RevokedAtIsNil()).
		Order(connection.ByConfirmedAt(sql.OrderDesc()), connection.ByID(sql.OrderDesc())).First(ctx)
	if postgresql.IsNotFound(err) {
		return Identity{}, nil
	}
	if err != nil {
		return Identity{}, err
	}
	return Identity{row.Platform, row.PlatformUserID}, nil
}
