package connections

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/runtimeconfig"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/pgtest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/connection"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/gameaccountbinding"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	_ "github.com/lib/pq"
	_ "github.com/mattn/go-sqlite3"
)

const (
	testPG = "HARUKI_TEST_CONNECTIONS_DSN"
	alice  = "alice"
	bob    = "bob"
	eve    = "eve" // banned
)

var (
	now    = time.Date(2027, 2, 1, 12, 0, 0, 0, time.UTC)
	qq     = Identity{PlatformQQ, "123456789"}
	bot    = Identity{PlatformQQBot, strings.Repeat("ab", 32) + "_102000001"}
	disc   = Identity{PlatformDiscord, "80351110224678912"}
	tele   = Identity{PlatformTelegram, "123456789"} // the same digits as qq
	allOn  = PolicyAt(runtimeconfig.Connections{Mode: runtimeconfig.ConnectionsOn}, now)
	allOff = PolicyAt(runtimeconfig.Connections{}, now)
	dbSeq  atomic.Int64
)

func linkCode() Subject {
	return Subject{Identity: bot, BotID: "7", DisplayName: "Bot", IdentityGroup: "qqbot:102000001", Source: SourceLinkCode}
}

func selected(ids ...string) Choice {
	c := Choice{AccountScope: ScopeSelected, DataTypes: []string{DataSuite}, AllowListAccounts: true}
	for _, id := range ids {
		c.Accounts = append(c.Accounts, postgresql.GameAccountKey{Server: "jp", GameUserID: id})
	}
	return c
}

// onEachDatabase runs test with SQLite, and with PostgreSQL if there is one.
func onEachDatabase(t *testing.T, test func(t *testing.T, w *world)) {
	t.Run("sqlite", func(t *testing.T) {
		db := enttest.Open(t, "sqlite3", fmt.Sprintf("file:connections-%d?mode=memory&cache=shared&_fk=1", dbSeq.Add(1)))
		t.Cleanup(func() { _ = db.Close() })
		test(t, newWorld(t, db))
	})
	t.Run("postgres", func(t *testing.T) { test(t, newWorld(t, openPostgres(t))) })
}

func openPostgres(t *testing.T) *postgresql.Client {
	t.Helper()
	conn, err := sql.Open("postgres", pgtest.Schema(t, testPG))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	db := enttest.NewClient(t, enttest.WithOptions(postgresql.Driver(entsql.OpenDB(dialect.Postgres, conn))))
	return db
}

// world has alice with the accounts 1001, 1002 and the unverified 1003, bob
// with 2001 and the banned eve with 3001.
type world struct {
	t  *testing.T
	db *postgresql.Client
}

func newWorld(t *testing.T, db *postgresql.Client) *world {
	w := &world{t, db}
	for _, id := range []string{alice, bob, eve} {
		w.user(id)
	}
	db.User.UpdateOneID(eve).SetBanned(true).ExecX(t.Context())
	w.account(alice, "1001", true)
	w.account(alice, "1002", true)
	w.account(alice, "1003", false)
	w.account(bob, "2001", true)
	w.account(eve, "3001", true)
	return w
}

func (w *world) user(id string) {
	w.db.User.Create().SetID(id).SetName(id).SetEmail(id + "@example.com").ExecX(w.t.Context())
}

func (w *world) account(owner, id string, verified bool) {
	w.db.GameAccountBinding.Create().SetServer("jp").SetGameUserID(id).SetVerified(verified).SetUserID(owner).ExecX(w.t.Context())
}

func (w *world) link(owner string, identity Identity) {
	w.db.SocialPlatformInfo.Create().SetPlatform(identity.Platform).SetPlatformUserID(identity.PlatformUserID).
		SetVerified(true).SetUserSocialPlatformInfo(owner).ExecX(w.t.Context())
}

func (w *world) grant(owner string, slot int, identity Identity, list bool) *postgresql.AuthorizeSocialPlatformInfo {
	return w.db.AuthorizeSocialPlatformInfo.Create().SetUserID(owner).SetPlatform(identity.Platform).SetPlatformUserID(identity.PlatformUserID).
		SetPlatformID(slot).SetAllowFastVerification(list).SaveX(w.t.Context())
}

func (w *world) connect(owner string, subject Subject, choice Choice) Result {
	w.t.Helper()
	result, err := Connect(w.t.Context(), w.db, allOn, owner, subject, choice)
	if err != nil {
		w.t.Fatal(err)
	}
	return result
}

func (w *world) read(policy Policy, identity Identity, account string, kind utils.UploadDataType) Access {
	w.t.Helper()
	binding := w.db.GameAccountBinding.Query().Where(gameaccountbinding.GameUserIDEQ(account)).
		WithUser(func(q *postgresql.UserQuery) { q.WithSocialPlatformInfo() }).OnlyX(w.t.Context())
	access, err := Read(w.t.Context(), w.db, policy, binding, identity, kind)
	if err != nil {
		w.t.Fatal(err)
	}
	return access
}

func (w *world) wantRead(what string, policy Policy, identity Identity, account string, kind utils.UploadDataType, code string) {
	w.t.Helper()
	if got := w.read(policy, identity, account, kind); got.Allowed != (code == "") || got.Code != code {
		w.t.Errorf("%s: %+v, want the code %q", what, got, code)
	}
}

func (w *world) features(owner string) bool {
	w.t.Helper()
	got, err := QQFeatures(w.t.Context(), w.db, allOn, owner)
	if err != nil {
		w.t.Fatal(err)
	}
	return got
}

func (w *world) legacyRows(owner string) (links, grants int) {
	u := w.db.User.Query().Where(user.IDEQ(owner)).WithSocialPlatformInfo().WithAuthorizedSocialPlatforms().OnlyX(w.t.Context())
	if u.Edges.SocialPlatformInfo != nil {
		links = 1
	}
	return links, len(u.Edges.AuthorizedSocialPlatforms)
}

const (
	suite    = utils.UploadDataTypeSuite
	mysekai  = utils.UploadDataTypeMysekai
	birthday = utils.UploadDataTypeMysekaiBirthdayParty
)

