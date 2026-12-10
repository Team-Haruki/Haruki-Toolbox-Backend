package userplaylists

import (
	"bytes"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	userCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/jsoncodec"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/playlist"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/playlistitem"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
	"github.com/alicebob/miniredis/v2"
	"github.com/gofiber/fiber/v3"
	_ "github.com/mattn/go-sqlite3"
	goredis "github.com/redis/go-redis/v9"
)

const (
	alice = "alice"
	bob   = "bob"
)

type fixture struct {
	t      *testing.T
	app    *fiber.App
	db     *postgresql.Client
	helper *api.HarukiToolboxRouterHelpers
	cache  *miniredis.Miniredis
}

// newFixture serves the playlist routes the way RegisterUserPlaylistRoutes
// does, with the session replaced by an X-Test-User header.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	db := enttest.Open(t, "sqlite3", "file:"+strings.ReplaceAll(t.Name(), "/", "-")+"?mode=memory&cache=shared&_fk=1")
	t.Cleanup(func() { _ = db.Close() })
	for _, id := range []string{alice, bob} {
		db.User.Create().SetID(id).SetName(id).SetEmail(id + "@example.test").ExecX(t.Context())
	}
	cache := miniredis.RunT(t)
	rdb := goredis.NewClient(&goredis.Options{Addr: cache.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	helper := &api.HarukiToolboxRouterHelpers{DBManager: &database.HarukiToolboxDBManager{
		DB:    db,
		Redis: &harukiRedis.HarukiRedisManager{Redis: rdb},
	}}
	app := fiber.New(fiber.Config{JSONEncoder: jsoncodec.Marshal, JSONDecoder: jsoncodec.Unmarshal})
	group := app.Group("/api/user/:toolbox_user_id/playlists",
		func(c fiber.Ctx) error {
			if user := c.Get("X-Test-User"); user != "" {
				c.Locals("userID", user)
			}
			return c.Next()
		},
		userCoreModule.RequireSelfUserParam("toolbox_user_id"),
	)
	registerPlaylistRoutes(group, helper)
	return &fixture{t: t, app: app, db: db, helper: helper, cache: cache}
}

type reply struct {
	Code    int
	Header  http.Header
	Raw     string
	Status  int            `json:"status"`
	Message string         `json:"message"`
	Data    jsontext.Value `json:"updatedData"`
}

// call sends a request as user to that user's own playlist routes. A string
// body is sent as is; any other non-nil body is encoded as JSON.
func (f *fixture) call(user, method, path string, body any) reply {
	f.t.Helper()
	var reader io.Reader
	switch value := body.(type) {
	case nil:
	case string:
		reader = strings.NewReader(value)
	default:
		encoded, err := json.Marshal(value)
		if err != nil {
			f.t.Fatal(err)
		}
		reader = bytes.NewReader(encoded)
	}
	req := httptest.NewRequest(method, "/api/user/"+user+"/playlists"+path, reader)
	req.Header.Set("X-Test-User", user)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return f.send(req)
}

func (f *fixture) send(req *http.Request) reply {
	f.t.Helper()
	resp, err := f.app.Test(req, fiber.TestConfig{Timeout: 30 * time.Second})
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		f.t.Fatal(err)
	}
	out := reply{Code: resp.StatusCode, Header: resp.Header, Raw: string(raw)}
	if err := json.Unmarshal(raw, &out); err != nil {
		f.t.Fatalf("%s %s: response is not an envelope: %v: %s", req.Method, req.URL.Path, err, raw)
	}
	if out.Status != out.Code {
		f.t.Fatalf("%s %s: envelope status %d differs from HTTP status %d", req.Method, req.URL.Path, out.Status, out.Code)
	}
	return out
}

func (r reply) want(t *testing.T, code int, message string) reply {
	t.Helper()
	if r.Code != code || (message != "" && r.Message != message) {
		t.Fatalf("got %d %q, want %d %q: %s", r.Code, r.Message, code, message, r.Raw)
	}
	return r
}

func decode[T any](t *testing.T, r reply) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(r.Data, &out); err != nil {
		t.Fatalf("decode updatedData: %v: %s", err, r.Raw)
	}
	return out
}

func song(musicID int) map[string]any {
	return map[string]any{"musicId": musicID, "region": "jp"}
}

func songs(musicIDs ...int) []map[string]any {
	out := make([]map[string]any, len(musicIDs))
	for i, id := range musicIDs {
		out[i] = song(id)
	}
	return out
}

func sequence(first, count int) []int {
	out := make([]int, count)
	for i := range out {
		out[i] = first + i
	}
	return out
}

func musicIDs(items []playlistItem) []int {
	out := make([]int, len(items))
	for i, item := range items {
		out[i] = item.MusicID
	}
	return out
}

func (f *fixture) create(user, name string, ids ...int) playlistDetail {
	f.t.Helper()
	body := map[string]any{"name": name}
	if len(ids) > 0 {
		body["items"] = songs(ids...)
	}
	return decode[playlistDetail](f.t, f.call(user, http.MethodPost, "", body).want(f.t, http.StatusCreated, "playlist created"))
}

func (f *fixture) detail(user, pid string) playlistDetail {
	f.t.Helper()
	return decode[playlistDetail](f.t, f.call(user, http.MethodGet, "/"+pid, nil).want(f.t, http.StatusOK, ""))
}

func (f *fixture) list(user, query string) playlistListResponse {
	f.t.Helper()
	return decode[playlistListResponse](f.t, f.call(user, http.MethodGet, query, nil).want(f.t, http.StatusOK, ""))
}

