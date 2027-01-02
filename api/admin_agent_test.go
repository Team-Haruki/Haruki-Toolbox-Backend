package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	adminAgentModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/adminagent"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/adminagentrequest"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"

	"github.com/gofiber/fiber/v3"
)

// testAdminAgentConfig lets the user root have tokens for the support agent.
func testAdminAgentConfig(t *testing.T) adminAgentModule.Config {
	t.Helper()
	config, err := adminAgentModule.ParseConfig(adminAgentModule.Settings{Enabled: true, AllowedUserIDs: []string{"root"}})
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	return config
}

func TestAdminAgentRoutesNeedTheConfig(t *testing.T) {
	app := fiber.New()
	RegisterRoutes(&harukiAPIHelper.HarukiToolboxRouterHelpers{
		Router: app, DBManager: &database.HarukiToolboxDBManager{}, SessionHandler: harukiAPIHelper.NewSessionHandler(nil, ""),
	}, Dependencies{})
	for _, route := range app.GetRoutes(true) {
		if strings.Contains(route.Path, "/agent") {
			t.Errorf("%s %s exists while nobody may use the support agent", route.Method, route.Path)
		}
	}
}

// A token is made with a session and the password, and does not open the page
// that makes tokens, nor any other page of the administrators. Above all it does
// not decide on what it has proposed itself.
func TestAgentTokenOpensNoAdminRoute(t *testing.T) {
	admin := newAdminAPI(t)
	admin.user("root", userSchema.RoleSuperAdmin)
	admin.user("alice", userSchema.RoleUser)
	const path, body = "/api/admin/agent/tokens", `{"name":"laptop","scopes":["tickets:read","requests:create"]}`
	if status, answer := admin.send("root", http.MethodPost, path, body); status != http.StatusForbidden || !strings.Contains(answer, "reauthentication required") {
		t.Fatalf("without the password: %d %s", status, answer)
	}
	admin.redis.Set(t.Context(), "admin:reauth:root:authproxy-session:session", "now", 0)
	status, answer := admin.send("root", http.MethodPost, path, body)
	var created struct {
		UpdatedData struct {
			Token string `json:"token"`
		} `json:"updatedData"`
	}
	if err := json.Unmarshal([]byte(answer), &created); err != nil || status != http.StatusOK || created.UpdatedData.Token == "" {
		t.Fatalf("with the password: %d %s", status, answer)
	}

	// Its own entrance takes the token, and nothing else.
	const call = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"action_request","arguments":{"type":"set_cn_mysekai_upload","target":{"userId":"alice","allow":true},"reason":"asked for it"}}}`
	for token, want := range map[string]int{created.UpdatedData.Token: http.StatusOK, "": http.StatusUnauthorized} {
		req := httptest.NewRequest(http.MethodPost, adminAgentModule.MCPPath, strings.NewReader(call))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		} else {
			req.Header.Set("Cookie", "ory_kratos_session=root")
			req.Header.Set("X-Session-Token", "root")
		}
		resp, err := admin.app.Test(req, fiber.TestConfig{Timeout: 10 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		content, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != want || (want == http.StatusOK) != strings.Contains(string(content), `\"state\":\"pending\"`) {
			t.Errorf("entrance of the agent: %d %s, want %d", resp.StatusCode, content, want)
		}
	}

	proposed := admin.db.AdminAgentRequest.Query().OnlyX(t.Context())
	requests := "/api/admin/agent/requests"
	approve, reject := fmt.Sprintf("POST %s/%d/approve", requests, proposed.ID), fmt.Sprintf("POST %s/%d/reject", requests, proposed.ID)
	for _, route := range []string{"GET " + path, "GET /api/admin/tickets", "GET /api/admin/users", "GET " + requests, approve, reject} {
		method, target, _ := strings.Cut(route, " ")
		for _, header := range []string{"Authorization", "X-Session-Token"} {
			req := httptest.NewRequest(method, target, nil)
			req.Header.Set("Origin", adminAPIOrigin)
			req.Header.Set(header, map[string]string{"Authorization": "Bearer "}[header]+created.UpdatedData.Token)
			resp, err := admin.app.Test(req, fiber.TestConfig{Timeout: 10 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			content, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("%s with the token in %s: %d %s", route, header, resp.StatusCode, content)
			}
		}
	}
	if row := admin.db.AdminAgentRequest.GetX(t.Context(), proposed.ID); row.State != adminagentrequest.StatePending || admin.db.User.GetX(t.Context(), "alice").AllowCnMysekai {
		t.Errorf("the token has decided: %+v", row)
	}

	// The administrator does, with the session.
	method, target, _ := strings.Cut(approve, " ")
	if status, answer := admin.send("root", method, target, ``); status != http.StatusOK || !admin.db.User.GetX(t.Context(), "alice").AllowCnMysekai {
		t.Errorf("with the session: %d %s", status, answer)
	}
}
