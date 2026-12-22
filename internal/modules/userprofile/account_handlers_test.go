package userprofile

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	json "encoding/json/v2"
	"entgo.io/ent"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiDatabase "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"

	"github.com/gofiber/fiber/v3"
	_ "github.com/mattn/go-sqlite3"
)

func newProfileTestDB(t *testing.T) *postgresql.Client {
	t.Helper()
	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared&_fk=1", strings.ReplaceAll(t.Name(), "/", "-"))
	db := enttest.Open(t, "sqlite3", dsn)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func createProfileTestUser(t *testing.T, db *postgresql.Client, id string, avatarPath string, kratosID string) {
	t.Helper()
	create := db.User.Create().SetID(id).SetName(id).SetEmail(id + "@example.com")
	if avatarPath != "" {
		create = create.SetAvatarPath(avatarPath)
	}
	if kratosID != "" {
		create = create.SetKratosIdentityID(kratosID)
	}
	if _, err := create.Save(context.Background()); err != nil {
		t.Fatalf("create user %s: %v", id, err)
	}
}

type profileTestResponse struct {
	Status      int    `json:"status"`
	Message     string `json:"message"`
	UpdatedData *struct {
		AvatarPath *string `json:"avatarPath"`
	} `json:"updatedData"`
}

// runAsUser sends body to handler with userID set the way the session
// middleware sets it.
func runAsUser(t *testing.T, handler fiber.Handler, userID string, body string) (int, profileTestResponse) {
	t.Helper()
	app := fiber.New()
	app.Put("/", func(c fiber.Ctx) error {
		if userID != "" {
			c.Locals("userID", userID)
		}
		return handler(c)
	})
	req := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var decoded profileTestResponse
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode %q: %v", raw, err)
	}
	return resp.StatusCode, decoded
}

func encodePNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// pngHeaderWithSize forges a PNG whose IHDR claims w x h; DecodeConfig only
// reads the header, so no large image needs to be built.
func pngHeaderWithSize(t *testing.T, w, h uint32) []byte {
	t.Helper()
	data := encodePNG(t, 1, 1)
	// IHDR: type at 12..16, width/height at 16..24, CRC over 12..29 at 29..33.
	binary.BigEndian.PutUint32(data[16:20], w)
	binary.BigEndian.PutUint32(data[20:24], h)
	binary.BigEndian.PutUint32(data[29:33], crc32.ChecksumIEEE(data[12:29]))
	return data
}

func avatarPayload(data []byte) string {
	return `{"avatarBase64":"data:image/png;base64,` + base64.StdEncoding.EncodeToString(data) + `"}`
}

func TestHandleUpdateProfileReplacesAvatar(t *testing.T) {
	db := newProfileTestDB(t)
	dir := t.TempDir()
	oldAvatar := filepath.Join(dir, "old.png")
	if err := os.WriteFile(oldAvatar, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	createProfileTestUser(t, db, "u-1", "old.png", "")
	helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{DBManager: &harukiDatabase.HarukiToolboxDBManager{DB: db}}
	cfg := NewConfig(ConfigOptions{AvatarSaveDir: dir, AvatarBaseURL: "https://cdn.example/"})

	status, resp := runAsUser(t, handleUpdateProfile(helper, cfg), "u-1", avatarPayload(encodePNG(t, 2, 2)))
	if status != fiber.StatusOK || resp.Message != "profile updated" {
		t.Fatalf("status = %d, response = %+v", status, resp)
	}
	if resp.UpdatedData == nil || resp.UpdatedData.AvatarPath == nil ||
		!strings.HasPrefix(*resp.UpdatedData.AvatarPath, "https://cdn.example/avatars/") ||
		!strings.HasSuffix(*resp.UpdatedData.AvatarPath, ".png") {
		t.Fatalf("avatar URL = %+v", resp.UpdatedData)
	}
	user, err := db.User.Get(context.Background(), "u-1")
	if err != nil || user.AvatarPath == nil {
		t.Fatalf("user after update: %+v, %v", user, err)
	}
	if !strings.HasSuffix(*resp.UpdatedData.AvatarPath, "/"+*user.AvatarPath) {
		t.Fatalf("stored avatar %q does not match URL %q", *user.AvatarPath, *resp.UpdatedData.AvatarPath)
	}
	if _, err := os.Stat(filepath.Join(dir, *user.AvatarPath)); err != nil {
		t.Fatalf("new avatar not saved: %v", err)
	}
	if _, err := os.Stat(oldAvatar); !os.IsNotExist(err) {
		t.Fatalf("old avatar still present: %v", err)
	}
}

func TestHandleUpdateProfileRejectsBadInput(t *testing.T) {
	db := newProfileTestDB(t)
	createProfileTestUser(t, db, "u-1", "", "")
	helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{DBManager: &harukiDatabase.HarukiToolboxDBManager{DB: db}}
	dir := t.TempDir()
	cfg := NewConfig(ConfigOptions{AvatarSaveDir: dir})
	handler := handleUpdateProfile(helper, cfg)

	tests := []struct {
		name, userID, body string
		wantStatus         int
		wantMessage        string
	}{
		{"no session", "", `{}`, fiber.StatusUnauthorized, "user not authenticated"},
		{"malformed json", "u-1", `{`, fiber.StatusBadRequest, "Invalid request payload"},
		{"no fields", "u-1", `{}`, fiber.StatusBadRequest, "No profile fields to update"},
		{"unknown user", "u-missing", avatarPayload(encodePNG(t, 1, 1)), fiber.StatusUnauthorized, "invalid user session"},
		{"bad base64", "u-1", `{"avatarBase64":"%%%"}`, fiber.StatusBadRequest, "Invalid base64 avatar data"},
		{"too many bytes", "u-1", avatarPayload(make([]byte, 2*1024*1024+1)), fiber.StatusBadRequest, "Avatar image is too large (max 2MB)"},
		{"not an image", "u-1", avatarPayload([]byte("plain text, not an image")), fiber.StatusBadRequest, "Unsupported image format. Allowed: PNG, JPEG, GIF, WebP"},
		{"corrupt png", "u-1", avatarPayload(append([]byte("\x89PNG\r\n\x1a\n"), 0, 0)), fiber.StatusBadRequest, "Invalid or corrupted image data"},
		{"too many pixels", "u-1", avatarPayload(pngHeaderWithSize(t, 4097, 4096)), fiber.StatusBadRequest, "Avatar image dimensions are too large"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			status, resp := runAsUser(t, handler, tc.userID, tc.body)
			if status != tc.wantStatus || resp.Message != tc.wantMessage {
				t.Fatalf("got %d %q, want %d %q", status, resp.Message, tc.wantStatus, tc.wantMessage)
			}
		})
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("rejected uploads left files behind: %v, %v", entries, err)
	}
	user, err := db.User.Get(context.Background(), "u-1")
	if err != nil || user.AvatarPath != nil {
		t.Fatalf("rejected uploads changed the avatar: %+v, %v", user.AvatarPath, err)
	}
}