func TestListAlwaysStartsWithTheOneFavoritesPlaylist(t *testing.T) {
	f := newFixture(t)
	first := f.list(alice, "")
	if first.Total != 1 || len(first.Items) != 1 {
		t.Fatalf("fresh list: %+v", first)
	}
	favorites := first.Items[0]
	if favorites.Kind != "favorites" || favorites.ItemCount != 0 || favorites.Revision != 1 || len(favorites.CoverItems) != 0 || favorites.ContainsMusic != nil {
		t.Fatalf("fresh favorites: %+v", favorites)
	}
	if !favorites.CreatedAt.Equal(favorites.UpdatedAt) || time.Since(favorites.CreatedAt) > time.Minute {
		t.Fatalf("fresh favorites timestamps: %v %v", favorites.CreatedAt, favorites.UpdatedAt)
	}
	if first.Limits != (playlistLimits{MaxPlaylists: 100, MaxItemsPerPlaylist: 1000}) {
		t.Fatalf("limits: %+v", first.Limits)
	}
	raw := f.call(alice, http.MethodGet, "", nil).Raw
	if !strings.Contains(raw, `"coverItems":[]`) || strings.Contains(raw, "containsMusic") {
		t.Fatalf("empty covers must be [] and containsMusic absent: %s", raw)
	}

	// A playlist dated before the favorites one still comes after it, and
	// before a playlist that was inserted earlier but is dated later.
	newer := f.create(alice, "newer")
	backdated := f.db.Playlist.Create().
		SetID("ffffffff-ffff-7fff-bfff-ffffffffffff").
		SetUserID(alice).
		SetName("backdated").
		SetCreatedAt(storedNow().Add(-time.Hour)).
		SaveX(t.Context())
	listed := f.list(alice, "")
	got := make([]string, len(listed.Items))
	for i, item := range listed.Items {
		got[i] = item.ID
	}
	if want := []string{favorites.ID, backdated.ID, newer.ID}; !slices.Equal(got, want) || listed.Total != 3 {
		t.Fatalf("order = %v, want %v", got, want)
	}
	if other := f.list(bob, ""); other.Total != 1 || other.Items[0].ID == favorites.ID {
		t.Fatalf("bob sees alice's playlists: %+v", other)
	}
}

func TestFavoritesAliasWorksOnEveryPlaylistEndpoint(t *testing.T) {
	f := newFixture(t)
	// The alias creates the playlist on first use, whichever endpoint that is.
	added := decode[addItemsResponse](t, f.call(alice, http.MethodPost, "/favorites/items", map[string]any{"items": songs(11, 12, 13)}).want(t, http.StatusOK, "playlist items added"))
	if added.Playlist.Kind != "favorites" || !slices.Equal(added.Added, []int{11, 12, 13}) || added.Playlist.ItemCount != 3 {
		t.Fatalf("add through alias: %+v", added)
	}
	id := added.Playlist.ID
	if got := f.detail(alice, "favorites"); got.ID != id || !slices.Equal(musicIDs(got.Items), []int{11, 12, 13}) {
		t.Fatalf("detail through alias: %+v", got)
	}
	if got := f.detail(alice, id); got.Kind != "favorites" {
		t.Fatalf("detail through id: %+v", got)
	}
	item := decode[playlistItem](t, f.call(alice, http.MethodPatch, "/favorites/items/12", map[string]any{"vocalId": 7}).want(t, http.StatusOK, "playlist item updated"))
	if item.VocalID == nil || *item.VocalID != 7 {
		t.Fatalf("pin through alias: %+v", item)
	}
	removed := decode[playlistSummary](t, f.call(alice, http.MethodDelete, "/favorites/items/11", nil).want(t, http.StatusOK, "playlist item removed"))
	if removed.ID != id || removed.ItemCount != 2 {
		t.Fatalf("remove through alias: %+v", removed)
	}
	reordered := decode[playlistDetail](t, f.call(alice, http.MethodPut, "/favorites/items/order", map[string]any{"revision": removed.Revision, "musicIds": []int{13, 12}}).want(t, http.StatusOK, "playlist reordered"))
	if reordered.ID != id || !slices.Equal(musicIDs(reordered.Items), []int{13, 12}) {
		t.Fatalf("reorder through alias: %+v", reordered)
	}

	// Renaming and deleting are refused through the alias and through the id.
	for _, pid := range []string{"favorites", id} {
		f.call(alice, http.MethodPatch, "/"+pid, map[string]any{"name": "mine"}).want(t, http.StatusBadRequest, "favorites playlist cannot be renamed")
		f.call(alice, http.MethodDelete, "/"+pid, nil).want(t, http.StatusBadRequest, "favorites playlist cannot be deleted")
	}
	if got := f.detail(alice, "favorites"); got.ID != id || got.Revision != reordered.Revision || len(got.Items) != 2 {
		t.Fatalf("favorites changed by a refused request: %+v", got)
	}
	// The alias is the caller's own playlist: bob's is a different one.
	if got := f.detail(bob, "favorites"); got.ID == id || len(got.Items) != 0 {
		t.Fatalf("bob's favorites: %+v", got)
	}
	// Refusing a rename through the alias does not create the playlist.
	f.db.Playlist.Delete().Where(playlist.UserIDEQ(bob)).ExecX(t.Context())
	f.call(bob, http.MethodPatch, "/favorites", map[string]any{"name": "mine"}).want(t, http.StatusBadRequest, "favorites playlist cannot be renamed")
	if n := f.db.Playlist.Query().Where(playlist.UserIDEQ(bob)).CountX(t.Context()); n != 0 {
		t.Fatalf("refused rename created %d playlist(s)", n)
	}
}