func TestConnectionAloneDecidesWhatIsRead(t *testing.T) {
	onEachDatabase(t, func(t *testing.T, w *world) {
		w.link(alice, qq)
		w.grant(alice, 1, bot, true)
		w.connect(alice, linkCode(), selected("1001"))
		// An earlier version adds the grant again; the connection still decides.
		w.grant(alice, 2, bot, true)

		w.wantRead("chosen", allOn, bot, "1001", suite, "")
		w.wantRead("other account", allOn, bot, "1002", suite, CodeAccountNotSelected)
		w.wantRead("other data", allOn, bot, "1001", mysekai, CodeDataNotSelected)
		w.wantRead("birthday is MySekai", allOn, bot, "1001", birthday, CodeDataNotSelected)
		w.wantRead("unknown data", allOn, bot, "1001", "new-kind", CodeDataNotSelected)
		w.wantRead("other user", allOn, bot, "2001", suite, CodeConnectionRequired)
		w.wantRead("own QQ", allOn, qq, "1002", mysekai, "")
		w.wantRead("other bot user", allOn, Identity{PlatformQQBot, "x"}, "1001", suite, CodeConnectionRequired)
	})
}

func TestUnknownScopeOpensNothing(t *testing.T) {
	onEachDatabase(t, func(t *testing.T, w *world) {
		w.connect(alice, linkCode(), Everything(true, ""))
		w.db.Connection.Update().SetAccountScope("some").ExecX(t.Context())
		w.wantRead("unknown scope", allOn, bot, "1001", suite, CodeAccountNotSelected)
		if got, err := List(t.Context(), w.db, allOn, bot); err != nil || len(got) != 0 {
			t.Errorf("listed %v %v", got, err)
		}
	})
}

// As long as a user does not use connections, everything is as before.
func TestSwitchedOffIsAsBefore(t *testing.T) {
	onEachDatabase(t, func(t *testing.T, w *world) {
		friend := Identity{PlatformQQ, "55555"}
		w.link(alice, qq)
		w.grant(alice, 1, friend, false)
		w.grant(bob, 1, friend, true) // bob has no QQ of his own
		w.connect(alice, linkCode(), Everything(true, ""))
		trial := PolicyAt(runtimeconfig.Connections{Mode: runtimeconfig.ConnectionsTrial, TrialUserIDs: []string{bob}}, now)
		unknown := PolicyAt(runtimeconfig.Connections{Mode: "ON"}, now)
		for name, policy := range map[string]Policy{"off": allOff, "trial of others": trial, "unknown mode": unknown} {
			w.wantRead(name+" own QQ", policy, qq, "1002", mysekai, "")
			w.wantRead(name+" grant", policy, friend, "1001", suite, "")
			for _, identity := range []Identity{bot, {PlatformQQ, "99999"}} {
				if got := w.read(policy, identity, "1001", suite); got != (Access{}) {
					t.Errorf("%s: %+v, want a refusal without a code", name, got)
				}
			}
		}
		if got := w.read(allOff, friend, "2001", suite); got.Allowed {
			t.Error("a grant of somebody without a verified QQ counted")
		}
		w.wantRead("the same in the trial", trial, friend, "2001", suite, "")
	})
}

func TestGrantsToBotUsersHaveToBeConfirmed(t *testing.T) {
	onEachDatabase(t, func(t *testing.T, w *world) {
		end := now.Add(time.Hour)
		settings := runtimeconfig.Connections{Mode: runtimeconfig.ConnectionsOn, LegacyGrantsEndAt: &end}
		before, after := PolicyAt(settings, now), PolicyAt(settings, end)
		row := w.grant(alice, 1, bot, true)
		w.grant(alice, 2, bot, false)
		w.grant(bob, 1, bot, false)
		w.grant(bob, 2, Identity{PlatformQQ, "55555"}, false)

		if got := w.read(before, bot, "1001", suite); !got.Allowed || !got.NeedsConfirm {
			t.Errorf("before the date: %+v", got)
		}
		w.wantRead("after the date", after, bot, "1001", suite, CodeGrantNeedsConfirm)
		w.wantRead("a QQ number after the date", after, Identity{PlatformQQ, "55555"}, "2001", suite, "")

		subject := linkCode()
		for i, want := range [][2]int{{2, 2}, {0, 2}} {
			confirmed, total, err := ConfirmGrants(t.Context(), w.db, before, subject, now.Add(time.Duration(i)*time.Minute))
			if err != nil || confirmed != want[0] || total != want[1] {
				t.Fatalf("confirmation %d: %d %d %v, want %v", i, confirmed, total, err, want)
			}
		}
		if got := w.read(after, bot, "1001", suite); !got.Allowed || got.NeedsConfirm {
			t.Errorf("confirmed: %+v", got)
		}
		// Changing the text of a grant leaves its confirmation behind.
		other := Identity{PlatformQQBot, strings.Repeat("cd", 32) + "_102000001"}
		w.db.AuthorizeSocialPlatformInfo.UpdateOne(row).SetPlatformUserID(other.PlatformUserID).ExecX(t.Context())
		w.wantRead("another identity in a confirmed grant", after, other, "1001", suite, CodeGrantNeedsConfirm)
	})
}

func TestConnectReplacesWhatWasBefore(t *testing.T) {
	onEachDatabase(t, func(t *testing.T, w *world) {
		ctx := t.Context()
		w.link(alice, qq)
		w.grant(alice, 1, qq, false)
		w.grant(alice, 2, qq, true)
		w.grant(alice, 3, bot, false)
		result, err := Change(ctx, w.db, allOn, alice, qq, selected("1001"))
		if err != nil {
			t.Fatal(err)
		}
		if result.Widened || result.Item.Source != SourceQQMail {
			t.Errorf("a narrower choice for the own QQ: %+v", result)
		}
		if links, grants := w.legacyRows(alice); links != 0 || grants != 1 {
			t.Errorf("%d links and %d grants are left, want the grant to the bot user", links, grants)
		}
		w.wantRead("no longer everything", allOn, qq, "1002", suite, CodeAccountNotSelected)
		if got := w.read(allOff, qq, "1001", suite); got.Allowed {
			t.Error("an earlier version would still open everything")
		}
		if ended, err := Revoke(ctx, w.db, alice, qq, RevokedByUser, now); err != nil || !ended {
			t.Fatalf("revoke: %v %v", ended, err)
		}
		w.wantRead("revoked", allOn, qq, "1001", suite, CodeConnectionRequired)
		if ended, _ := Revoke(ctx, w.db, alice, qq, RevokedByUser, now); ended {
			t.Error("revoked twice")
		}
		if row := w.db.Connection.Query().OnlyX(ctx); row.RevokedAt == nil || row.RevokedReason != RevokedByUser {
			t.Errorf("the ended connection is not kept: %+v", row)
		}
		if _, err := Change(ctx, w.db, allOn, alice, qq, selected("1001")); !errors.Is(err, ErrNotFound) {
			t.Errorf("changing an ended connection: %v", err)
		}
		if _, err := Change(ctx, w.db, allOn, alice, bot, selected("1001")); !errors.Is(err, ErrNotFound) {
			t.Errorf("a grant that the bot user has not confirmed was brought over: %v", err)
		}
		if _, grants := w.legacyRows(alice); grants != 1 {
			t.Error("the refused change removed the grant")
		}
	})
}

