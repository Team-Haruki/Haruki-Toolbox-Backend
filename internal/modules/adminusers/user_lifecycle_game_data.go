package adminusers

import (
	"context"
	"errors"
	"strconv"

	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/gamedata"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/gamedata/catalog"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/gameaccountbinding"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
)

// gameDataDeletion is a *gamedata.Deletion.
type gameDataDeletion interface {
	Removed() (suite, mysekai int64)
	Commit(context.Context) error
	Rollback(context.Context)
}

// beginGameDataDeletion is replaced in tests that run without a game database.
var beginGameDataDeletion = func(ctx context.Context, service *gamedata.Service, accounts []gamedata.Account) (gameDataDeletion, error) {
	return service.BeginDeletion(ctx, accounts)
}

func gameAccountKey(binding *postgresql.GameAccountBinding) postgresql.GameAccountKey {
	return postgresql.GameAccountKey{Server: binding.Server, GameUserID: binding.GameUserID}
}

func verifiedGameAccounts(ctx context.Context, db *postgresql.Client, userID string) ([]postgresql.GameAccountKey, error) {
	bindings, err := db.GameAccountBinding.Query().
		Where(gameaccountbinding.HasUserWith(userSchema.IDEQ(userID)), gameaccountbinding.VerifiedEQ(true)).
		All(ctx)
	if err != nil {
		return nil, err
	}
	keys := make([]postgresql.GameAccountKey, len(bindings))
	for i, binding := range bindings {
		keys[i] = gameAccountKey(binding)
	}
	return keys, nil
}

// storedAccounts returns the game accounts whose data goes with the owner of the
// bindings. An unverified binding is a claim that nobody checked. An ID in
// another spelling than uploads are stored under has no data of its own, but the
// same number may be the account of somebody else.
func storedAccounts(bindings []*postgresql.GameAccountBinding) []gamedata.Account {
	var accounts []gamedata.Account
	for _, binding := range bindings {
		id, err := strconv.ParseInt(binding.GameUserID, 10, 64)
		_, known := catalog.ServerCode(binding.Server)
		if binding.Verified && known && err == nil && strconv.FormatInt(id, 10) == binding.GameUserID {
			accounts = append(accounts, gamedata.Account{Server: binding.Server, UserID: id})
		}
	}
	return accounts
}

// storedGameDataDeletion is a prepared deletion of the game data of one user.
type storedGameDataDeletion struct {
	manager  *database.HarukiToolboxDBManager
	accounts []gamedata.Account
	deletion gameDataDeletion // nil without accounts
}

func beginStoredGameDataDeletion(ctx context.Context, manager *database.HarukiToolboxDBManager, bindings []*postgresql.GameAccountBinding) (*storedGameDataDeletion, error) {
	d := &storedGameDataDeletion{manager: manager, accounts: storedAccounts(bindings)}
	if len(d.accounts) == 0 {
		return d, nil
	}
	var err error
	d.deletion, err = beginGameDataDeletion(ctx, manager.GameData, d.accounts)
	return d, err
}

func (d *storedGameDataDeletion) rollback(ctx context.Context) {
	if d.deletion != nil {
		d.deletion.Rollback(ctx)
	}
}

// commit makes the deletion final and drops what the caches still hold. When it
// fails, a repeated deletion does what is left.
func (d *storedGameDataDeletion) commit(ctx context.Context, removed *removedUserData) error {
	if d.deletion == nil {
		return nil
	}
	for _, account := range d.accounts {
		if err := d.manager.Redis.MarkGameDataDeleted(ctx, account.Server, account.UserID); err != nil {
			return err
		}
	}
	if err := d.deletion.Commit(ctx); err != nil {
		return err
	}
	suite, mysekai := d.deletion.Removed()
	removed.GameAccounts, removed.SuiteRecords, removed.MysekaiRecords = len(d.accounts), int(suite), int(mysekai)
	var failures []error
	for _, account := range d.accounts {
		for _, dataType := range []harukiUtils.UploadDataType{harukiUtils.UploadDataTypeSuite, harukiUtils.UploadDataTypeMysekaiBirthdayParty} {
			failures = append(failures, d.manager.Redis.ClearUploadedGameDataCaches(ctx, string(dataType), account.Server, account.UserID))
		}
	}
	return errors.Join(failures...)
}
