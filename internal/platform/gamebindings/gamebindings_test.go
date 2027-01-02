package gamebindings

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/ent/toolbox/schema"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/gameaccountbinding"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	redisManager "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"

	"github.com/alicebob/miniredis/v2"
	_ "github.com/mattn/go-sqlite3"
	"github.com/redis/go-redis/v9"
)

type fixture struct {
	*testing.T
	manager *database.HarukiToolboxDBManager
	db      *postgresql.Client
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	db := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=1")
	t.Cleanup(func() { _ = db.Close() })
	for _, id := range []string{"a", "b"} {
		db.User.Create().SetID(id).SetName(id).SetEmail(id + "@example.test").ExecX(t.Context())
	}
	return fixture{t, &database.HarukiToolboxDBManager{DB: db}, db}
}

// change reserves an account for both users and hands over its current binding.
func (f fixture) change(gameUserID string, run func(*Reservation, *postgresql.GameAccountBinding) error) {
	f.Helper()
	reservation, err := Reserve(f.Context(), f.manager, "jp", gameUserID, "a", "b")
	if err != nil {
		f.Fatal(err)
	}
	defer reservation.Release()
	binding, err := reservation.Binding(f.Context())
	if err != nil {
		f.Fatal(err)
	}
	if err := run(reservation, binding); err != nil {
		f.Fatal(err)
	}
}

func (f fixture) bind(gameUserID, userID string) (isDefault bool) {
	f.Helper()
	f.change(gameUserID, func(r *Reservation, binding *postgresql.GameAccountBinding) (err error) {
		isDefault, err = r.Bind(f.Context(), binding, userID, nil, nil)
		return err
	})
	return isDefault
}

func (f fixture) transfer(gameUserID, userID string) {
	f.Helper()
	f.change(gameUserID, func(r *Reservation, binding *postgresql.GameAccountBinding) error {
		return r.Transfer(f.Context(), binding, userID)
	})
}

func (f fixture) choose(gameUserID string, isDefault bool) {
	f.Helper()
	f.change(gameUserID, func(r *Reservation, binding *postgresql.GameAccountBinding) error {
		return r.Update(f.Context(), binding, api.SubmittedSwitches[schema.SuiteDataPrivacySettings]{}, api.SubmittedSwitches[schema.MysekaiDataPrivacySettings]{}, &isDefault)
	})
}

func (f fixture) unbind(gameUserID string) {
	f.Helper()
	f.change(gameUserID, func(r *Reservation, binding *postgresql.GameAccountBinding) error {
		return r.Unbind(f.Context(), binding)
	})
}

func (f fixture) wantDefaults(userID string, want ...string) {
	f.Helper()
	got := f.db.GameAccountBinding.Query().
		Where(gameaccountbinding.HasUserWith(user.IDEQ(userID)), gameaccountbinding.IsDefaultEQ(true)).
		Order(gameaccountbinding.ByGameUserID()).
		Select(gameaccountbinding.FieldGameUserID).StringsX(f.Context())
	if !slices.Equal(got, want) {
		f.Fatalf("default accounts of %s = %v, want %v", userID, got, want)
	}
}

func TestUserHasAtMostOneDefaultAccount(t *testing.T) {
	f := newFixture(t)
	if !f.bind("1", "a") || f.bind("2", "a") || f.bind("3", "a") {
		t.Fatal("only the first account becomes the default")
	}
	f.wantDefaults("a", "1")

	f.transfer("1", "b")
	f.wantDefaults("b", "1")
	f.wantDefaults("a") // Nothing is promoted in its place.
	f.choose("2", true)
	f.transfer("2", "b")
	f.wantDefaults("b", "1")
	f.wantDefaults("a")
	if !f.bind("4", "a") {
		t.Fatal("the next account of a user without a default becomes it")
	}

	f.unbind("4")
	f.wantDefaults("a")
	if !f.bind("2", "a") || f.bind("1", "a") {
		t.Fatal("an account taken over follows the same rule")
	}
	f.wantDefaults("a", "2")
	f.wantDefaults("b")

	f.choose("3", true)
	f.wantDefaults("a", "3")
	f.choose("3", false)
	f.wantDefaults("a")
}

