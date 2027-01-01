package adminusers

import (
	"slices"
	"time"

	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/connections"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/gameaccountbinding"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"

	"github.com/gofiber/fiber/v3"
)

type adminUserConnection struct {
	ID                string     `json:"id"`
	Platform          string     `json:"platform"`
	PlatformUserID    string     `json:"platformUserId"`
	DisplayName       string     `json:"displayName"`
	Source            string     `json:"source"`
	Status            string     `json:"status"`
	AccountScope      string     `json:"accountScope"`
	AccountCount      int        `json:"accountCount"`
	DataTypes         []string   `json:"dataTypes"`
	AllowListAccounts bool       `json:"allowListAccounts"`
	AbroadRender      bool       `json:"abroadRender"`
	ConfirmedAt       *time.Time `json:"confirmedAt"`
	LastUsedAt        *time.Time `json:"lastUsedAt"`
}

type adminUserConnectionsResponse struct {
	GeneratedAt time.Time `json:"generatedAt"`
	UserID      string    `json:"userId"`
	// Enabled says whether the connections decide for this user yet.
	Enabled bool                  `json:"enabled"`
	Items   []adminUserConnection `json:"items"`
}

// respondManagesConnections refuses to write rows from before connections for a
// user of connections: they would open every account beside what is chosen there.
func respondManagesConnections(c fiber.Ctx) error {
	return harukiAPIHelper.Responses.UpdatedDataResponse(c, fiber.StatusConflict, "the user manages connections instead", &map[string]string{"code": "connections_enabled"})
}

func handleListUserConnections(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		const action = adminAuditActionUserConnectionsList
		targetUser, err := resolveVisibleTargetUser(c, apiHelper, action)
		if err != nil {
			return adminCoreModule.RespondFiberOrInternal(c, err, "failed to resolve target user")
		}
		policy, err := connections.LoadPolicy(c.Context(), apiHelper)
		if err != nil {
			return harukiAPIHelper.ErrorInternal(c, err, "failed to read the settings of connections")
		}
		items, err := connections.ForUser(c.Context(), apiHelper.DBManager.DB, policy, targetUser.ID)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, action, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata("query_connections_failed", nil))
			return harukiAPIHelper.ErrorInternal(c, err, "failed to query connections")
		}
		// What a connection with the scope "all" opens now.
		all, err := apiHelper.DBManager.DB.GameAccountBinding.Query().
			Where(gameaccountbinding.HasUserWith(userSchema.IDEQ(targetUser.ID)), gameaccountbinding.VerifiedEQ(true)).Count(c.Context())
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, action, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata("query_connections_failed", nil))
			return harukiAPIHelper.ErrorInternal(c, err, "failed to query connections")
		}
		resp := adminUserConnectionsResponse{GeneratedAt: adminNowUTC(), UserID: targetUser.ID, Enabled: policy.EnabledFor(targetUser.ID), Items: make([]adminUserConnection, 0, len(items))}
		for _, i := range items {
			count := len(i.Accounts)
			if i.AccountScope == connections.ScopeAll {
				count = all
			}
			resp.Items = append(resp.Items, adminUserConnection{
				ID: i.ID, Platform: i.Identity.Platform, PlatformUserID: i.Identity.PlatformUserID, DisplayName: i.DisplayName,
				Source: i.Source, Status: i.Status, AccountScope: i.AccountScope, AccountCount: count,
				DataTypes: i.DataTypes, AllowListAccounts: i.AllowListAccounts, AbroadRender: i.AbroadRender, ConfirmedAt: i.ConfirmedAt, LastUsedAt: i.LastUsedAt,
			})
		}
		adminCoreModule.WriteAdminAuditLog(c, apiHelper, action, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultSuccess, map[string]any{"count": len(items)})
		return harukiAPIHelper.Responses.SuccessResponse(c, "success", &resp)
	}
}

func handleRevokeUserConnection(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return withManagedUserMutation(apiHelper, adminAuditActionUserConnectionRevoke, func(c fiber.Ctx) error {
		const action = adminAuditActionUserConnectionRevoke
		targetUser, err := resolveManageableTargetUser(c, apiHelper, action)
		if err != nil {
			return adminCoreModule.RespondFiberOrInternal(c, err, "failed to resolve target user")
		}
		fail := func(reason string) {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, action, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(reason, nil))
		}
		policy, err := connections.LoadPolicy(c.Context(), apiHelper)
		if err != nil {
			return harukiAPIHelper.ErrorInternal(c, err, "failed to read the settings of connections")
		}
		items, err := connections.ForUser(c.Context(), apiHelper.DBManager.DB, policy, targetUser.ID)
		if err != nil {
			fail("query_connections_failed")
			return harukiAPIHelper.ErrorInternal(c, err, "failed to query connections")
		}
		i := slices.IndexFunc(items, func(i connections.Item) bool { return i.ID == c.Params("connection_id") })
		if i < 0 {
			fail("connection_not_found")
			return harukiAPIHelper.Responses.UpdatedDataResponse(c, fiber.StatusNotFound, "connection not found", &map[string]string{"code": "connection_not_found"})
		}
		if _, err := connections.Revoke(c.Context(), apiHelper.DBManager.DB, targetUser.ID, items[i].Identity, connections.RevokedByAdmin, time.Now()); err != nil {
			fail("revoke_connection_failed")
			return harukiAPIHelper.ErrorInternal(c, err, "failed to end the connection")
		}
		adminCoreModule.WriteAdminAuditLog(c, apiHelper, action, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultSuccess, map[string]any{
			"connectionID": items[i].ID, "platform": items[i].Identity.Platform, "source": items[i].Source,
		})
		return harukiAPIHelper.Responses.SuccessResponse[string](c, "connection ended", nil)
	})
}