func TestProofIsKept(t *testing.T) {
	onEachDatabase(t, func(t *testing.T, w *world) {
		typed, proven := Subject{Identity: qq, Source: SourceQQInput}, Subject{Identity: qq, Source: SourceQQMail}
		first := w.connect(alice, typed, selected("1001"))
		if !first.Widened || first.Item.Source != SourceQQInput || w.features(alice) {
			t.Errorf("a typed number proves nothing: %+v", first.Item)
		}
		second := w.connect(alice, proven, selected("1001"))
		if second.Widened || second.Item.ID != first.Item.ID || !w.features(alice) {
			t.Errorf("verified: %+v", second)
		}
		third := w.connect(alice, typed, Everything(true, ""))
		if !third.Widened || third.Item.Source != SourceQQMail {
			t.Errorf("typing the number again: %+v", third)
		}
		if _, err := Connect(t.Context(), w.db, allOn, bob, proven, selected("2001")); !errors.Is(err, ErrVerifiedByOther) {
			t.Errorf("a second user verified the number: %v", err)
		}
		if got := w.connect(bob, typed, selected("2001")); got.Item.Source != SourceQQInput || w.features(bob) {
			t.Errorf("another user may type it: %+v", got.Item)
		}
	})
}

func TestVerifiedLinkOfAnotherUserCounts(t *testing.T) {
	onEachDatabase(t, func(t *testing.T, w *world) {
		w.link(bob, qq)
		if _, err := Connect(t.Context(), w.db, allOn, alice, Subject{Identity: qq, Source: SourceQQMail}, Everything(true, "")); !errors.Is(err, ErrVerifiedByOther) {
			t.Errorf("got %v", err)
		}
		if got := w.connect(bob, Subject{Identity: qq, Source: SourceQQInput}, Everything(false, "")); got.Item.Source != SourceQQMail {
			t.Errorf("the owner's verified number became %q", got.Item.Source)
		}
	})
}

func TestOnlyOwnVerifiedAccountsCanBeChosen(t *testing.T) {
	onEachDatabase(t, func(t *testing.T, w *world) {
		for name, choice := range map[string]Choice{"of another user": selected("1001", "2001"), "unverified": selected("1003"), "unknown": selected("9")} {
			if _, err := Connect(t.Context(), w.db, allOn, alice, linkCode(), choice); !errors.Is(err, ErrAccountNotOwned) {
				t.Errorf("%s: %v", name, err)
			}
		}
		invalid := map[string]Choice{
			"no data": {AccountScope: ScopeAll}, "unknown data": {AccountScope: ScopeAll, DataTypes: []string{"x"}},
			"twice":         {AccountScope: ScopeAll, DataTypes: []string{DataSuite, DataSuite}},
			"no scope":      {DataTypes: []string{DataSuite}},
			"all and some":  {AccountScope: ScopeAll, Accounts: selected("1001").Accounts, DataTypes: []string{DataSuite}},
			"too long note": Everything(true, strings.Repeat("x", 1025)),
		}
		for name, choice := range invalid {
			if _, err := Connect(t.Context(), w.db, allOn, alice, linkCode(), choice); !errors.Is(err, ErrInvalidChoice) {
				t.Errorf("%s: %v", name, err)
			}
		}
		if n := w.db.Connection.Query().CountX(t.Context()); n != 0 {
			t.Errorf("%d connections were stored", n)
		}
	})
}

func TestWhatWidensAConnection(t *testing.T) {
	onEachDatabase(t, func(t *testing.T, w *world) {
		both := selected("1001", "1002")
		silent := both
		silent.AllowListAccounts = false
		more := silent
		more.DataTypes = []string{DataMySekai, DataSuite}
		for i, step := range []struct {
			choice  Choice
			widened bool
		}{
			{selected("1001"), true}, {selected("1001"), false}, {both, true}, {selected("1002"), false}, {both, true},
			{silent, false}, {more, true}, {both, true}, {Everything(true, "note"), true}, {both, false}, {both, false},
		} {
			if got := w.connect(alice, linkCode(), step.choice); got.Widened != step.widened {
				t.Errorf("step %d: widened = %v", i, got.Widened)
			}
		}
		items, err := ForUser(t.Context(), w.db, allOn, alice)
		if err != nil || len(items) != 1 || len(items[0].Accounts) != 2 {
			t.Errorf("%+v %v", items, err)
		}
	})
}

func TestLimits(t *testing.T) {
	onEachDatabase(t, func(t *testing.T, w *world) {
		ctx := t.Context()
		for i := range MaxPerUser {
			w.connect(alice, Subject{Identity: Identity{PlatformQQ, fmt.Sprint(20000 + i)}, Source: SourceQQInput}, Everything(false, ""))
		}
		if _, err := Connect(ctx, w.db, allOn, alice, linkCode(), Everything(true, "")); !errors.Is(err, ErrTooMany) {
			t.Errorf("one more for the user: %v", err)
		}
		w.connect(alice, Subject{Identity: Identity{PlatformQQ, "20000"}, Source: SourceQQInput}, Everything(true, "")) // no new one
		for i := range MaxPerIdentity {
			id := fmt.Sprintf("u%03d", i)
			w.user(id)
			w.connect(id, linkCode(), Everything(true, ""))
		}
		if err := RoomFor(ctx, w.db, bot); !errors.Is(err, ErrTooMany) {
			t.Errorf("room for the identity: %v", err)
		}
		if _, err := Connect(ctx, w.db, allOn, bob, linkCode(), Everything(true, "")); !errors.Is(err, ErrTooMany) {
			t.Errorf("one more for the identity: %v", err)
		}
		w.connect("u000", linkCode(), selected()) // no new one
	})
}

