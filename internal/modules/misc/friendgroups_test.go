package misc

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"

	"github.com/gofiber/fiber/v3"
	_ "github.com/mattn/go-sqlite3"
)

func TestFriendGroupsPublishTheItemLink(t *testing.T) {
	db := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=1")
	defer db.Close()
	group := db.Group.Create().SetGroup("friends").SaveX(t.Context())
	db.GroupList.Create().SetGroup(group).SetName("linked").SetGroupInfo("GI").SetDetail("D").SetURL("https://friend.example/").ExecX(t.Context())
	db.GroupList.Create().SetGroup(group).SetName("plain").SetGroupInfo("GI").SetDetail("D").ExecX(t.Context())
	app := fiber.New()
	registerFriendGroupsRoutes(&harukiAPIHelper.HarukiToolboxRouterHelpers{Router: app, DBManager: &database.HarukiToolboxDBManager{DB: db}}, AssetsConfig{})
	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/api/misc/friend_groups", nil))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %v", resp.StatusCode, err)
	}
	if strings.Count(string(body), `"url"`) != 1 || !strings.Contains(string(body), `"url":"https://friend.example/"`) {
		t.Fatalf("answer = %s", body)
	}
}