func TestHandleUpdateProfileStorageFailures(t *testing.T) {
	png := avatarPayload(encodePNG(t, 1, 1))

	t.Run("no avatar dir", func(t *testing.T) {
		db := newProfileTestDB(t)
		createProfileTestUser(t, db, "u-1", "", "")
		helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{DBManager: &harukiDatabase.HarukiToolboxDBManager{DB: db}}
		status, resp := runAsUser(t, handleUpdateProfile(helper, NewConfig(ConfigOptions{})), "u-1", png)
		if status != fiber.StatusInternalServerError || resp.Message != "Failed to save avatar" {
			t.Fatalf("got %d %q", status, resp.Message)
		}
	})

	t.Run("avatar dir is a file", func(t *testing.T) {
		db := newProfileTestDB(t)
		createProfileTestUser(t, db, "u-1", "", "")
		helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{DBManager: &harukiDatabase.HarukiToolboxDBManager{DB: db}}
		file := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(file, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		status, resp := runAsUser(t, handleUpdateProfile(helper, NewConfig(ConfigOptions{AvatarSaveDir: file})), "u-1", png)
		if status != fiber.StatusInternalServerError || resp.Message != "Failed to save avatar" {
			t.Fatalf("got %d %q", status, resp.Message)
		}
	})

	t.Run("database closed", func(t *testing.T) {
		db := newProfileTestDB(t)
		createProfileTestUser(t, db, "u-1", "", "")
		_ = db.Close()
		helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{DBManager: &harukiDatabase.HarukiToolboxDBManager{DB: db}}
		dir := t.TempDir()
		status, resp := runAsUser(t, handleUpdateProfile(helper, NewConfig(ConfigOptions{AvatarSaveDir: dir})), "u-1", png)
		if status != fiber.StatusInternalServerError || resp.Message != "Failed to update profile" {
			t.Fatalf("got %d %q", status, resp.Message)
		}
	})
}

func TestProfileBodyLimitsAndConcurrentAvatarChange(t *testing.T) {
	db := newProfileTestDB(t)
	createProfileTestUser(t, db, "owner", "original.png", "")
	dir := t.TempDir()
	helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{DBManager: &harukiDatabase.HarukiToolboxDBManager{DB: db}}
	handler := handleUpdateProfile(helper, NewConfig(ConfigOptions{AvatarSaveDir: dir}))
	app := fiber.New(fiber.Config{BodyLimit: 4 << 20})
	app.Put("/", func(c fiber.Ctx) error {
		c.Locals("userID", "owner")
		return handler(c)
	})
	for _, tc := range []struct {
		body, encoding string
		status         int
	}{
		{"{}", "gzip", http.StatusUnsupportedMediaType},
		{strings.Repeat(" ", (3<<20)+1), "", http.StatusRequestEntityTooLarge},
		{`{"avatarBase64":"` + strings.Repeat("A", base64.StdEncoding.EncodedLen(2<<20)+4) + `"}`, "", http.StatusBadRequest},
	} {
		req := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Content-Encoding", tc.encoding)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.status {
			t.Fatalf("invalid representation returned %d, want %d", resp.StatusCode, tc.status)
		}
	}
	db.User.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
			if m.Op() == ent.OpUpdate {
				if err := db.User.UpdateOneID("owner").SetAvatarPath("newer.png").Exec(ctx); err != nil {
					return nil, err
				}
			}
			return next.Mutate(ctx, m)
		})
	})
	status, response := runAsUser(t, handler, "owner", avatarPayload(encodePNG(t, 1, 1)))
	if status != http.StatusConflict || !strings.Contains(response.Message, "Avatar changed") {
		t.Fatalf("concurrent update returned %d %q", status, response.Message)
	}
	avatar := db.User.GetX(t.Context(), "owner").AvatarPath
	files, err := os.ReadDir(dir)
	if avatar == nil || *avatar != "newer.png" || err != nil || len(files) != 0 {
		t.Fatalf("conflicting update replaced the newer avatar or left a file: %v", err)
	}
}