func TestListPutsProvenAccountsFirst(t *testing.T) {
	onEachDatabase(t, func(t *testing.T, w *world) {
		ctx := t.Context()
		w.user("carol")
		w.account("carol", "4001", true)
		w.link(alice, qq)
		w.grant("carol", 1, qq, true)
		w.connect(bob, Subject{Identity: qq, Source: SourceQQInput}, Everything(true, ""))
		w.connect(eve, Subject{Identity: qq, Source: SourceQQInput}, Everything(true, ""))
		want := func(what string, policy Policy, expected string) {
			t.Helper()
			got, err := List(ctx, w.db, policy, qq)
			var text []string
			for _, a := range got {
				text = append(text, a.GameUserID+" "+a.Source)
			}
			if s := strings.Join(text, ", "); err != nil || s != expected {
				t.Errorf("%s: %s (%v), want %s", what, s, err, expected)
			}
		}
		want("on", allOn, "1001 qq_mail, 1002 qq_mail, 2001 qq_input, 4001 legacy")
		want("off", allOff, "1001 qq_mail, 1002 qq_mail")
		w.connect(bob, Subject{Identity: qq, Source: SourceQQInput}, Everything(false, ""))
		w.connect("carol", Subject{Identity: qq, Source: SourceQQInput}, Everything(false, ""))
		want("not allowed to list", allOn, "1001 qq_mail, 1002 qq_mail")
		if _, err := Change(ctx, w.db, allOn, alice, qq, selected("1002")); err != nil {
			t.Fatal(err)
		}
		want("chosen accounts", allOn, "1002 qq_mail")

		w.link(eve, Identity{PlatformQQ, "77777"})
		if _, err := List(ctx, w.db, allOff, Identity{PlatformQQ, "77777"}); !errors.Is(err, ErrOwnerBanned) {
			t.Errorf("the QQ of a banned user: %v", err)
		}
		w.connect(eve, linkCode(), Everything(true, ""))
		if _, err := List(ctx, w.db, allOn, bot); !errors.Is(err, ErrOwnerBanned) {
			t.Errorf("only banned users: %v", err)
		}
		w.connect(bob, linkCode(), Everything(true, ""))
		if got, err := List(ctx, w.db, allOn, bot); err != nil || len(got) != 1 {
			t.Errorf("a banned user among others: %v %v", got, err)
		}
	})
}