func TestFavoritesIsCreatedOnceUnderConcurrentFirstUse(t *testing.T) {
	f := newFixture(t)
	// One connection makes SQLite transactions queue the way the user row
	// lock makes them queue on PostgreSQL.
	f.db.SQLDB().SetMaxOpenConns(1)
	const workers = 12
	ids := make([]string, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			var r reply
			switch i % 3 {
			case 0:
				r = f.call(alice, http.MethodGet, "", nil)
				if r.Code == http.StatusOK {
					ids[i] = decode[playlistListResponse](t, r).Items[0].ID
				}
			case 1:
				r = f.call(alice, http.MethodGet, "/favorites", nil)
				if r.Code == http.StatusOK {
					ids[i] = decode[playlistDetail](t, r).ID
				}
			default:
				r = f.call(alice, http.MethodPost, "/favorites/items", map[string]any{"items": songs(100 + i)})
				if r.Code == http.StatusOK {
					ids[i] = decode[addItemsResponse](t, r).Playlist.ID
				}
			}
			if r.Code != http.StatusOK {
				t.Errorf("worker %d: %d %s", i, r.Code, r.Raw)
			}
		})
	}
	wg.Wait()
	if n := f.db.Playlist.Query().Where(playlist.UserIDEQ(alice), playlist.KindEQ(playlist.KindFavorites)).CountX(t.Context()); n != 1 {
		t.Fatalf("favorites playlists = %d, want 1", n)
	}
	for i, id := range ids {
		if id != ids[0] {
			t.Fatalf("worker %d saw favorites %q, worker 0 saw %q", i, id, ids[0])
		}
	}
	got := f.detail(alice, "favorites")
	if len(got.Items) != workers/3 || got.Revision != 1+workers/3 {
		t.Fatalf("concurrent appends: %d items at revision %d", len(got.Items), got.Revision)
	}
	positions := map[int]bool{}
	for _, item := range f.db.PlaylistItem.Query().Where(playlistitem.PlaylistIDEQ(got.ID)).AllX(t.Context()) {
		if positions[item.Position] {
			t.Fatalf("position %d used twice", item.Position)
		}
		positions[item.Position] = true
	}

	// The id is derived from the owner, so the primary key refuses a second
	// favorites playlist even if a writer skipped the lock.
	if got.ID != favoritesID(alice) || got.ID == favoritesID(bob) {
		t.Fatalf("favorites id %q is not derived from the owner", got.ID)
	}
	tx, err := f.db.Tx(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := createFavorites(t.Context(), tx, alice); !postgresql.IsConstraintError(err) {
		t.Fatalf("second favorites playlist: %v", err)
	}
}

func TestAnotherUsersPlaylistIsNotFoundOnEveryEndpoint(t *testing.T) {
	f := newFixture(t)
	owned := f.create(alice, "private", 1, 2, 3)
	before := f.detail(alice, owned.ID)

	pid := "/" + owned.ID
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, pid, nil},
		{http.MethodPatch, pid, map[string]any{"name": "taken"}},
		{http.MethodDelete, pid, nil},
		{http.MethodPost, pid + "/items", map[string]any{"items": songs(9)}},
		{http.MethodPatch, pid + "/items/1", map[string]any{"vocalId": 5}},
		{http.MethodDelete, pid + "/items/1", nil},
		{http.MethodPut, pid + "/items/order", map[string]any{"revision": before.Revision, "musicIds": []int{3, 2, 1}}},
	} {
		f.call(bob, tc.method, tc.path, tc.body).want(t, http.StatusNotFound, "playlist not found")
		// The same answer as for an id nobody has.
		missing := strings.Replace(tc.path, owned.ID, "01900000-0000-7000-8000-000000000000", 1)
		f.call(bob, tc.method, missing, tc.body).want(t, http.StatusNotFound, "playlist not found")
	}
	if listed := f.list(bob, "?musicId=1"); listed.Total != 1 || *listed.Items[0].ContainsMusic {
		t.Fatalf("bob's list leaks alice's playlist: %+v", listed)
	}
	after := f.detail(alice, owned.ID)
	if after.Revision != before.Revision || after.Name != "private" || !slices.Equal(musicIDs(after.Items), []int{1, 2, 3}) || after.Items[0].VocalID != nil {
		t.Fatalf("alice's playlist changed: %+v", after)
	}

	// The path names the caller: bob's session cannot use alice's path, and
	// no session gets nothing.
	req := httptest.NewRequest(http.MethodGet, "/api/user/"+alice+"/playlists"+pid, nil)
	req.Header.Set("X-Test-User", bob)
	f.send(req).want(t, http.StatusForbidden, "")
	f.send(httptest.NewRequest(http.MethodGet, "/api/user/"+alice+"/playlists", nil)).want(t, http.StatusUnauthorized, "")
}