// A user cannot choose an unverified account as the default, so an
// administrator who moves an old claim must not make it one either.
func TestMovedClaimBecomesTheDefaultOnlyOnceVerified(t *testing.T) {
	f := newFixture(t)
	for _, id := range []string{"1", "2"} {
		f.db.GameAccountBinding.Create().SetServer("jp").SetGameUserID(id).SetUserID("a").ExecX(t.Context())
		f.transfer(id, "b")
	}
	f.wantDefaults("b")
	if !f.bind("3", "b") {
		t.Fatal("the first verified account becomes the default")
	}
	f.unbind("3")
	if !f.bind("1", "b") || f.bind("2", "b") {
		t.Fatal("a verified claim follows the rule for new accounts")
	}
	f.wantDefaults("b", "1")
}

// Older versions could leave a user with several defaults.
func TestChoosingTheDefaultRepairsDuplicates(t *testing.T) {
	f := newFixture(t)
	for _, id := range []string{"1", "2", "3"} {
		f.db.GameAccountBinding.Create().SetServer("jp").SetGameUserID(id).SetUserID("a").SetVerified(true).SetIsDefault(true).ExecX(t.Context())
	}
	f.bind("4", "b")
	f.choose("2", true)
	f.wantDefaults("a", "2")
	f.wantDefaults("b", "4")
}

func TestChangeOfOwnerDropsFrameAndGrants(t *testing.T) {
	for _, tc := range []struct {
		name, owner string
		verified    bool
		change      func(f fixture)
		frame       bool
		grants      int
	}{
		{"taken over", "a", true, func(f fixture) { f.bind("1", "b") }, false, 0},
		{"moved by an administrator", "a", true, func(f fixture) { f.transfer("1", "b") }, false, 0},
		{"left without an owner", "", true, func(f fixture) { f.bind("1", "b") }, false, 0},
		{"own claim verified", "b", false, func(f fixture) { f.bind("1", "b") }, true, 0},
		{"own account verified again", "b", true, func(f fixture) { f.bind("1", "b") }, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			create := f.db.GameAccountBinding.Create().SetServer("jp").SetGameUserID("1").SetVerified(tc.verified).SetSponsorFrameID("frame")
			if tc.owner != "" {
				create.SetUserID(tc.owner)
			}
			create.ExecX(t.Context())
			f.db.GameAccountDataGrant.Create().SetOwnerUserID("b").SetGranteeUserID("a").SetServer("jp").SetGameUserID("1").
				SetDataType("suite").SetExpiresAt(time.Now().Add(time.Hour)).ExecX(t.Context())
			tc.change(f)
			row := f.db.GameAccountBinding.Query().WithUser().OnlyX(t.Context())
			if row.Edges.User == nil || row.Edges.User.ID != "b" || !row.Verified || !row.IsDefault {
				t.Fatalf("binding = %+v", row)
			}
			if got := row.SponsorFrameID != nil; got != tc.frame {
				t.Errorf("sponsor frame kept = %v, want %v", got, tc.frame)
			}
			if got := f.db.GameAccountDataGrant.Query().CountX(t.Context()); got != tc.grants {
				t.Errorf("%d grants left, want %d", got, tc.grants)
			}
		})
	}
}