// One bot user opens the QQ features for one user, whoever it confirmed first,
// however often either connects again.
func TestBotUserOpensFeaturesForOneUser(t *testing.T) {
	onEachDatabase(t, func(t *testing.T, w *world) {
		ctx := t.Context()
		w.grant(alice, 1, bot, false)
		if w.features(alice) {
			t.Error("a grant that nobody confirmed counts")
		}
		if _, _, err := ConfirmGrants(ctx, w.db, allOn, linkCode(), now.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		w.connect(bob, linkCode(), Everything(true, ""))
		check := func(when string, aliceHas, bobHas bool) {
			t.Helper()
			if a, b := w.features(alice), w.features(bob); a != aliceHas || b != bobHas {
				t.Errorf("%s: alice %v, bob %v", when, a, b)
			}
		}
		check("grant confirmed first", true, false)
		w.connect(alice, linkCode(), Everything(true, "")) // replaces the grant
		check("connected again", true, false)
		if off, err := QQFeatures(ctx, w.db, allOff, alice); err != nil || off {
			t.Errorf("switched off: %v %v", off, err)
		}
		if _, err := Revoke(ctx, w.db, alice, bot, RevokedByIdentity, now); err != nil {
			t.Fatal(err)
		}
		check("the first has gone", false, true)
	})
}

// Anybody can look up the ID of a user of Discord or Telegram, and the Toolbox had
// no bot there before connections. So a row from before opens nothing to them,
// whether connections are in use or not.
func TestOnlyAConnectionOpensDiscordAndTelegram(t *testing.T) {
	for _, identity := range []Identity{disc, tele} {
		onEachDatabase(t, func(t *testing.T, w *world) {
			ctx := t.Context()
			w.link(alice, identity)
			w.grant(bob, 1, identity, true)
			w.link(bob, qq) // makes the grants of bob count while connections are off
			listed := func(policy Policy) int {
				t.Helper()
				accounts, err := List(ctx, w.db, policy, identity)
				if err != nil {
					t.Fatal(err)
				}
				return len(accounts)
			}
			for _, account := range []string{"1001", "2001"} {
				if got := w.read(allOff, identity, account, suite); got.Allowed || got.Code != "" {
					t.Errorf("switched off, %s: %+v", account, got)
				}
				w.wantRead("a row from before, "+account, allOn, identity, account, suite, CodeConnectionRequired)
			}
			if off, on := listed(allOff), listed(allOn); off != 0 || on != 0 {
				t.Errorf("rows from before list %d and %d accounts", off, on)
			}
			if partners, err := ForIdentity(ctx, w.db, allOn, identity); err != nil || len(partners) != 0 {
				t.Errorf("rows from before are shown as connections: %+v %v", partners, err)
			}
			for _, user := range []string{alice, bob} {
				items, err := ForUser(ctx, w.db, allOn, user)
				if err != nil {
					t.Fatal(err)
				}
				for _, item := range items {
					if item.Identity == identity && item.Status != StatusInvalid {
						t.Errorf("the row of %s is shown as %s", user, item.Status)
					}
				}
			}

			subject := Subject{Identity: identity, BotID: "8", DisplayName: "Bot", IdentityGroup: identity.Platform + ":1", Source: SourceLinkCode, AbroadConsentAt: now}
			if got := w.connect(alice, subject, selected("1001")); got.Item.Source != SourceLinkCode || !got.Widened {
				t.Errorf("connected: %+v", got)
			}
			w.wantRead("connected", allOn, identity, "1001", suite, "")
			w.wantRead("another account", allOn, identity, "1002", suite, CodeAccountNotSelected)
			w.wantRead("other data", allOn, identity, "1001", mysekai, CodeDataNotSelected)
			if n := listed(allOn); n != 1 {
				t.Errorf("a connection lists %d accounts", n)
			}
			if links, _ := w.legacyRows(alice); links != 0 {
				t.Error("connecting left the link from before")
			}
			if w.features(alice) {
				t.Error("it counts as a QQ account")
			}
		})
	}
}

// A user of Telegram and a QQ number can have the same digits.
func TestTheSameDigitsAreTwoIdentities(t *testing.T) {
	onEachDatabase(t, func(t *testing.T, w *world) {
		w.connect(alice, Subject{Identity: tele, BotID: "8", IdentityGroup: "telegram:1", Source: SourceLinkCode, AbroadConsentAt: now}, Everything(true, ""))
		w.connect(bob, Subject{Identity: qq, Source: SourceQQInput}, Everything(true, ""))
		w.wantRead("the QQ number", allOn, qq, "1001", suite, CodeConnectionRequired)
		w.wantRead("the user of Telegram", allOn, tele, "2001", suite, CodeConnectionRequired)
	})
}

// The data passes platforms and servers outside China, and the user has to agree
// to that. What is stored says when they did.
func TestDiscordAndTelegramNeedConsent(t *testing.T) {
	onEachDatabase(t, func(t *testing.T, w *world) {
		ctx := t.Context()
		subject := Subject{Identity: disc, BotID: "8", IdentityGroup: "discord:1", Source: SourceLinkCode}
		if _, err := Connect(ctx, w.db, allOn, alice, subject, Everything(true, "")); err != ErrConsentRequired {
			t.Fatalf("without consent: %v", err)
		}
		stored := func() *time.Time { return w.db.Connection.Query().OnlyX(ctx).AbroadConsentAt }
		subject.AbroadConsentAt = now.Add(-time.Hour)
		w.connect(alice, subject, Everything(true, ""))
		if at := stored(); at == nil || !at.Equal(now.Add(-time.Hour)) {
			t.Errorf("stored: %v", at)
		}
		if _, err := Change(ctx, w.db, allOn, alice, disc, selected("1001")); err != nil {
			t.Fatalf("a change asks again: %v", err)
		}
		if at := stored(); at == nil || !at.Equal(now.Add(-time.Hour)) {
			t.Errorf("after a change: %v", at)
		}
		subject.AbroadConsentAt = now
		w.connect(alice, subject, Everything(true, ""))
		if at := stored(); at == nil || !at.Equal(now) {
			t.Errorf("connected again: %v", at)
		}
		if _, err := Revoke(ctx, w.db, alice, disc, RevokedByUser, now); err != nil {
			t.Fatal(err)
		}
		own := linkCode()
		own.AbroadConsentAt = now
		w.connect(bob, own, Everything(true, ""))
		if row := w.db.Connection.Query().Where(connection.UserIDEQ(bob)).OnlyX(ctx); row.AbroadConsentAt != nil {
			t.Error("a consent that QQ does not need was stored")
		}
	})
}

func TestIDsOfAppUsers(t *testing.T) {
	for id, valid := range map[string]bool{"1": true, "18446744073709551615": true, "": false, "0": false, "012": false, "-100123": false, " 12": false, "12a": false, "１２": false, "184467440737095516150": false} {
		if ValidAppUserID(id) != valid {
			t.Errorf("%q: %v", id, !valid)
		}
	}
}

func TestOneRecordOfUseADay(t *testing.T) {
	onEachDatabase(t, func(t *testing.T, w *world) {
		ctx := t.Context()
		w.connect(alice, linkCode(), Everything(true, ""))
		used := func(at time.Time) time.Time {
			policy := PolicyAt(runtimeconfig.Connections{Mode: runtimeconfig.ConnectionsOn}, at)
			if err := RecordUse(ctx, w.db, w.read(policy, bot, "1001", suite), at); err != nil {
				t.Fatal(err)
			}
			return *w.db.Connection.Query().OnlyX(ctx).LastUsedAt
		}
		for _, step := range []struct{ at, want time.Duration }{{0, 0}, {time.Hour, 0}, {25 * time.Hour, 25 * time.Hour}} {
			if got := used(now.Add(step.at)); !got.Equal(now.Add(step.want)) {
				t.Errorf("after %s: %s", step.at, got)
			}
		}
	})
}

func TestIdentitySeesAndEndsItsConnections(t *testing.T) {
	onEachDatabase(t, func(t *testing.T, w *world) {
		ctx := t.Context()
		w.connect(alice, linkCode(), selected("1001"))
		w.grant(bob, 1, bot, false)
		w.grant(bob, 2, bot, false)
		partners, err := ForIdentity(ctx, w.db, allOn, bot)
		if err != nil || len(partners) != 2 || partners[0].UserID != alice || partners[0].AccountCount != 1 || partners[0].NeedsConfirm ||
			partners[1].UserID != bob || !partners[1].NeedsConfirm || partners[1].Source != SourceLegacy {
			t.Fatalf("%+v %v", partners, err)
		}
		if got, err := ForIdentity(ctx, w.db, allOff, bot); err != nil || len(got) != 0 {
			t.Errorf("switched off: %v %v", got, err)
		}
		for _, p := range partners {
			if owner, err := OwnerOf(ctx, w.db, qq, p.ID); err != nil || owner != "" {
				t.Errorf("another identity found %q %v", owner, err)
			}
			owner, err := OwnerOf(ctx, w.db, bot, p.ID)
			if err != nil || owner != p.UserID {
				t.Fatalf("owner of %s: %q %v", p.ID, owner, err)
			}
			if _, err := Revoke(ctx, w.db, owner, bot, RevokedByIdentity, now); err != nil {
				t.Fatal(err)
			}
			if owner, _ := OwnerOf(ctx, w.db, bot, p.ID); owner != "" {
				t.Error("still connected")
			}
		}
		for _, id := range []string{"", "c", "x1", "c-1", "cc", "c99999999999999999999"} {
			if owner, err := OwnerOf(ctx, w.db, bot, id); err != nil || owner != "" {
				t.Errorf("%q: %q %v", id, owner, err)
			}
		}
		if _, grants := w.legacyRows(bob); grants != 0 {
			t.Errorf("%d grants of bob are left", grants)
		}
	})
}

func TestForUserShowsWhatWasBefore(t *testing.T) {
	onEachDatabase(t, func(t *testing.T, w *world) {
		end := now.Add(-time.Hour)
		w.link(alice, qq)
		w.grant(alice, 1, qq, false)
		w.grant(alice, 2, bot, false)
		w.grant(alice, 3, bot, true)
		w.grant(alice, 4, Identity{PlatformQQ, "someone@example.com"}, false)
		w.grant(alice, 5, Identity{PlatformQQ, "55555"}, true)
		show := func(policy Policy) string {
			items, err := ForUser(t.Context(), w.db, policy, alice)
			if err != nil {
				t.Fatal(err)
			}
			var text []string
			for _, i := range items {
				text = append(text, fmt.Sprintf("%s %s %s %v", i.Identity.PlatformUserID[:5], i.Source, i.Status, i.AllowListAccounts))
			}
			return strings.Join(text, "; ")
		}
		if got := show(allOn); got != "12345 qq_mail active true; ababa legacy needsMigration true; someo legacy invalid false; 55555 legacy active true" {
			t.Error(got)
		}
		ended := PolicyAt(runtimeconfig.Connections{Mode: runtimeconfig.ConnectionsOn, LegacyGrantsEndAt: &end}, now)
		if got := show(ended); !strings.Contains(got, "ababa legacy ended") {
			t.Error(got)
		}
		if _, _, err := ConfirmGrants(t.Context(), w.db, ended, linkCode(), now); err != nil {
			t.Fatal(err)
		}
		if got := show(ended); !strings.Contains(got, "ababa legacy active") {
			t.Error(got)
		}
		result, err := Change(t.Context(), w.db, allOn, alice, bot, selected("1001"))
		if err != nil || result.Item.Source != SourceMigrated {
			t.Errorf("%+v %v", result.Item, err)
		}
		if row := w.db.Connection.Query().OnlyX(t.Context()); row.IdentityGroup != "qqbot:102000001" || row.BotID != "7" {
			t.Errorf("what the bot has said is lost: %+v", row)
		}
	})
}

func TestRevokeAllLeavesNothing(t *testing.T) {
	onEachDatabase(t, func(t *testing.T, w *world) {
		w.link(alice, qq)
		w.grant(alice, 1, Identity{PlatformQQ, "55555"}, true)
		w.connect(alice, linkCode(), Everything(true, ""))
		w.connect(bob, linkCode(), Everything(true, ""))
		ended, err := RevokeAll(t.Context(), w.db, alice, RevokedByAdmin, now)
		if err != nil || ended != (Revoked{Connections: 1, Links: 1, Grants: 1}) {
			t.Fatalf("%+v %v", ended, err)
		}
		if n := w.db.Connection.Query().Where(connection.RevokedAtIsNil()).CountX(t.Context()); n != 1 {
			t.Errorf("%d active connections, want the one of bob", n)
		}
	})
}

// Two users who prove the same QQ number at the same moment, one on the page
// from before connections: the lock lets only one of them have it.
func TestOneQQNumberProvesOneUserAtATime(t *testing.T) {
	db := openPostgres(t)
	w := newWorld(t, db)
	for round := range 10 {
		identity := Identity{PlatformQQ, fmt.Sprint(30000 + round)}
		var won atomic.Int32
		var wg sync.WaitGroup
		for _, owner := range []string{alice, bob} {
			wg.Go(func() {
				release, err := db.LockIdentityAndUserMutations(t.Context(), identity.Platform, identity.PlatformUserID, owner)
				if err != nil {
					t.Error(err)
					return
				}
				defer release()
				if owner == bob {
					taken, err := VerifiedByOther(t.Context(), db, owner, identity)
					if err != nil {
						t.Error(err)
					} else if !taken {
						db.SocialPlatformInfo.Delete().ExecX(t.Context())
						w.link(owner, identity)
						won.Add(1)
					}
					return
				}
				_, err = Connect(t.Context(), db, allOn, owner, Subject{Identity: identity, Source: SourceQQMail}, Everything(true, ""))
				if err == nil {
					won.Add(1)
				} else if !errors.Is(err, ErrVerifiedByOther) {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if won.Load() != 1 {
			t.Fatalf("round %d: %d users have verified the number", round, won.Load())
		}
	}
}

// Without settings nobody can say who uses connections. An outage after the
// first ones must not stop what works without connections.
func TestLoadPolicyNeedsSettingsOnce(t *testing.T) {
	broken := errors.New("down")
	on := runtimeconfig.Snapshot{Connections: runtimeconfig.Connections{Mode: runtimeconfig.ConnectionsOn}}
	if _, err := LoadPolicy(t.Context(), settingsSource{on, errors.Join(runtimeconfig.ErrNeverLoaded, broken)}); !errors.Is(err, broken) {
		t.Errorf("never loaded: %v", err)
	}
	for _, err := range []error{nil, broken, context.DeadlineExceeded, runtimeconfig.ErrRefreshBusy} {
		if policy, got := LoadPolicy(t.Context(), settingsSource{on, err}); got != nil || !policy.EnabledFor(alice) {
			t.Errorf("%v: %v %v", err, policy, got)
		}
	}
}

type settingsSource struct {
	snapshot runtimeconfig.Snapshot
	err      error
}

func (s settingsSource) CurrentRuntimeConfig(context.Context) (runtimeconfig.Snapshot, error) {
	return s.snapshot, s.err
}

// Every start with migrations compares the tables. What it finds different it
// builds again, and a unique index guards nothing in the meantime.
func TestSecondMigrationPlansNothing(t *testing.T) {
	db := openPostgres(t)
	var planned strings.Builder
	if err := db.Schema.WriteTo(t.Context(), &planned); err != nil || strings.Contains(planned.String(), " ") {
		t.Errorf("%v, planned again:\n%s", err, &planned)
	}
}

func TestOnlyVerifiedNumbersAreUnique(t *testing.T) {
	onEachDatabase(t, func(t *testing.T, w *world) {
		add := func(owner, source string, verified bool) error {
			return w.db.Connection.Create().SetUserID(owner).SetApp(AppBot).SetPlatform(qq.Platform).SetPlatformUserID(qq.PlatformUserID).
				SetAccountScope(ScopeAll).SetDataTypes([]string{DataSuite}).SetSource(source).SetVerified(verified).Exec(t.Context())
		}
		w.connect(alice, Subject{Identity: qq, Source: SourceQQInput}, selected("1001"))
		w.connect(alice, Subject{Identity: qq, Source: SourceQQMail}, selected("1001"))
		if err := add(eve, SourceQQInput, false); err != nil {
			t.Errorf("a typed number: %v", err)
		}
		if err := add(bob, SourceQQMail, true); !postgresql.IsConstraintError(err) {
			t.Errorf("a second user with the verified number: %v", err)
		}
	})
}

// The link from before connections is what the user sees as theirs, so it is the
// one that the older endpoints end.
func TestVerifiedIdentityIsTheOneShown(t *testing.T) {
	onEachDatabase(t, func(t *testing.T, w *world) {
		ctx := t.Context()
		older, newer := Identity{PlatformQQ, "20001"}, Identity{PlatformQQ, "20002"}
		w.link(alice, qq)
		for i, identity := range []Identity{older, newer} {
			policy := PolicyAt(runtimeconfig.Connections{Mode: runtimeconfig.ConnectionsOn}, now.Add(time.Duration(i)*time.Hour))
			if _, err := Connect(ctx, w.db, policy, alice, Subject{Identity: identity, Source: SourceQQMail}, selected("1001")); err != nil {
				t.Fatal(err)
			}
		}
		w.connect(alice, Subject{Identity: Identity{PlatformQQ, "20003"}, Source: SourceQQInput}, selected("1001"))
		for _, want := range []Identity{qq, newer, older, {}} {
			got, err := VerifiedIdentity(ctx, w.db, alice)
			if err != nil || got != want {
				t.Fatalf("got %v %v, want %v", got, err, want)
			}
			if _, err := Revoke(ctx, w.db, alice, got, RevokedByUser, now); err != nil {
				t.Fatal(err)
			}
		}
	})
}

// The owner is told by mail about an access that did not exist before, also if
// there was a row which had opened nothing.
func TestRowsWithoutEffectDoNotHideANewAccess(t *testing.T) {
	onEachDatabase(t, func(t *testing.T, w *world) {
		past := now.Add(-time.Hour)
		ended := PolicyAt(runtimeconfig.Connections{Mode: runtimeconfig.ConnectionsOn, LegacyGrantsEndAt: &past}, now)
		friend, malformed := Identity{PlatformQQ, "55555"}, Identity{PlatformQQ, "someone@example.com"}
		silent := Everything(false, "")
		for name, tc := range map[string]struct {
			policy   Policy
			slot     int
			identity Identity
			source   string
			widened  bool
		}{
			"working":                  {ended, 1, friend, SourceQQInput, false},
			"outside the slots":        {allOn, postgresql.MaxSocialGrantSlots + 1, friend, SourceQQInput, true},
			"names nobody":             {allOn, 1, malformed, SourceQQInput, true},
			"unconfirmed, ended":       {ended, 1, bot, SourceMigrated, true},
			"unconfirmed, still works": {allOn, 1, bot, SourceMigrated, false},
			"connected with a code":    {allOn, 1, bot, SourceLinkCode, true},
		} {
			w.grant(alice, tc.slot, tc.identity, true)
			got, err := Connect(t.Context(), w.db, tc.policy, alice, Subject{Identity: tc.identity, Source: tc.source}, silent)
			if err != nil || got.Widened != tc.widened {
				t.Errorf("%s: widened %v %v, want %v", name, got.Widened, err, tc.widened)
			}
			if _, grants := w.legacyRows(alice); grants != 0 {
				t.Errorf("%s: %d grants are left", name, grants)
			}
			if _, err := RevokeAll(t.Context(), w.db, alice, RevokedByUser, now); err != nil {
				t.Fatal(err)
			}
		}
	})
}

func TestConnectReturnsTheItemAndWritesTheDifference(t *testing.T) {
	onEachDatabase(t, func(t *testing.T, w *world) {
		ctx := t.Context()
		rows := func() map[int]int {
			ids := map[int]int{}
			for _, row := range w.db.ConnectionAccount.Query().AllX(ctx) {
				ids[row.GameAccountBindingID] = row.ID
			}
			return ids
		}
		w.connect(alice, linkCode(), selected("1001"))
		before := rows()
		result := w.connect(alice, linkCode(), selected("1002", "1001"))
		between := rows()
		if len(before) != 1 || len(between) != 2 {
			t.Fatalf("%v, %v", before, between)
		}
		for binding, id := range before {
			if between[binding] != id {
				t.Error("an account that stays was written again")
			}
		}
		items, err := ForUser(ctx, w.db, allOn, alice)
		if err != nil || len(items) != 1 || len(result.Item.Accounts) != 2 || !reflect.DeepEqual(items[0], result.Item) {
			t.Errorf("%+v %v, want %+v", items, err, result.Item)
		}
		w.connect(alice, linkCode(), selected("1002"))
		if after := rows(); len(after) != 1 || between[slices.Collect(maps.Keys(after))[0]] == 0 {
			t.Errorf("%v, before that %v", after, between)
		}
		w.connect(alice, linkCode(), Everything(true, ""))
		if n := len(rows()); n != 0 {
			t.Errorf("%d accounts are left for all", n)
		}
	})
}

// A connection that is not in use must not outlive the grant that the user takes
// back, or it opens the accounts as soon as connections are in use again.
func TestTakingBackTheLastGrantEndsTheConnection(t *testing.T) {
	onEachDatabase(t, func(t *testing.T, w *world) {
		ctx := t.Context()
		friend := Identity{PlatformQQ, "55555"}
		active := func() string {
			var left []string
			for _, row := range w.db.Connection.Query().Where(connection.RevokedAtIsNil()).Order(connection.ByID()).AllX(ctx) {
				left = append(left, row.UserID+" "+row.PlatformUserID[:5])
			}
			return strings.Join(left, ", ")
		}
		change := func(what, want string, run func(*postgresql.Client) error) {
			t.Helper()
			before := w.db.Connection.Query().Where(connection.RevokedAtIsNil()).CountX(ctx)
			ended, err := ChangeLegacy(ctx, w.db, alice, RevokedByUser, now, run)
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			if got := active(); got != want || ended != before-strings.Count(got, ",")-1 {
				t.Errorf("%s: %s, want %s; ended %d", what, got, want, ended)
			}
		}
		w.connect(alice, linkCode(), selected("1001"))
		w.connect(alice, Subject{Identity: friend, Source: SourceQQInput}, selected("1001"))
		w.connect(alice, Subject{Identity: qq, Source: SourceQQMail}, selected("1001"))
		w.connect(bob, linkCode(), selected("2001"))
		first, second, third := w.grant(alice, 1, bot, false), w.grant(alice, 2, bot, false), w.grant(alice, 3, friend, false)
		w.link(alice, qq)

		failed := errors.New("failed")
		if ended, err := ChangeLegacy(ctx, w.db, alice, RevokedByUser, now, func(db *postgresql.Client) error {
			db.AuthorizeSocialPlatformInfo.Delete().ExecX(ctx)
			return failed
		}); err != failed || ended != 0 {
			t.Errorf("got %d, %v", ended, err)
		}
		change("one of two", "alice ababa, alice 55555, alice 12345, bob ababa", func(db *postgresql.Client) error {
			return db.AuthorizeSocialPlatformInfo.DeleteOne(first).Exec(ctx)
		})
		if _, grants := w.legacyRows(alice); grants != 2 {
			t.Errorf("%d grants are left, want 2", grants)
		}
		change("the last one", "alice 55555, alice 12345, bob ababa", func(db *postgresql.Client) error {
			return db.AuthorizeSocialPlatformInfo.DeleteOne(second).Exec(ctx)
		})
		change("another comment", "alice 55555, alice 12345, bob ababa", func(db *postgresql.Client) error {
			return db.AuthorizeSocialPlatformInfo.UpdateOne(third).SetComment("x").Exec(ctx)
		})
		change("another identity", "alice 12345, bob ababa", func(db *postgresql.Client) error {
			return db.AuthorizeSocialPlatformInfo.UpdateOne(third).SetPlatformUserID("66666").Exec(ctx)
		})
		change("the own link is not verified any more", "bob ababa", func(db *postgresql.Client) error {
			return db.SocialPlatformInfo.Update().SetVerified(false).Exec(ctx)
		})
		if row := w.db.Connection.Query().Where(connection.RevokedAtNotNil()).FirstX(ctx); row.RevokedReason != RevokedByUser {
			t.Errorf("the reason is %q", row.RevokedReason)
		}
	})
}

// The limit of the list is new, so it must not cut the accounts of those who do
// not use connections yet.
func TestLimitOfTheListIsForUsersOfConnections(t *testing.T) {
	onEachDatabase(t, func(t *testing.T, w *world) {
		const more = MaxListed + 20
		w.link(alice, qq)
		friend := Identity{PlatformQQ, "55555"}
		w.grant(alice, 1, friend, true)
		w.connect(bob, Subject{Identity: friend, Source: SourceQQInput}, Everything(true, ""))
		for i := range more {
			w.account(alice, fmt.Sprint(500000+i), true)
			w.account(bob, fmt.Sprint(600000+i), true)
		}
		for name, tc := range map[string]struct {
			policy     Policy
			alice, bob int
		}{
			"trial of bob": {PolicyAt(runtimeconfig.Connections{Mode: runtimeconfig.ConnectionsTrial, TrialUserIDs: []string{bob}}, now), more + 2, MaxListed},
			"off":          {allOff, more + 2, 0},
			"on":           {allOn, 0, MaxListed},
		} {
			listed, err := List(t.Context(), w.db, tc.policy, friend)
			count := map[string]int{}
			for _, account := range listed {
				count[account.Source]++
			}
			if err != nil || count[SourceLegacy] != tc.alice || count[SourceQQInput] != tc.bob {
				t.Errorf("%s: %v %v, want %d and %d", name, count, err, tc.alice, tc.bob)
			}
		}
	})
}

func TestAccountThatWentToAnotherUserIsNotShown(t *testing.T) {
	onEachDatabase(t, func(t *testing.T, w *world) {
		ctx := t.Context()
		w.connect(alice, linkCode(), selected("1001", "1002"))
		w.db.GameAccountBinding.Update().Where(gameaccountbinding.GameUserIDEQ("1001")).SetUserID(bob).ExecX(ctx)
		items, err := ForUser(ctx, w.db, allOn, alice)
		if err != nil || len(items) != 1 || !slices.Equal(items[0].Accounts, selected("1002").Accounts) {
			t.Fatalf("%+v %v", items, err)
		}
		choice := items[0].Choice()
		choice.Note = "note"
		if result, err := Change(ctx, w.db, allOn, alice, bot, choice); err != nil || result.Item.Note != "note" {
			t.Errorf("another note: %+v %v", result.Item, err)
		}
	})
}

func TestListsShowTheLatestConfirmationFirst(t *testing.T) {
	onEachDatabase(t, func(t *testing.T, w *world) {
		ctx := t.Context()
		w.user("carol")
		w.grant("carol", 1, bot, false)
		w.connect(alice, linkCode(), selected("1001"))
		w.grant(bob, 1, bot, false)
		w.grant(bob, 2, Identity{PlatformQQ, "55555"}, false)
		confirm := PolicyAt(runtimeconfig.Connections{Mode: runtimeconfig.ConnectionsTrial, TrialUserIDs: []string{bob}}, now)
		if _, _, err := ConfirmGrants(ctx, w.db, confirm, linkCode(), now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		w.connect(bob, Subject{Identity: qq, Source: SourceQQInput}, selected("2001"))
		partners, err := ForIdentity(ctx, w.db, allOn, bot)
		if err != nil || len(partners) != 3 || partners[0].UserID != bob || partners[1].UserID != alice || partners[2].UserID != "carol" {
			t.Errorf("the users: %+v %v", partners, err)
		}
		items, err := ForUser(ctx, w.db, allOn, bob)
		if err != nil || len(items) != 3 || items[0].Identity != bot || items[1].Identity != qq {
			t.Errorf("the identities: %+v %v", items, err)
		}
	})
}

// Grants of users without a QQ account of their own open nothing, until the
// switch removes that condition.
func TestDormantGrantsAreCounted(t *testing.T) {
	settings := func(mode string, trial ...string) Policy {
		return PolicyAt(runtimeconfig.Connections{Mode: mode, TrialUserIDs: trial}, now)
	}
	off, on := settings(runtimeconfig.ConnectionsOff, alice, bob), settings(runtimeconfig.ConnectionsOn, alice)
	trial := func(ids ...string) Policy { return settings(runtimeconfig.ConnectionsTrial, ids...) }
	onEachDatabase(t, func(t *testing.T, w *world) {
		check := func(what string, before, next Policy, want int) {
			t.Helper()
			if got, err := DormantGrants(t.Context(), w.db, before, next); err != nil || got != want {
				t.Errorf("%s: %d (%v), want %d", what, got, err, want)
			}
		}
		w.grant(alice, 1, bot, false)
		w.grant(bob, 1, bot, false)
		w.grant(bob, 2, Identity{PlatformQQ, "55555"}, false)
		if w.read(off, bot, "2001", suite).Allowed || !w.read(on, bot, "2001", suite).Allowed {
			t.Fatal("the grants are not dormant")
		}
		check("on", off, on, 3)
		check("on after a trial", trial(alice), on, 2)
		check("trial of alice", off, trial(alice), 1)
		check("bob added", trial(alice), trial(alice, bob), 2)
		check("nobody added", trial(alice, bob), trial(alice), 0)
		check("trial without users", off, trial(), 0)
		check("off", on, off, 0)
		check("from on to a trial", on, trial(alice, bob), 0)

		link := w.db.SocialPlatformInfo.Create().SetPlatform("qq").SetPlatformUserID("100001").SetVerified(false).SetUserSocialPlatformInfo(alice).SaveX(t.Context())
		check("alice has an unverified QQ", off, on, 3)
		link.Update().SetVerified(true).ExecX(t.Context())
		check("alice has a QQ", off, on, 2)
		w.connect(bob, Subject{Identity: qq, Source: SourceQQMail}, Everything(true, ""))
		check("bob has had connections", off, on, 0)
	})
}