func TestAddItemsSkipsSongsAlreadyInThePlaylist(t *testing.T) {
	f := newFixture(t)
	created := f.create(alice, "mix", 5, 6, 5)
	if !slices.Equal(musicIDs(created.Items), []int{5, 6}) || created.ItemCount != 2 || created.Revision != 1 {
		t.Fatalf("create keeps the first of a repeated song: %+v", created)
	}
	// What a create answers is what a later read answers, timestamps too:
	// they are cut to the precision PostgreSQL stores.
	stored := f.detail(alice, created.ID)
	for _, stamps := range [][2]time.Time{{created.CreatedAt, stored.CreatedAt}, {created.UpdatedAt, stored.UpdatedAt}, {created.Items[1].AddedAt, stored.Items[1].AddedAt}} {
		if !stamps[0].Equal(stamps[1]) || stamps[0].Nanosecond()%1000 != 0 || stamps[0].Location() != time.UTC {
			t.Fatalf("created %v, stored %v", stamps[0], stamps[1])
		}
	}
	path := "/" + created.ID + "/items"

	body := map[string]any{"items": []map[string]any{
		{"musicId": 6, "vocalId": 99, "region": "en"},
		{"musicId": 7, "vocalId": 70, "region": "tw"},
		{"musicId": 8, "vocalId": nil, "region": "kr"},
		{"musicId": 7, "vocalId": 71, "region": "cn"},
		{"musicId": 5, "region": "cn"},
	}}
	added := decode[addItemsResponse](t, f.call(alice, http.MethodPost, path, body).want(t, http.StatusOK, "playlist items added"))
	if !slices.Equal(added.Added, []int{7, 8}) || !slices.Equal(added.Skipped, []int{6, 5}) {
		t.Fatalf("added %v skipped %v", added.Added, added.Skipped)
	}
	if added.Playlist.ItemCount != 4 || added.Playlist.Revision != 2 {
		t.Fatalf("summary after add: %+v", added.Playlist)
	}
	got := f.detail(alice, created.ID)
	if !slices.Equal(musicIDs(got.Items), []int{5, 6, 7, 8}) {
		t.Fatalf("appended in request order: %v", musicIDs(got.Items))
	}
	// A skipped song keeps what was stored; an added one stores what was sent.
	if got.Items[1].VocalID != nil || got.Items[1].Region != "jp" {
		t.Fatalf("skipped song was rewritten: %+v", got.Items[1])
	}
	if got.Items[2].VocalID == nil || *got.Items[2].VocalID != 70 || got.Items[2].Region != "tw" || got.Items[3].VocalID != nil || got.Items[3].Region != "kr" {
		t.Fatalf("added songs: %+v %+v", got.Items[2], got.Items[3])
	}

	// Nothing new is not a change: the revision stays.
	again := decode[addItemsResponse](t, f.call(alice, http.MethodPost, path, map[string]any{"items": songs(8, 5)}).want(t, http.StatusOK, ""))
	if len(again.Added) != 0 || !slices.Equal(again.Skipped, []int{8, 5}) || again.Playlist.Revision != 2 {
		t.Fatalf("all skipped: %+v", again)
	}
	if raw := f.call(alice, http.MethodPost, path, map[string]any{"items": songs(8)}).Raw; !strings.Contains(raw, `"added":[]`) {
		t.Fatalf("an empty added list must be []: %s", raw)
	}
}

func TestPlaylistLimit(t *testing.T) {
	f := newFixture(t)
	// The favorites playlist counts, whether or not it was ever opened.
	for i := range MaxPlaylistsPerUser - 1 {
		f.create(alice, "playlist "+strconv.Itoa(i))
	}
	f.call(alice, http.MethodPost, "", map[string]any{"name": "one too many"}).want(t, http.StatusConflict, "playlist limit reached")
	listed := f.list(alice, "")
	if listed.Total != MaxPlaylistsPerUser || listed.Items[0].Kind != "favorites" {
		t.Fatalf("total = %d, first = %s", listed.Total, listed.Items[0].Kind)
	}
	f.call(alice, http.MethodDelete, "/"+listed.Items[1].ID, nil).want(t, http.StatusOK, "playlist deleted")
	f.create(alice, "fits again")
	f.create(bob, "bob has his own limit")
}

func TestItemLimit(t *testing.T) {
	f := newFixture(t)
	f.call(alice, http.MethodPost, "", map[string]any{"name": "too long", "items": songs(sequence(1, MaxItemsPerPlaylist+1)...)}).want(t, http.StatusBadRequest, "invalid playlist items")
	created := f.create(alice, "full", sequence(1, MaxItemsPerPlaylist-1)...)
	if created.ItemCount != MaxItemsPerPlaylist-1 {
		t.Fatalf("created with %d items", created.ItemCount)
	}
	path := "/" + created.ID + "/items"

	// One song fits and one does not: the whole request is refused.
	f.call(alice, http.MethodPost, path, map[string]any{"items": songs(5000, 5001)}).want(t, http.StatusConflict, "playlist item limit reached")
	if got := f.detail(alice, created.ID); got.ItemCount != MaxItemsPerPlaylist-1 || got.Revision != 1 {
		t.Fatalf("refused add wrote something: %d items at revision %d", got.ItemCount, got.Revision)
	}
	// Songs already there do not count against the limit.
	added := decode[addItemsResponse](t, f.call(alice, http.MethodPost, path, map[string]any{"items": songs(1, 2, 5000)}).want(t, http.StatusOK, ""))
	if !slices.Equal(added.Added, []int{5000}) || added.Playlist.ItemCount != MaxItemsPerPlaylist {
		t.Fatalf("filling the last slot: %+v", added)
	}
	f.call(alice, http.MethodPost, path, map[string]any{"items": songs(5001)}).want(t, http.StatusConflict, "playlist item limit reached")
	f.call(alice, http.MethodPost, path, map[string]any{"items": songs(3)}).want(t, http.StatusOK, "")
	f.call(alice, http.MethodPost, path, map[string]any{"items": songs(sequence(1, MaxItemsPerPlaylist+1)...)}).want(t, http.StatusBadRequest, "invalid playlist items")

	// A full playlist can still be reordered, and keeps every item.
	order := sequence(1, MaxItemsPerPlaylist-1)
	slices.Reverse(order)
	order = append(order, 5000)
	reordered := decode[playlistDetail](t, f.call(alice, http.MethodPut, "/"+created.ID+"/items/order", map[string]any{"revision": added.Playlist.Revision, "musicIds": order}).want(t, http.StatusOK, ""))
	if !slices.Equal(musicIDs(reordered.Items), order) {
		t.Fatal("full playlist was not reordered as asked")
	}
}

