package admincontent

import (
	json "encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/friendlink"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/group"
	"github.com/gofiber/fiber/v3"
	_ "github.com/mattn/go-sqlite3"
)

func TestFriendLinkWritesAndListsEnforceTagBudgets(t *testing.T) {
	db := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=1")
	defer db.Close()
	ctx := t.Context()
	db.FriendLink.Create().SetName("legacy").SetDescription("legacy fixture").SetURL("https://example.test").SetAvatar("").
		SetTags([]string{strings.Repeat("x", 16<<10)}).SetSortOrder(1).ExecX(ctx)
	helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{DBManager: &database.HarukiToolboxDBManager{DB: db}}
	app := fiber.New()
	app.Get("/links", handleAdminListFriendLinks(helper))
	app.Post("/links", handleAdminCreateFriendLink(helper))
	app.Put("/links/:id", handleAdminUpdateFriendLink(helper))
	request := func(method, path string, tags []string, want int) {
		t.Helper()
		payload, err := json.Marshal(adminFriendLinkPayload{Name: "fixture", Description: "desc", URL: "https://example.test", Tags: tags, SortOrder: 2})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(method, path, strings.NewReader(string(payload)))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s %s returned %d, want %d", method, path, resp.StatusCode, want)
		}
	}
	request(http.MethodPost, "/links", make([]string, postgresql.MaxFriendLinkTags+1), http.StatusBadRequest)
	request(http.MethodPut, "/links/1", []string{strings.Repeat("节", 45)}, http.StatusBadRequest)
	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/links?page_size=201", nil))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("oversized friend link page returned %d, want 400", resp.StatusCode)
	}
	request(http.MethodPost, "/links", []string{"tag", "small"}, http.StatusOK)
	for _, tc := range []struct {
		path, name, tag string
		next            int
	}{
		{"/links?page_size=1", "legacy", "", 2}, {"/links?page=2&page_size=1", "fixture", "tag", 0},
	} {
		resp, err := app.Test(httptest.NewRequest(http.MethodGet, tc.path, nil))
		if err != nil {
			t.Fatal(err)
		}
		var body struct {
			Data adminFriendLinksResponse `json:"updatedData"`
		}
		err = json.UnmarshalRead(resp.Body, &body)
		_ = resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK || body.Data.Total != 2 || body.Data.NextPage != tc.next || len(body.Data.Items) != 1 {
			t.Fatalf("unexpected friend link page %+v: %v", body.Data, err)
		}
		got := body.Data.Items[0]
		if got.Name != tc.name || (tc.tag == "" && len(got.Tags) != 0) || (tc.tag != "" && (len(got.Tags) == 0 || got.Tags[0] != tc.tag)) {
			t.Fatal("legacy link was lost or its unbounded tags were returned")
		}
	}
}

func TestFriendContentTextLimitsCountCharacters(t *testing.T) {
	db := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=1")
	defer db.Close()
	helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{DBManager: &database.HarukiToolboxDBManager{DB: db}}
	app := fiber.New()
	app.Post("/links", handleAdminCreateFriendLink(helper))
	app.Put("/links/:id", handleAdminUpdateFriendLink(helper))
	app.Post("/groups", handleAdminCreateFriendGroup(helper))
	app.Put("/groups/:group_id", handleAdminUpdateFriendGroup(helper))
	request := func(method, path string, payload any, want int) {
		t.Helper()
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(method, path, strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s %s: status %d, want %d", method, path, resp.StatusCode, want)
		}
	}
	const host = "https://example.test/"
	link := func(name, description, address string) adminFriendLinkPayload {
		return adminFriendLinkPayload{Name: name, Description: description, Avatar: address, URL: address}
	}
	linkID := db.FriendLink.Create().SetName("old").SetDescription("old").SetURL("https://example.test").SetAvatar("").SaveX(t.Context()).ID
	groupID := db.Group.Create().SetGroup("old").SaveX(t.Context()).ID

	for _, tc := range []struct{ method, char, linkPath, groupPath string }{
		{http.MethodPost, "友", "/links", "/groups"},
		{http.MethodPut, "链", "/links/" + strconv.Itoa(linkID), "/groups/" + strconv.Itoa(groupID)},
	} {
		name, description, groupName := strings.Repeat(tc.char, 100), strings.Repeat(tc.char, 300), strings.Repeat(tc.char, 64)
		address := host + strings.Repeat(tc.char, 500-len(host))
		request(tc.method, tc.linkPath, link(name+tc.char, description, address), http.StatusBadRequest)
		request(tc.method, tc.linkPath, link(name, description+tc.char, address), http.StatusBadRequest)
		request(tc.method, tc.linkPath, link(name, description, address+tc.char), http.StatusBadRequest)
		request(tc.method, tc.linkPath, link(name, description, address), http.StatusOK)
		request(tc.method, tc.groupPath, adminFriendGroupPayload{Group: groupName + tc.char}, http.StatusBadRequest)
		request(tc.method, tc.groupPath, adminFriendGroupPayload{Group: groupName}, http.StatusOK)
		if !db.FriendLink.Query().Where(friendlink.NameEQ(name), friendlink.DescriptionEQ(description), friendlink.AvatarEQ(address), friendlink.URLEQ(address)).ExistX(t.Context()) {
			t.Fatalf("%s did not store the friend link unchanged", tc.method)
		}
		if !db.Group.Query().Where(group.GroupEQ(groupName)).ExistX(t.Context()) {
			t.Fatalf("%s did not store the friend group unchanged", tc.method)
		}
	}
}

