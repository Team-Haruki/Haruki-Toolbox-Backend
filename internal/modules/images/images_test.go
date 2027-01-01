package images

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/gofiber/fiber/v3"
)

const avatarName = "0b9ad3a4-6f0c-4c52-9a56-3f3a3a1f7c11.png"

var picture = bytes.Repeat([]byte("picture "), 40_000)

func write(t *testing.T, parts ...string) {
	t.Helper()
	name := filepath.Join(parts...)
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, picture, 0o644); err != nil {
		t.Fatal(err)
	}
}

func newApp(t *testing.T) (*fiber.App, string, string) {
	t.Helper()
	avatars, static := t.TempDir(), t.TempDir()
	write(t, avatars, avatarName)
	write(t, avatars, "notes.png")
	write(t, avatars, ".pending-avatar-deletions", avatarName)
	write(t, static, "friend-links", "friend.jpg")
	write(t, static, "friend-links", "page.html")
	write(t, static, "friend-links", "drawing.svg")
	write(t, static, "friend-links", ".hidden.png")
	write(t, static, "sekai-toolbox", "static_images", "card", "star.webp")
	write(t, static, "sekai-toolbox", "static_images", ".hidden", "star.png")
	write(t, static, "sekai-toolbox", "other.png")
	write(t, static, "private.png")
	if err := os.Mkdir(filepath.Join(static, "friend-links", "folder.png"), 0o755); err != nil {
		t.Fatal(err)
	}
	return serve(Config{AvatarDirectory: avatars, StaticDirectory: static}), avatars, static
}

func serve(config Config) *fiber.App {
	app := fiber.New()
	RegisterRoutes(&harukiAPIHelper.HarukiToolboxRouterHelpers{Router: app}, config)
	return app
}

func get(t *testing.T, app *fiber.App, method, target string, headers ...string) (*http.Response, []byte) {
	t.Helper()
	request := httptest.NewRequest(method, target, nil)
	for i := 0; i < len(headers); i += 2 {
		request.Header.Set(headers[i], headers[i+1])
	}
	response, err := app.Test(request)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	return response, body
}

func TestPicturesAreServed(t *testing.T) {
	app, _, _ := newApp(t)
	for target, contentType := range map[string]string{
		"/avatars/" + avatarName:                      "image/png",
		"/friend-links/friend.jpg":                    "image/jpeg",
		"/sekai-toolbox/static_images/card/star.webp": "image/webp",
	} {
		response, body := get(t, app, http.MethodGet, target)
		if response.StatusCode != http.StatusOK || !bytes.Equal(body, picture) {
			t.Fatalf("%s: %d with %d bytes", target, response.StatusCode, len(body))
		}
		for name, want := range map[string]string{
			"Content-Type":            contentType,
			"Cache-Control":           "public, max-age=86400",
			"X-Content-Type-Options":  "nosniff",
			"Content-Security-Policy": "default-src 'none'; sandbox",
		} {
			if got := response.Header.Get(name); got != want {
				t.Errorf("%s: %s is %q, want %q", target, name, got, want)
			}
		}

		response, body = get(t, app, http.MethodHead, target)
		if response.StatusCode != http.StatusOK || len(body) != 0 || response.ContentLength != int64(len(picture)) {
			t.Errorf("HEAD %s: %d, %d bytes, length %d", target, response.StatusCode, len(body), response.ContentLength)
		}
	}
}

func TestPictureThatIsKnownIsNotSentAgain(t *testing.T) {
	app, avatars, _ := newApp(t)
	target := "/avatars/" + avatarName
	first, _ := get(t, app, http.MethodGet, target)
	etag := first.Header.Get("ETag")
	if etag == "" {
		t.Fatal("no ETag")
	}
	response, body := get(t, app, http.MethodGet, target, "If-None-Match", etag)
	if response.StatusCode != http.StatusNotModified || len(body) != 0 || response.Header.Get("Cache-Control") != cacheControl {
		t.Errorf("same picture: %d with %d bytes, %v", response.StatusCode, len(body), response.Header)
	}
	if err := os.WriteFile(filepath.Join(avatars, avatarName), []byte("another"), 0o644); err != nil {
		t.Fatal(err)
	}
	if response, body := get(t, app, http.MethodGet, target, "If-None-Match", etag); response.StatusCode != http.StatusOK || string(body) != "another" {
		t.Errorf("another picture: %d %q", response.StatusCode, body)
	}
}

func TestNothingElseIsServed(t *testing.T) {
	app, _, static := newApp(t)
	outside := filepath.Join(t.TempDir(), "secret.png")
	if err := os.WriteFile(outside, picture, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(static, "friend-links", "link.png")); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{
		"/avatars/notes.png",
		"/avatars/" + strings.ToUpper(avatarName),
		"/avatars/.pending-avatar-deletions",
		"/avatars/.pending-avatar-deletions/" + avatarName,
		"/avatars/",
		"/avatars/1b9ad3a4-6f0c-4c52-9a56-3f3a3a1f7c11.png",
		"/friend-links/page.html",
		"/friend-links/drawing.svg",
		"/friend-links/.hidden.png",
		"/friend-links/folder.png",
		"/friend-links/missing.png",
		"/friend-links/..%2fprivate.png",
		"/friend-links/%2e%2e%2fprivate.png",
		"/friend-links/" + strings.Repeat("a", 300) + ".png",
		"/sekai-toolbox/other.png",
		"/sekai-toolbox/static_images/",
		"/sekai-toolbox/static_images/.hidden/star.png",
		"/sekai-toolbox/static_images/card",
		"/sekai-toolbox/static_images/card/star.webp/more.png",
		"/sekai-toolbox/static_images/../other.png",
		"/sekai-toolbox/static_images/../../private.png",
		"/sekai-toolbox/static_images/..%2f..%2fprivate.png",
		"/sekai-toolbox/static_images//private.png",
		"/private.png",
	} {
		if response, body := get(t, app, http.MethodGet, target); response.StatusCode != http.StatusNotFound || bytes.Contains(body, picture[:16]) {
			t.Errorf("%s: %d with %d bytes", target, response.StatusCode, len(body))
		}
	}
	if response, body := get(t, app, http.MethodGet, "/friend-links/link.png"); response.StatusCode == http.StatusOK || bytes.Contains(body, picture[:16]) {
		t.Errorf("a link that leads out of the directory: %d with %d bytes", response.StatusCode, len(body))
	}
}

func TestNoDirectoryNoPictures(t *testing.T) {
	t.Chdir(t.TempDir())
	write(t, avatarName)
	write(t, "friend-links", "friend.jpg")
	app := serve(Config{})
	for _, target := range []string{"/avatars/" + avatarName, "/friend-links/friend.jpg", "/sekai-toolbox/static_images/a.png"} {
		if response, _ := get(t, app, http.MethodGet, target); response.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %d", target, response.StatusCode)
		}
	}
}