func TestReorderNeedsTheCurrentRevisionAndAPermutation(t *testing.T) {
	f := newFixture(t)
	created := f.create(alice, "ordered", 1, 2, 3, 4)
	path := "/" + created.ID + "/items/order"
	f.call(alice, http.MethodPatch, "/"+created.ID+"/items/3", map[string]any{"vocalId": 33}).want(t, http.StatusOK, "")
	before := f.detail(alice, created.ID)
	if before.Revision != 2 {
		t.Fatalf("revision after pinning a vocal = %d, want 2", before.Revision)
	}

	for name, body := range map[string]map[string]any{
		"stale revision":  {"revision": 1, "musicIds": []int{4, 3, 2, 1}},
		"future revision": {"revision": 3, "musicIds": []int{4, 3, 2, 1}},
		"missing song":    {"revision": 2, "musicIds": []int{4, 3, 2}},
		"unknown song":    {"revision": 2, "musicIds": []int{4, 3, 2, 9}},
		"extra song":      {"revision": 2, "musicIds": []int{4, 3, 2, 1, 9}},
		"repeated song":   {"revision": 2, "musicIds": []int{4, 3, 2, 2}},
		"empty":           {"revision": 2, "musicIds": []int{}},
	} {
		f.call(alice, http.MethodPut, path, body).want(t, http.StatusConflict, "playlist revision conflict")
		if got := f.detail(alice, created.ID); got.Revision != 2 || !slices.Equal(musicIDs(got.Items), []int{1, 2, 3, 4}) {
			t.Fatalf("%s changed the playlist: %+v", name, got)
		}
	}
	for name, body := range map[string]string{
		"no revision":      `{"musicIds":[4,3,2,1]}`,
		"zero revision":    `{"revision":0,"musicIds":[4,3,2,1]}`,
		"no musicIds":      `{"revision":2}`,
		"null musicIds":    `{"revision":2,"musicIds":null}`,
		"out of range id":  `{"revision":2,"musicIds":[4,3,2,10000000]}`,
		"fractional id":    `{"revision":2,"musicIds":[4,3,2,1.5]}`,
		"string revision":  `{"revision":"2","musicIds":[4,3,2,1]}`,
		"not an object":    `[4,3,2,1]`,
		"trailing content": `{"revision":2,"musicIds":[4,3,2,1]} {}`,
		"unknown key":      `{"revision":2,"musicIds":[4,3,2,1],"force":true}`,
	} {
		if r := f.call(alice, http.MethodPut, path, body); r.Code != http.StatusBadRequest || r.Message != "invalid playlist request" {
			t.Fatalf("%s: %d %q", name, r.Code, r.Message)
		}
	}

	reordered := decode[playlistDetail](t, f.call(alice, http.MethodPut, path, map[string]any{"revision": 2, "musicIds": []int{4, 3, 2, 1}}).want(t, http.StatusOK, "playlist reordered"))
	if reordered.Revision != 3 || !slices.Equal(musicIDs(reordered.Items), []int{4, 3, 2, 1}) {
		t.Fatalf("reordered: %+v", reordered)
	}
	if want := []coverItem{{4, "jp"}, {3, "jp"}, {2, "jp"}, {1, "jp"}}; !slices.Equal(reordered.CoverItems, want) {
		t.Fatalf("covers follow the order: %+v", reordered.CoverItems)
	}
	// Everything but the position survives.
	stored := f.detail(alice, created.ID)
	if stored.Revision != 3 || !slices.Equal(musicIDs(stored.Items), []int{4, 3, 2, 1}) {
		t.Fatalf("stored order: %+v", stored)
	}
	for _, item := range stored.Items {
		original := before.Items[item.MusicID-1]
		if !item.AddedAt.Equal(original.AddedAt) || item.Region != original.Region || (item.VocalID == nil) != (original.VocalID == nil) {
			t.Fatalf("reorder rewrote %+v, was %+v", item, original)
		}
	}
	if stored.Items[1].VocalID == nil || *stored.Items[1].VocalID != 33 {
		t.Fatalf("pinned vocal lost: %+v", stored.Items[1])
	}

	// The revision the first device held is now stale; the same order again
	// is not a change.
	f.call(alice, http.MethodPut, path, map[string]any{"revision": 2, "musicIds": []int{1, 2, 3, 4}}).want(t, http.StatusConflict, "playlist revision conflict")
	same := decode[playlistDetail](t, f.call(alice, http.MethodPut, path, map[string]any{"revision": 3, "musicIds": []int{4, 3, 2, 1}}).want(t, http.StatusOK, ""))
	if same.Revision != 3 {
		t.Fatalf("an unchanged order moved the revision to %d", same.Revision)
	}
	// New songs go after the reordered ones.
	f.call(alice, http.MethodPost, "/"+created.ID+"/items", map[string]any{"items": songs(5)}).want(t, http.StatusOK, "")
	if got := f.detail(alice, created.ID); !slices.Equal(musicIDs(got.Items), []int{4, 3, 2, 1, 5}) {
		t.Fatalf("append after reorder: %v", musicIDs(got.Items))
	}
	empty := f.create(alice, "empty")
	f.call(alice, http.MethodPut, "/"+empty.ID+"/items/order", map[string]any{"revision": 1, "musicIds": []int{}}).want(t, http.StatusOK, "")
}

