package usergamebindings

import (
	"context"
	"encoding/json/jsontext"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/jsoncodec"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/gameaccountbinding"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
)

type updateGameAccountBindingPayload struct {
	harukiAPIHelper.CreateGameAccountBindingPayload
	Expected expectedSwitches `json:"expected"`
}

// expectedSwitches are the sharing switches the client had on screen. An
// update that sends them is refused when one of them has changed since, so a
// page left open cannot bring back a switch that was turned off elsewhere.
type expectedSwitches struct {
	Suite   jsontext.Value `json:"suite"`
	MySekai jsontext.Value `json:"mysekai"`
}

func (e expectedSwitches) matches(binding *postgresql.GameAccountBinding) (bool, error) {
	suite, err := matchesStored(e.Suite, binding.Suite)
	if err != nil || !suite {
		return false, err
	}
	return matchesStored(e.MySekai, binding.Mysekai)
}

// matchesStored compares only the switches named in expected, so a client that
// does not know a newer switch still matches. No stored object means all off.
func matchesStored[T comparable](expected jsontext.Value, stored *T) (bool, error) {
	if len(expected) == 0 {
		return true, nil
	}
	var current T
	if stored != nil {
		current = *stored
	}
	seen := current
	if err := jsoncodec.Unmarshal(expected, &seen); err != nil {
		return false, err
	}
	return seen == current, nil
}

func setSubmittedSwitches(update *postgresql.GameAccountBindingUpdateOne, req harukiAPIHelper.CreateGameAccountBindingPayload) *postgresql.GameAccountBindingUpdateOne {
	if req.Suite.Sent {
		update.SetSuite(req.Suite.Value)
	}
	if req.MySekai.Sent {
		update.SetMysekai(req.MySekai.Value)
	}
	return update
}

// applySubmittedSwitches saves the switches chosen while adding an account the
// user had already verified.
func applySubmittedSwitches(ctx context.Context, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, server, gameUserID, userID string, req harukiAPIHelper.CreateGameAccountBindingPayload) error {
	if !req.Suite.Sent && !req.MySekai.Sent {
		return nil
	}
	db := apiHelper.DBManager.DB
	release, err := db.LockGameAccountMutation(ctx, server, gameUserID)
	if err != nil {
		return err
	}
	defer release()
	binding, err := queryOwnedBinding(ctx, db, userID, server, gameUserID)
	if err != nil {
		return err
	}
	update := binding.Update().Where(gameaccountbinding.HasUserWith(userSchema.IDEQ(userID)), gameaccountbinding.VerifiedEQ(true))
	if err := setSubmittedSwitches(update, req).Exec(ctx); err != nil {
		return err
	}
	clearGameAccountPublicCaches(ctx, apiHelper, server, gameUserID)
	return nil
}