func TestFriendGroupItemTextLimitsCountCharacters(t *testing.T) {
	db := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=1")
	defer db.Close()
	helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{DBManager: &database.HarukiToolboxDBManager{DB: db}}
	app := fiber.New()
	app.Post("/:group_id/items", handleAdminCreateFriendGroupItem(helper))
	app.Put("/:group_id/items/:item_id", handleAdminUpdateFriendGroupItem(helper))
	groupID := db.Group.Create().SetGroup("friends").SaveX(t.Context()).ID
	const host = "https://example.test/"
	limits := map[string]int{"name": 64, "groupInfo": 100, "detail": 300, "avatar": 500, "bg": 500, "url": 500}

	path := "/" + strconv.Itoa(groupID) + "/items"
	for _, tc := range []struct{ method, char string }{{http.MethodPost, "友"}, {http.MethodPut, "链"}} {
		text := func(field string, length int) string {
			if field == "url" {
				return host + strings.Repeat(tc.char, length-len(host))
			}
			return strings.Repeat(tc.char, length)
		}
		send := func(long string) (int, string) {
			t.Helper()
			payload := map[string]string{}
			for field, limit := range limits {
				if field == long {
					limit++
				}
				payload[field] = text(field, limit)
			}
			body, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(tc.method, path, strings.NewReader(string(body)))
			req.Header.Set("Content-Type", "application/json")
			resp, err := app.Test(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			reply, _ := io.ReadAll(resp.Body)
			return resp.StatusCode, string(reply)
		}
		for field := range limits {
			if status, reply := send(field); status != http.StatusBadRequest || !strings.Contains(reply, field+" exceeds max length") {
				t.Fatalf("%s with %s above its limit: %d %s", tc.method, field, status, reply)
			}
		}
		if status, reply := send(""); status != http.StatusOK {
			t.Fatalf("%s with every field at its limit: %d %s", tc.method, status, reply)
		}
		row := db.GroupList.Query().OnlyX(t.Context())
		for field, stored := range map[string]*string{"name": &row.Name, "groupInfo": &row.GroupInfo, "detail": &row.Detail, "avatar": row.Avatar, "bg": row.Bg, "url": row.URL} {
			if stored == nil || *stored != text(field, limits[field]) {
				t.Fatalf("%s did not store %s unchanged", tc.method, field)
			}
		}
		path = "/" + strconv.Itoa(groupID) + "/items/" + strconv.Itoa(row.ID)
	}
}

func TestParseAdminFriendLinkPayload(t *testing.T) {
	app := fiber.New()
	app.Post("/", func(c fiber.Ctx) error {
		payload, err := parseAdminFriendLinkPayload(c)
		if err != nil {
			if fiberErr, ok := err.(*fiber.Error); ok {
				return c.Status(fiberErr.Code).SendString(fiberErr.Message)
			}
			return c.SendStatus(fiber.StatusBadRequest)
		}
		return c.SendString(payload.Name + "|" + payload.Description + "|" + payload.Avatar + "|" + payload.URL + "|" + strings.Join(payload.Tags, ","))
	})

	t.Run("valid payload", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"友情链接","description":"desc","avatar":"a.png","url":"https://example.com","tags":[" tech ","","tech","go"]}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusOK {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusOK)
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("io.ReadAll returned error: %v", err)
		}
		if string(body) != "友情链接|desc|a.png|https://example.com|tech,go" {
			t.Fatalf("response body = %q", string(body))
		}
	})

	t.Run("missing name", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"description":"desc","url":"https://example.com"}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusBadRequest {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusBadRequest)
		}
	})
	for _, tc := range []struct {
		name, encoding, body string
		want                 int
	}{
		{"compressed", "gzip", "fixture", http.StatusUnsupportedMediaType},
		{"oversized", "identity", strings.Repeat(" ", FriendLinkBodyLimit+1), http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Content-Encoding", tc.encoding)
			resp, err := app.Test(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.want)
			}
		})
	}
}