func TestPlaylistNameValidation(t *testing.T) {
	f := newFixture(t)
	created := f.create(alice, "  trimmed \n")
	if created.Name != "trimmed" || created.Kind != "normal" {
		t.Fatalf("created: %+v", created)
	}
	path := "/" + created.ID
	longest := strings.Repeat("歌", 40)

	for name, body := range map[string]any{
		"empty":             map[string]any{"name": ""},
		"blank":             map[string]any{"name": " \t\n "},
		"missing":           map[string]any{},
		"null":              map[string]any{"name": nil},
		"41 characters":     map[string]any{"name": longest + "歌"},
		"control character": map[string]any{"name": "a\u0007b"},
		"line break inside": map[string]any{"name": "a\nb"},
		"NUL":               map[string]any{"name": "a\u0000b"},
	} {
		for _, r := range []reply{f.call(alice, http.MethodPost, "", body), f.call(alice, http.MethodPatch, path, body)} {
			if r.Code != http.StatusBadRequest || r.Message != "invalid playlist name" {
				t.Fatalf("%s: %d %q", name, r.Code, r.Message)
			}
		}
	}
	for _, body := range []string{`{"name":7}`, `{"name":["a"]}`, `{"name":"a","name":"b"}`, `{"name":"a"`, ``, "{\"name\":\"\xff\"}", `{"name":"a","kind":"favorites"}`, `{"Name":"a"}`} {
		f.call(alice, http.MethodPost, "", body).want(t, http.StatusBadRequest, "invalid playlist request")
		f.call(alice, http.MethodPatch, path, body).want(t, http.StatusBadRequest, "invalid playlist request")
	}
	if n := f.db.Playlist.Query().Where(playlist.UserIDEQ(alice), playlist.KindEQ(playlist.KindNormal)).CountX(t.Context()); n != 1 {
		t.Fatalf("refused names created playlists: %d", n)
	}

	// The limit counts characters, not bytes.
	renamed := decode[playlistSummary](t, f.call(alice, http.MethodPatch, path, map[string]any{"name": " " + longest + " "}).want(t, http.StatusOK, "playlist renamed"))
	if renamed.Name != longest || renamed.Revision != 2 || renamed.Kind != "normal" || renamed.ID != created.ID {
		t.Fatalf("renamed: %+v", renamed)
	}
	if !renamed.UpdatedAt.After(renamed.CreatedAt) && !renamed.UpdatedAt.Equal(renamed.CreatedAt) {
		t.Fatalf("updatedAt %v before createdAt %v", renamed.UpdatedAt, renamed.CreatedAt)
	}
	unchanged := decode[playlistSummary](t, f.call(alice, http.MethodPatch, path, map[string]any{"name": longest}).want(t, http.StatusOK, ""))
	if unchanged.Revision != 2 {
		t.Fatalf("the same name moved the revision to %d", unchanged.Revision)
	}
	emoji := decode[playlistSummary](t, f.call(alice, http.MethodPatch, path, map[string]any{"name": "夜 🌙 drive"}).want(t, http.StatusOK, ""))
	if emoji.Name != "夜 🌙 drive" || emoji.Revision != 3 {
		t.Fatalf("emoji name: %+v", emoji)
	}
	// Two playlists may share a name.
	f.create(alice, "夜 🌙 drive")
}

func TestListCarriesCountsCoversAndContainsMusic(t *testing.T) {
	f := newFixture(t)
	empty := f.create(alice, "empty")
	short := f.create(alice, "short", 21, 22)
	long := f.create(alice, "long", 31, 32, 33, 34, 35, 36)
	f.call(alice, http.MethodPost, "/favorites/items", map[string]any{"items": []map[string]any{{"musicId": 22, "region": "en"}}}).want(t, http.StatusOK, "")
	// Move the last songs of "long" to the front and drop one of the covers.
	f.call(alice, http.MethodPut, "/"+long.ID+"/items/order", map[string]any{"revision": 1, "musicIds": []int{36, 35, 31, 32, 33, 34}}).want(t, http.StatusOK, "")
	f.call(alice, http.MethodDelete, "/"+long.ID+"/items/35", nil).want(t, http.StatusOK, "")
	f.call(alice, http.MethodPost, "/"+long.ID+"/items", map[string]any{"items": songs(37)}).want(t, http.StatusOK, "")
	// Another user's playlist with the same songs must not count.
	f.create(bob, "bob", 21, 22, 31)

	listed := f.list(alice, "")
	if listed.Total != 4 {
		t.Fatalf("total = %d", listed.Total)
	}
	byID := map[string]playlistSummary{}
	for _, item := range listed.Items {
		if item.ContainsMusic != nil {
			t.Fatalf("containsMusic without musicId: %+v", item)
		}
		byID[item.ID] = item
	}
	favorites := listed.Items[0]
	for _, tc := range []struct {
		name   string
		got    playlistSummary
		count  int
		covers []coverItem
	}{
		{"favorites", favorites, 1, []coverItem{{22, "en"}}},
		{"empty", byID[empty.ID], 0, []coverItem{}},
		{"short", byID[short.ID], 2, []coverItem{{21, "jp"}, {22, "jp"}}},
		{"long", byID[long.ID], 6, []coverItem{{36, "jp"}, {31, "jp"}, {32, "jp"}, {33, "jp"}}},
	} {
		if tc.got.ItemCount != tc.count || !slices.Equal(tc.got.CoverItems, tc.covers) {
			t.Fatalf("%s: count %d covers %+v, want %d %+v", tc.name, tc.got.ItemCount, tc.got.CoverItems, tc.count, tc.covers)
		}
	}
	// The list and the detail agree.
	if got := f.detail(alice, long.ID); got.ItemCount != 6 || !slices.Equal(got.CoverItems, byID[long.ID].CoverItems) || got.Revision != byID[long.ID].Revision {
		t.Fatalf("detail disagrees with the list: %+v", got.playlistSummary)
	}

	for musicID, want := range map[int]map[string]bool{
		22: {favorites.ID: true, empty.ID: false, short.ID: true, long.ID: false},
		37: {favorites.ID: false, empty.ID: false, short.ID: false, long.ID: true},
		35: {favorites.ID: false, empty.ID: false, short.ID: false, long.ID: false},
	} {
		for _, item := range f.list(alice, "?musicId="+strconv.Itoa(musicID)).Items {
			if item.ContainsMusic == nil || *item.ContainsMusic != want[item.ID] {
				t.Fatalf("musicId %d: containsMusic of %q = %v, want %v", musicID, item.Name, item.ContainsMusic, want[item.ID])
			}
		}
	}
	for _, query := range []string{"?musicId=", "?musicId=0", "?musicId=abc", "?musicId=10000000", "?musicId=-3", "?musicId=1.0"} {
		f.call(alice, http.MethodGet, query, nil).want(t, http.StatusBadRequest, "invalid playlist request")
	}
}

