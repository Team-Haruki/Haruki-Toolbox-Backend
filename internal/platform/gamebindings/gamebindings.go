// Package gamebindings owns the rules for game account bindings: which bound
// account is a user's default, and what an account loses when its owner
// changes. The user's own page and the admin pages all change bindings through
// a Reservation, so the rules cannot differ between them.
//
//   - A user has at most one default account. An account bound or moved to a
//     user becomes their default only when they have none. An unverified claim
//     does not become one before it is verified.
//   - A user who loses their default account has none until they choose another
//     or bind one more. No other account of theirs is promoted.
//   - A change of owner drops the previous owner's data grants, sponsor frame
//     and default flag, and takes the account out of their connections.
package gamebindings

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/ent/toolbox/schema"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/connectionaccount"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/gameaccountbinding"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/gameaccountdatagrant"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/predicate"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
)

// ErrOwnerBanned refuses to take an account over from a banned user.
var ErrOwnerBanned = errors.New("game account binding owner is banned")

// Reservation keeps other changes away from one game account, and from the
// default account of the reserved users, until Release.
type Reservation struct {
	manager    *database.HarukiToolboxDBManager
	server     string
	gameUserID string
	userIDs    []string
	release    func()
}

// Reserve takes the account in its stored spelling and the users the change
// needs: the current and the new owner for Bind and Transfer, the owner for a
// choice of the default. Unbind and a change of the switches need no user, so
// ending the sharing never waits for the owner's other work, such as a running
// transfer. Check permissions again on what Binding returns, because the
// account may have changed hands while waiting.
func Reserve(ctx context.Context, manager *database.HarukiToolboxDBManager, server, gameUserID string, userIDs ...string) (*Reservation, error) {
	release, err := manager.DB.LockGameAccountAndUserMutations(ctx, server, gameUserID, userIDs...)
	if err != nil {
		return nil, err
	}
	return &Reservation{manager: manager, server: server, gameUserID: gameUserID, userIDs: userIDs, release: release}, nil
}

func (r *Reservation) Release() { r.release() }

// Binding returns the reserved account's binding, see Find.
func (r *Reservation) Binding(ctx context.Context) (*postgresql.GameAccountBinding, error) {
	return Find(ctx, r.manager.DB, r.server, r.gameUserID)
}

// Find returns the binding of an account with its owner, or nil when the
// account is not bound.
func Find(ctx context.Context, db *postgresql.Client, server, gameUserID string) (*postgresql.GameAccountBinding, error) {
	binding, err := db.GameAccountBinding.Query().
		Where(gameaccountbinding.ServerEQ(server), gameaccountbinding.GameUserIDEQ(gameUserID)).
		WithUser().
		Only(ctx)
	if postgresql.IsNotFound(err) {
		return nil, nil
	}
	return binding, err
}

// Bind makes userID the verified owner of the account with these sharing
// switches, and reports whether it is now their default. binding is the current
// one, nil for an account that is not bound.
func (r *Reservation) Bind(ctx context.Context, binding *postgresql.GameAccountBinding, userID string, suite *schema.SuiteDataPrivacySettings, mysekai *schema.MysekaiDataPrivacySettings) (isDefault bool, err error) {
	owner := ownerID(binding)
	if owner != "" && owner != userID && binding.Edges.User.Banned {
		return false, ErrOwnerBanned
	}
	// Grants on an unverified claim were never its holder's to give.
	keepGrants := binding != nil && owner == userID && binding.Verified
	err = r.change(ctx, keepGrants, []string{owner, userID}, func(db *postgresql.Client) (err error) {
		if binding != nil {
			var update *postgresql.GameAccountBindingUpdateOne
			if update, isDefault, err = assign(ctx, db, binding, userID); err != nil {
				return err
			}
			return update.SetVerified(true).SetSuite(suite).SetMysekai(mysekai).Exec(ctx)
		}
		if isDefault, err = lacksDefault(ctx, db, userID, 0); err != nil {
			return err
		}
		return db.GameAccountBinding.Create().
			SetServer(r.server).
			SetGameUserID(r.gameUserID).
			SetUserID(userID).
			SetVerified(true).
			SetSuite(suite).
			SetMysekai(mysekai).
			SetIsDefault(isDefault).
			Exec(ctx)
	})
	return isDefault, err
}

// Transfer moves a bound account to another user on an administrator's word.
// The sharing switches record the previous owner's choices, so they do not
// follow the account: the new owner starts with everything off.
func (r *Reservation) Transfer(ctx context.Context, binding *postgresql.GameAccountBinding, userID string) error {
	return r.change(ctx, false, []string{ownerID(binding), userID}, func(db *postgresql.Client) error {
		update, isDefault, err := assign(ctx, db, binding, userID)
		if err != nil {
			return err
		}
		return update.
			SetIsDefault(isDefault && binding.Verified).
			SetSuite(&schema.SuiteDataPrivacySettings{}).
			SetMysekai(&schema.MysekaiDataPrivacySettings{}).
			Exec(ctx)
	})
}

// Unbind removes the binding. This cannot give anybody a second default, so the
// account alone is enough to reserve.
func (r *Reservation) Unbind(ctx context.Context, binding *postgresql.GameAccountBinding) error {
	return r.change(ctx, false, nil, func(db *postgresql.Client) error {
		return db.GameAccountBinding.DeleteOneID(binding.ID).Where(ownedAs(binding)).Exec(ctx)
	})
}