// A change that may give a user a default without holding that user could leave
// them with two. The switches and removing a binding have no such effect.
func TestChangesNeedTheAffectedUsersReserved(t *testing.T) {
	f := newFixture(t)
	f.bind("1", "a")
	f.bind("2", "a")
	isDefault := true
	off := api.SubmitSwitches(schema.SuiteDataPrivacySettings{})
	for _, tc := range []struct {
		name     string
		reserved []string
		change   func(*Reservation, *postgresql.GameAccountBinding) error
		allowed  bool
	}{
		{"transfer without the new owner", []string{"a"}, func(r *Reservation, b *postgresql.GameAccountBinding) error { return r.Transfer(t.Context(), b, "b") }, false},
		{"transfer without the old owner", []string{"b"}, func(r *Reservation, b *postgresql.GameAccountBinding) error { return r.Transfer(t.Context(), b, "b") }, false},
		{"default without the owner", nil, func(r *Reservation, b *postgresql.GameAccountBinding) error {
			return r.Update(t.Context(), b, off, api.SubmittedSwitches[schema.MysekaiDataPrivacySettings]{}, &isDefault)
		}, false},
		{"switches without the owner", nil, func(r *Reservation, b *postgresql.GameAccountBinding) error {
			return r.Update(t.Context(), b, off, api.SubmittedSwitches[schema.MysekaiDataPrivacySettings]{}, nil)
		}, true},
		{"unbind without the owner", nil, func(r *Reservation, b *postgresql.GameAccountBinding) error { return r.Unbind(t.Context(), b) }, true},
	} {
		reservation, err := Reserve(t.Context(), f.manager, "jp", "2", tc.reserved...)
		if err != nil {
			t.Fatal(err)
		}
		binding, err := reservation.Binding(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		err = tc.change(reservation, binding)
		reservation.Release()
		if (err == nil) != tc.allowed {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	f.wantDefaults("a", "1")
}

// What the caller adds belongs to the change: it sees the change, and without it
// there is no change.
func TestWritesThatBelongToAChange(t *testing.T) {
	f := newFixture(t)
	f.bind("1", "a")
	refusal := errors.New("refused")
	for _, change := range []struct {
		name string
		run  func(r *Reservation, b *postgresql.GameAccountBinding, also func(*postgresql.Client) error) error
	}{
		{"transfer", func(r *Reservation, b *postgresql.GameAccountBinding, also func(*postgresql.Client) error) error {
			return r.Transfer(t.Context(), b, "b", also)
		}},
		{"unbind", func(r *Reservation, b *postgresql.GameAccountBinding, also func(*postgresql.Client) error) error {
			return r.Unbind(t.Context(), b, also)
		}},
	} {
		for _, err := range []error{refusal, nil} {
			reservation, reserveErr := Reserve(t.Context(), f.manager, "jp", "1", "a", "b")
			if reserveErr != nil {
				t.Fatal(reserveErr)
			}
			before, readErr := reservation.Binding(t.Context())
			if readErr != nil {
				t.Fatal(readErr)
			}
			ran := false
			got := change.run(reservation, before, func(db *postgresql.Client) error {
				now, _ := db.GameAccountBinding.Query().WithUser().Only(t.Context())
				if ran = true; ownerID(now) == ownerID(before) {
					t.Errorf("%s: the change is not made yet", change.name)
				}
				return err
			})
			after, readErr := reservation.Binding(t.Context())
			reservation.Release()
			if !ran || !errors.Is(got, err) || readErr != nil || (ownerID(after) == ownerID(before)) != (err != nil) {
				t.Errorf("%s with %v: %v, owner %q after %q, %v", change.name, err, got, ownerID(after), ownerID(before), readErr)
			}
		}
	}
}

func TestEveryChangeClearsThePublicAnswers(t *testing.T) {
	f := newFixture(t)
	client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	defer client.Close()
	cache := &redisManager.HarukiRedisManager{Redis: client}
	f.manager.Redis = cache
	late, cancel := context.WithCancel(t.Context())
	cancel()
	for _, step := range []struct {
		name string
		run  func()
	}{
		{"bind", func() { f.bind("1", "a") }},
		{"choose default", func() { f.choose("1", true) }},
		{"transfer", func() { f.transfer("1", "b") }},
		{"take over", func() { f.bind("1", "a") }},
		{"unbind", func() { f.unbind("1") }},
		{"a change whose request has ended", func() { ClearPublicCaches(late, f.manager, "jp", "1") }},
	} {
		if err := cache.SetGameDataBodyCache(t.Context(), "jp", "suite", 1, "public-body", "body", time.Hour); err != nil {
			t.Fatal(err)
		}
		step.run()
		if client.Exists(t.Context(), "public-body").Val() != 0 {
			t.Errorf("%s left the public answer cached", step.name)
		}
	}
}