func TestItemEndpoints(t *testing.T) {
	f := newFixture(t)
	created := f.create(alice, "items", 1, 2)
	items := "/" + created.ID + "/items"

	pinned := decode[playlistItem](t, f.call(alice, http.MethodPatch, items+"/1", map[string]any{"vocalId": 9_999_999}).want(t, http.StatusOK, "playlist item updated"))
	if pinned.MusicID != 1 || pinned.VocalID == nil || *pinned.VocalID != 9_999_999 || pinned.Region != "jp" || !pinned.AddedAt.Equal(created.Items[0].AddedAt) {
		t.Fatalf("pinned: %+v", pinned)
	}
	f.call(alice, http.MethodPatch, items+"/1", map[string]any{"vocalId": 9_999_999}).want(t, http.StatusOK, "")
	if got := f.detail(alice, created.ID); got.Revision != 2 {
		t.Fatalf("pinning the same vocal again moved the revision to %d", got.Revision)
	}
	unpinned := f.call(alice, http.MethodPatch, items+"/1", `{"vocalId":null}`).want(t, http.StatusOK, "")
	if got := decode[playlistItem](t, unpinned); got.VocalID != nil || !strings.Contains(unpinned.Raw, `"vocalId":null`) {
		t.Fatalf("unpinned: %s", unpinned.Raw)
	}
	if got := f.detail(alice, created.ID); got.Revision != 3 || got.Items[0].VocalID != nil {
		t.Fatalf("after unpinning: %+v", got)
	}
	for _, body := range []string{`{}`, `{"vocalID":3}`, `{"vocalId":3,"region":"en"}`, `{"vocalId":0}`, `{"vocalId":10000000}`, `{"vocalId":"3"}`, `{"vocalId":1.5}`, `{"vocalId":[3]}`, `null`} {
		f.call(alice, http.MethodPatch, items+"/1", body).want(t, http.StatusBadRequest, "invalid playlist request")
	}
	for _, id := range []string{"0", "abc", "10000000", "-1", "1.0"} {
		f.call(alice, http.MethodPatch, items+"/"+id, map[string]any{"vocalId": 3}).want(t, http.StatusBadRequest, "invalid playlist request")
		f.call(alice, http.MethodDelete, items+"/"+id, nil).want(t, http.StatusBadRequest, "invalid playlist request")
	}
	f.call(alice, http.MethodPatch, items+"/3", map[string]any{"vocalId": 3}).want(t, http.StatusNotFound, "playlist item not found")
	f.call(alice, http.MethodDelete, items+"/3", nil).want(t, http.StatusNotFound, "playlist item not found")

	removed := decode[playlistSummary](t, f.call(alice, http.MethodDelete, items+"/1", nil).want(t, http.StatusOK, "playlist item removed"))
	if removed.ItemCount != 1 || removed.Revision != 4 || !slices.Equal(removed.CoverItems, []coverItem{{2, "jp"}}) {
		t.Fatalf("removed: %+v", removed)
	}
	f.call(alice, http.MethodDelete, items+"/1", nil).want(t, http.StatusNotFound, "playlist item not found")
	if got := f.detail(alice, created.ID); got.Revision != 4 {
		t.Fatalf("a refused removal moved the revision to %d", got.Revision)
	}

	for name, entries := range map[string]string{
		"no items":         `{}`,
		"empty items":      `{"items":[]}`,
		"null items":       `{"items":null}`,
		"zero musicId":     `{"items":[{"musicId":0,"region":"jp"}]}`,
		"missing musicId":  `{"items":[{"region":"jp"}]}`,
		"large musicId":    `{"items":[{"musicId":10000000,"region":"jp"}]}`,
		"zero vocalId":     `{"items":[{"musicId":5,"vocalId":0,"region":"jp"}]}`,
		"large vocalId":    `{"items":[{"musicId":5,"vocalId":10000000,"region":"jp"}]}`,
		"missing region":   `{"items":[{"musicId":5}]}`,
		"unknown region":   `{"items":[{"musicId":5,"region":"us"}]}`,
		"uppercase region": `{"items":[{"musicId":5,"region":"JP"}]}`,
		"one bad entry":    `{"items":[{"musicId":5,"region":"jp"},{"musicId":6,"region":""}]}`,
	} {
		if r := f.call(alice, http.MethodPost, items, entries); r.Code != http.StatusBadRequest || r.Message != "invalid playlist items" {
			t.Fatalf("%s: %d %q", name, r.Code, r.Message)
		}
	}
	for name, entries := range map[string]string{
		"string musicId":   `{"items":[{"musicId":"5","region":"jp"}]}`,
		"items not a list": `{"items":{"musicId":5,"region":"jp"}}`,
		"entry not object": `{"items":[5]}`,
		"misspelled key":   `{"items":[{"musicId":5,"vocalID":3,"region":"jp"}]}`,
		"unknown key":      `{"items":[{"musicId":5,"region":"jp"}],"position":0}`,
	} {
		if r := f.call(alice, http.MethodPost, items, entries); r.Code != http.StatusBadRequest || r.Message != "invalid playlist request" {
			t.Fatalf("%s: %d %q", name, r.Code, r.Message)
		}
	}
	if got := f.detail(alice, created.ID); got.ItemCount != 1 || got.Revision != 4 {
		t.Fatalf("refused items were stored: %+v", got.playlistSummary)
	}

	f.call(alice, http.MethodDelete, "/"+created.ID, nil).want(t, http.StatusOK, "playlist deleted")
	f.call(alice, http.MethodGet, "/"+created.ID, nil).want(t, http.StatusNotFound, "playlist not found")
	f.call(alice, http.MethodDelete, "/"+created.ID, nil).want(t, http.StatusNotFound, "playlist not found")
	if n := f.db.PlaylistItem.Query().CountX(t.Context()); n != 0 {
		t.Fatalf("deleting a playlist left %d item(s)", n)
	}
	for _, pid := range []string{"/not-an-id", "/123", "/FAVORITES"} {
		f.call(alice, http.MethodGet, pid, nil).want(t, http.StatusNotFound, "playlist not found")
	}
}

