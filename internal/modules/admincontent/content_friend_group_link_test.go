package admincontent

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"

	"github.com/gofiber/fiber/v3"
	_ "github.com/mattn/go-sqlite3"
)

func TestFriendGroupItemKeepsItsLink(t *testing.T) {
	db := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=1")
	defer db.Close()
	group := db.Group.Create().SetGroup("friends").SaveX(t.Context())
	helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{DBManager: &database.HarukiToolboxDBManager{DB: db}}
	app := fiber.New()
	app.Post("/:group_id/items", handleAdminCreateFriendGroupItem(helper))
	app.Put("/:group_id/items/:item_id", handleAdminUpdateFriendGroupItem(helper))

	itemPath := ""
	for _, tc := range []struct {
		name, method, link string
		want               int
		stored             string
	}{
		{"create", http.MethodPost, `,"url":" https://friend.example/ "`, 200, "https://friend.example/"},
		{"change", http.MethodPut, `,"url":"http://other.example/a"`, 200, "http://other.example/a"},
		{"script address", http.MethodPut, `,"url":"javascript:alert(1)"`, 400, "http://other.example/a"},
		{"no host", http.MethodPut, `,"url":"https:///path"`, 400, "http://other.example/a"},
		{"emptied, field left out", http.MethodPut, ``, 200, ""},
	} {
		path := "/" + strconv.Itoa(group.ID) + "/items"
		if tc.method == http.MethodPut {
			path = itemPath
		}
		req := httptest.NewRequest(tc.method, path, strings.NewReader(`{"name":"A","groupInfo":"GI","detail":"D"`+tc.link+`}`))
		req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		row := db.GroupList.Query().OnlyX(t.Context())
		stored := ""
		if row.URL != nil {
			stored = *row.URL
		}
		if resp.StatusCode != tc.want || stored != tc.stored {
			t.Fatalf("%s: status %d, stored %q; want %d, %q", tc.name, resp.StatusCode, stored, tc.want, tc.stored)
		}
		if got := buildAdminFriendGroupItems(db.GroupList.Query().AllX(t.Context()))[0].URL; (got == nil) != (tc.stored == "") {
			t.Fatalf("%s: listed link = %v", tc.name, got)
		}
		itemPath = path
		if tc.method == http.MethodPost {
			itemPath = path + "/" + strconv.Itoa(row.ID)
		}
	}
}