func TestParseAdminFriendGroupPayload(t *testing.T) {
	app := fiber.New()
	app.Post("/", func(c fiber.Ctx) error {
		payload, err := parseAdminFriendGroupPayload(c)
		if err != nil {
			if fiberErr, ok := err.(*fiber.Error); ok {
				return c.Status(fiberErr.Code).SendString(fiberErr.Message)
			}
			return c.SendStatus(fiber.StatusBadRequest)
		}
		return c.SendString(payload.Group)
	})

	t.Run("valid payload", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"group":"  工具站  "}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusOK {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusOK)
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("io.ReadAll returned error: %v", err)
		}
		if string(body) != "工具站" {
			t.Fatalf("response body = %q, want 工具站", string(body))
		}
	})

	t.Run("empty group", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"group":" "}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusBadRequest {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusBadRequest)
		}
	})

	t.Run("accept name alias", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"  推荐群聊  "}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusOK {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusOK)
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("io.ReadAll returned error: %v", err)
		}
		if string(body) != "推荐群聊" {
			t.Fatalf("response body = %q, want 推荐群聊", string(body))
		}
	})

	t.Run("unicode rune limit", func(t *testing.T) {
		validGroup := strings.Repeat("你", 64)
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"group":"`+validGroup+`"}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusOK {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusOK)
		}

		invalidGroup := strings.Repeat("你", 65)
		req = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"group":"`+invalidGroup+`"}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err = app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusBadRequest {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusBadRequest)
		}
	})
}

func TestParseAdminFriendGroupItemPayload(t *testing.T) {
	app := fiber.New()
	app.Post("/", func(c fiber.Ctx) error {
		payload, err := parseAdminFriendGroupItemPayload(c)
		if err != nil {
			if fiberErr, ok := err.(*fiber.Error); ok {
				return c.Status(fiberErr.Code).SendString(fiberErr.Message)
			}
			return c.SendStatus(fiber.StatusBadRequest)
		}

		avatar := "-"
		bg := "-"
		if payload.Avatar != nil {
			avatar = *payload.Avatar
		}
		if payload.Bg != nil {
			bg = *payload.Bg
		}
		return c.SendString(payload.Name + "|" + avatar + "|" + bg + "|" + payload.GroupInfo + "|" + payload.Detail)
	})

	t.Run("valid payload", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"A","avatar":"  aa.png ","bg":"", "groupInfo":"GI","detail":"detail"}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusOK {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusOK)
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("io.ReadAll returned error: %v", err)
		}
		if string(body) != "A|aa.png||GI|detail" {
			t.Fatalf("response body = %q, want %q", string(body), "A|aa.png||GI|detail")
		}
	})

	t.Run("missing required", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"A","groupInfo":"","detail":"detail"}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusBadRequest {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusBadRequest)
		}
	})

	t.Run("accept snake and description aliases", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"A","group_info":"GI","description":"detail"}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusOK {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusOK)
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("io.ReadAll returned error: %v", err)
		}
		if string(body) != "A|-|-|GI|detail" {
			t.Fatalf("response body = %q, want %q", string(body), "A|-|-|GI|detail")
		}
	})
}