func TestRequestBodyRules(t *testing.T) {
	f := newFixture(t)
	post := func(configure func(*http.Request), body string) reply {
		req := httptest.NewRequest(http.MethodPost, "/api/user/"+alice+"/playlists", strings.NewReader(body))
		req.Header.Set("X-Test-User", alice)
		req.Header.Set("Content-Type", "application/json")
		configure(req)
		return f.send(req)
	}
	post(func(*http.Request) {}, `{"name":"`+strings.Repeat(" ", requestBodyLimit)+`a"}`).want(t, http.StatusRequestEntityTooLarge, "playlist request too large")
	post(func(r *http.Request) { r.Header.Set("Content-Encoding", "gzip") }, `{"name":"a"}`).want(t, http.StatusBadRequest, "invalid playlist request")
	post(func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }, `{"name":"a"}`).want(t, http.StatusBadRequest, "invalid playlist request")
	post(func(r *http.Request) { r.Header.Del("Content-Type") }, `{"name":"a"}`).want(t, http.StatusBadRequest, "invalid playlist request")
	post(func(r *http.Request) { r.Header.Set("Content-Type", "application/json; charset=utf-8") }, `{"name":"a"}`).want(t, http.StatusCreated, "playlist created")
	if n := f.db.Playlist.Query().Where(playlist.KindEQ(playlist.KindNormal)).CountX(t.Context()); n != 1 {
		t.Fatalf("playlists created = %d, want 1", n)
	}
}

func TestWritesAreRateLimitedPerUser(t *testing.T) {
	f := newFixture(t)
	created := f.create(alice, "busy")
	path := "/" + created.ID + "/items"
	for i := 1; i < writeRateLimitMax; i++ {
		// Refused requests use the budget too.
		if r := f.call(alice, http.MethodDelete, path+"/1", nil); r.Code != http.StatusNotFound {
			t.Fatalf("write %d: %d %s", i+1, r.Code, r.Raw)
		}
	}
	limited := f.call(alice, http.MethodPost, path, map[string]any{"items": songs(1)}).want(t, http.StatusTooManyRequests, "too many playlist requests")
	if limited.Header.Get("Retry-After") != "60" {
		t.Fatalf("Retry-After = %q", limited.Header.Get("Retry-After"))
	}
	f.call(alice, http.MethodPost, "", map[string]any{"name": "also limited"}).want(t, http.StatusTooManyRequests, "")
	if got := f.detail(alice, created.ID); got.ItemCount != 0 {
		t.Fatal("a rate-limited write was applied")
	}
	// Reads and other users are not affected, and the window ends.
	f.list(alice, "")
	f.create(bob, "bob is not limited")
	f.cache.FastForward(writeRateLimitWindow + time.Second)
	f.call(alice, http.MethodPost, path, map[string]any{"items": songs(1)}).want(t, http.StatusOK, "")

	// The user id is not in the counter's key.
	for _, key := range f.cache.Keys() {
		if strings.Contains(key, alice) || strings.Contains(key, bob) {
			t.Fatalf("rate key exposes the user id: %s", key)
		}
	}

	// Without the counter writes are refused, reads still work.
	f.helper.DBManager.Redis = nil
	f.call(alice, http.MethodPost, path, map[string]any{"items": songs(2)}).want(t, http.StatusServiceUnavailable, "playlists temporarily unavailable")
	f.list(alice, "")
}

func TestDeletingTheUserRemovesTheirPlaylists(t *testing.T) {
	f := newFixture(t)
	f.create(alice, "gone", 1, 2, 3)
	f.call(alice, http.MethodPost, "/favorites/items", map[string]any{"items": songs(4)}).want(t, http.StatusOK, "")
	kept := f.create(bob, "kept", 1)
	f.db.User.DeleteOneID(alice).ExecX(t.Context())
	if n := f.db.Playlist.Query().Where(playlist.UserIDEQ(alice)).CountX(t.Context()); n != 0 {
		t.Fatalf("%d playlist(s) outlived their owner", n)
	}
	if n := f.db.PlaylistItem.Query().CountX(t.Context()); n != 1 {
		t.Fatalf("items left = %d, want bob's 1", n)
	}
	if got := f.detail(bob, kept.ID); got.ItemCount != 1 {
		t.Fatalf("bob's playlist: %+v", got)
	}
}

func TestPlaylistNameAndIDParsing(t *testing.T) {
	for raw, want := range map[string]string{
		"a":                        "a",
		"  two words  ":            "two words",
		strings.Repeat("a", 40):    strings.Repeat("a", 40),
		strings.Repeat("😀", 40):    strings.Repeat("😀", 40),
		"\u3000全角スペース\u3000":       "全角スペース",
		strings.Repeat("a", 41):    "",
		"":                         "",
		"\u200b":                   "\u200b",
		"tab\tinside":              "",
		"del\u007f":                "",
		"c1\u0085control":          "",
		"\xff":                     "",
		fmt.Sprintf("%41s", "pad"): "pad",
	} {
		got, ok := normalizePlaylistName(raw)
		if ok != (want != "") || got != want {
			t.Errorf("normalizePlaylistName(%q) = %q, %v; want %q", raw, got, ok, want)
		}
	}
	for raw, want := range map[string]playlistRef{
		"favorites":                            {favorites: true},
		"0190a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b": {id: "0190a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b"},
		"0190A1B2-C3D4-7E5F-8A9B-0C1D2E3F4A5B": {id: "0190a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b"},
	} {
		if got, ok := parsePlaylistRef(raw); !ok || got != want {
			t.Errorf("parsePlaylistRef(%q) = %+v, %v", raw, got, ok)
		}
	}
	for _, raw := range []string{"", "Favorites", "1", "0190a1b2", "favorites/", "0190a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b0"} {
		if got, ok := parsePlaylistRef(raw); ok {
			t.Errorf("parsePlaylistRef(%q) = %+v, want refused", raw, got)
		}
	}
}