// Update changes the submitted switches of a verified binding and, when
// isDefault is not nil, whether it is the owner's default. Choosing a default
// clears the flag on every other account of the owner, however many carry it.
// Only a change of the default needs the owner reserved.
func (r *Reservation) Update(ctx context.Context, binding *postgresql.GameAccountBinding, suite api.SubmittedSwitches[schema.SuiteDataPrivacySettings], mysekai api.SubmittedSwitches[schema.MysekaiDataPrivacySettings], isDefault *bool) error {
	var affected []string
	if isDefault != nil {
		affected = append(affected, ownerID(binding))
	}
	return r.change(ctx, true, affected, func(db *postgresql.Client) error {
		update := db.GameAccountBinding.UpdateOneID(binding.ID).Where(ownedAs(binding), gameaccountbinding.VerifiedEQ(true))
		if suite.Sent {
			update.SetSuite(suite.Value)
		}
		if mysekai.Sent {
			update.SetMysekai(mysekai.Value)
		}
		if isDefault != nil {
			update.SetIsDefault(*isDefault)
			if *isDefault {
				if err := db.GameAccountBinding.Update().Where(otherDefaults(ownerID(binding), binding.ID)...).SetIsDefault(false).Exec(ctx); err != nil {
					return err
				}
			}
		}
		return update.Exec(ctx)
	})
}

// change runs one write and what has to happen with it. It refuses the write
// when one of the affected users is not reserved.
func (r *Reservation) change(ctx context.Context, keepGrants bool, affected []string, write func(*postgresql.Client) error) error {
	for _, id := range affected {
		if id != "" && !slices.Contains(r.userIDs, id) {
			return fmt.Errorf("user %s is not reserved for this game account change", id)
		}
	}
	tx, err := r.manager.DB.Tx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := write(tx.Client()); err != nil {
		return err
	}
	if !keepGrants {
		if _, err := tx.GameAccountDataGrant.Delete().Where(
			gameaccountdatagrant.ServerEQ(r.server), gameaccountdatagrant.GameUserIDEQ(r.gameUserID),
		).Exec(ctx); err != nil {
			return err
		}
		// The binding keeps its row when it changes hands.
		if _, err := tx.ConnectionAccount.Delete().Where(connectionaccount.HasGameAccountBindingWith(
			gameaccountbinding.ServerEQ(r.server), gameaccountbinding.GameUserIDEQ(r.gameUserID),
		)).Exec(ctx); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	ClearPublicCaches(ctx, r.manager, r.server, r.gameUserID)
	return nil
}

// assign prepares the update that hands an existing binding to userID.
func assign(ctx context.Context, db *postgresql.Client, binding *postgresql.GameAccountBinding, userID string) (*postgresql.GameAccountBindingUpdateOne, bool, error) {
	isDefault, err := lacksDefault(ctx, db, userID, binding.ID)
	if err != nil {
		return nil, false, err
	}
	update := db.GameAccountBinding.UpdateOneID(binding.ID).Where(ownedAs(binding)).SetUserID(userID).SetIsDefault(isDefault)
	if ownerID(binding) != userID {
		update.ClearSponsorFrameID()
	}
	return update, isDefault, nil
}

func lacksDefault(ctx context.Context, db *postgresql.Client, userID string, exceptBindingID int) (bool, error) {
	exists, err := db.GameAccountBinding.Query().Where(otherDefaults(userID, exceptBindingID)...).Exist(ctx)
	return err == nil && !exists, err
}

func otherDefaults(userID string, bindingID int) []predicate.GameAccountBinding {
	return []predicate.GameAccountBinding{
		gameaccountbinding.HasUserWith(user.IDEQ(userID)),
		gameaccountbinding.IsDefaultEQ(true),
		gameaccountbinding.IDNEQ(bindingID),
	}
}

// ownedAs holds a write back when the owner is no longer the one the caller
// checked. The write then fails as not found.
func ownedAs(binding *postgresql.GameAccountBinding) predicate.GameAccountBinding {
	if id := ownerID(binding); id != "" {
		return gameaccountbinding.HasUserWith(user.IDEQ(id))
	}
	return gameaccountbinding.Not(gameaccountbinding.HasUser())
}

func ownerID(binding *postgresql.GameAccountBinding) string {
	if binding == nil || binding.Edges.User == nil {
		return ""
	}
	return binding.Edges.User.ID
}

// ClearPublicCaches drops the public API answers about an account. They follow
// from the owner's switches, so every change of a binding makes them stale. The
// change is stored by now, so this happens even when ctx has ended.
func ClearPublicCaches(ctx context.Context, manager *database.HarukiToolboxDBManager, server, gameUserID string) {
	if manager == nil || manager.Redis == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	id, err := strconv.ParseInt(gameUserID, 10, 64)
	if err == nil {
		err = manager.Redis.ClearPublicGameDataCaches(ctx, server, id)
	}
	if err != nil {
		logger.Warnf("Failed to clear public game data caches: server=%s gameUserID=%s err=%v", server, gameUserID, err)
	}
}
