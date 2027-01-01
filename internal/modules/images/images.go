// Package images serves the pictures that are kept as files: uploaded avatars,
// the pictures of friend links and the icons of the Toolbox pages. They are the
// same for every visitor.
package images

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"syscall"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/avatar"
	"github.com/gofiber/fiber/v3"
)

const (
	friendLinkDirectory = "friend-links"
	iconDirectory       = "sekai-toolbox/static_images"

	// A new avatar gets a new name, so this only delays how soon a picture that
	// was deleted or replaced by hand disappears.
	cacheControl = "public, max-age=86400"
)

// contentTypes are the only kinds of file that are served. None of them can
// hold a script.
var contentTypes = map[string]string{
	".gif":  "image/gif",
	".jpeg": "image/jpeg",
	".jpg":  "image/jpeg",
	".png":  "image/png",
	".webp": "image/webp",
}

// Config names the directories. Without one, its pictures are not served.
type Config struct {
	AvatarDirectory string
	StaticDirectory string
}

func RegisterRoutes(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, config Config) {
	apiHelper.Router.Get("/avatars/:filename", func(c fiber.Ctx) error {
		name := c.Params("filename")
		file, err := avatar.Open(config.AvatarDirectory, name)
		return send(c, name, file, err)
	})
	apiHelper.Router.Get("/friend-links/:filename", func(c fiber.Ctx) error {
		return sendStatic(c, config.StaticDirectory, friendLinkDirectory, c.Params("filename"))
	})
	apiHelper.Router.Get("/"+iconDirectory+"/*", func(c fiber.Ctx) error {
		return sendStatic(c, config.StaticDirectory, iconDirectory, c.Params("*"))
	})
}

func sendStatic(c fiber.Ctx, root, directory, name string) error {
	if root == "" || !servable(name) {
		return fiber.ErrNotFound
	}
	file, err := os.OpenInRoot(root, path.Join(directory, name))
	return send(c, name, file, err)
}

// plainName is a path of letters, digits, ".", "_" and "-". No segment begins
// with a dot, which also leaves out hidden files.
var plainName = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]*(/[A-Za-z0-9_-][A-Za-z0-9._-]*)*$`)

// servable refuses every name that no picture has before anything is opened.
func servable(name string) bool {
	return len(name) <= 200 && plainName.MatchString(name) && contentTypes[path.Ext(name)] != ""
}

// send takes over file and the error of opening it.
func send(c fiber.Ctx, name string, file *os.File, err error) error {
	// ENOTDIR: a path that goes on behind a picture.
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return fiber.ErrNotFound
	}
	if err != nil {
		return harukiAPIHelper.InternalError(c, fmt.Errorf("open picture: %w", err), "failed to read the picture")
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return harukiAPIHelper.InternalError(c, fmt.Errorf("read picture: %w", err), "failed to read the picture")
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return fiber.ErrNotFound
	}
	c.Set(fiber.HeaderCacheControl, cacheControl)
	c.Set(fiber.HeaderETag, fmt.Sprintf(`"%x-%x"`, info.ModTime().Unix(), info.Size()))
	c.Set(fiber.HeaderXContentTypeOptions, "nosniff")
	c.Set(fiber.HeaderContentSecurityPolicy, "default-src 'none'; sandbox")
	if c.Fresh() {
		_ = file.Close()
		return c.SendStatus(fiber.StatusNotModified)
	}
	c.Set(fiber.HeaderContentType, contentTypes[path.Ext(name)])
	return c.SendStream(file, int(info.Size()))
}
