package admin

import (
	"context"
	json "encoding/json/v2"
	"slices"
	"strings"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/connections"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/runtimeconfig"

	"github.com/gofiber/fiber/v3"
)

const maxConnectionsTrialUsers = 200

// connectionsPayload changes for whom connections replace the grants to social
// accounts. Fields that are left out keep their value.
type connectionsPayload struct {
	ConnectionsMode         *string   `json:"connectionsMode,omitzero"`
	ConnectionsTrialUserIDs *[]string `json:"connectionsTrialUserIds,omitzero"`
	LegacyGrantsEndAt       *endDate  `json:"legacyGrantsEndAt,omitzero"`
}

// endDate is a time, or the empty string for none.
type endDate struct{ at *time.Time }

func (d *endDate) UnmarshalJSON(raw []byte) error {
	var text string
	if err := json.Unmarshal(raw, &text); err != nil || text == "" {
		return err
	}
	at, err := time.Parse(time.RFC3339, text)
	d.at = &at
	return err
}

// apply adds the settings that were sent to update.
func (p connectionsPayload) apply(update *runtimeconfig.Update) error {
	if p.ConnectionsMode != nil {
		switch *p.ConnectionsMode {
		case runtimeconfig.ConnectionsOff, runtimeconfig.ConnectionsTrial, runtimeconfig.ConnectionsOn:
			update.ConnectionsMode = p.ConnectionsMode
		default:
			return fiber.NewError(fiber.StatusBadRequest, "connectionsMode must be off, trial or on")
		}
	}
	if p.ConnectionsTrialUserIDs != nil {
		ids := make([]string, 0, len(*p.ConnectionsTrialUserIDs))
		for _, id := range *p.ConnectionsTrialUserIDs {
			if id = strings.TrimSpace(id); id == "" || len(id) > 64 {
				return fiber.NewError(fiber.StatusBadRequest, "connectionsTrialUserIds contains an invalid ID")
			}
			ids = append(ids, id)
		}
		slices.Sort(ids)
		if ids = slices.Compact(ids); len(ids) > maxConnectionsTrialUsers {
			return fiber.NewError(fiber.StatusBadRequest, "connectionsTrialUserIds has too many entries")
		}
		update.ConnectionsTrialUserIDs = &ids
	}
	if p.LegacyGrantsEndAt != nil {
		update.LegacyGrantsEndAt = &p.LegacyGrantsEndAt.at
	}
	return nil
}

type dormantGrantsRefusal struct {
	Code  string `json:"code"`
	Count int    `json:"count"`
}

// dormantGrants counts the grants that would start to work again with update. It
// reads nothing to switch connections off, which must always be possible.
func dormantGrants(ctx context.Context, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, update runtimeconfig.Update) (int, error) {
	if update.ConnectionsMode == nil && update.ConnectionsTrialUserIDs == nil ||
		update.ConnectionsMode != nil && *update.ConnectionsMode == runtimeconfig.ConnectionsOff {
		return 0, nil
	}
	snapshot, err := apiHelper.CurrentRuntimeConfig(ctx)
	if err != nil {
		return 0, err
	}
	before := snapshot.ConnectionSettings()
	next := before
	if update.ConnectionsMode != nil {
		next.Mode = *update.ConnectionsMode
	}
	if update.ConnectionsTrialUserIDs != nil {
		next.TrialUserIDs = *update.ConnectionsTrialUserIDs
	}
	now := time.Now()
	return connections.DormantGrants(ctx, apiHelper.DBManager.DB, connections.PolicyAt(before, now), connections.PolicyAt(next, now))
}
