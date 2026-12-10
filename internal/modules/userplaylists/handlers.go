package userplaylists

import (
	"context"
	"errors"

	userCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

type handlers struct {
	api *harukiAPIHelper.HarukiToolboxRouterHelpers
}

func respond(c fiber.Ctx, status int, message string) error {
	return harukiAPIHelper.Responses.UpdatedDataResponse[string](c, status, message, nil)
}

func respondStoreError(c fiber.Ctx, err error) error {
	switch {
	case errors.Is(err, errPlaylistNotFound), errors.Is(err, errItemNotFound):
		return respond(c, fiber.StatusNotFound, err.Error())
	case errors.Is(err, errPlaylistLimit), errors.Is(err, errItemLimit), errors.Is(err, errRevisionConflict):
		return respond(c, fiber.StatusConflict, err.Error())
	case errors.Is(err, errFavoritesRename), errors.Is(err, errFavoritesDelete):
		return respond(c, fiber.StatusBadRequest, err.Error())
	}
	harukiLogger.Errorf("Playlist request failed: %v", err)
	return respond(c, fiber.StatusInternalServerError, messageInternal)
}

// owned runs fn for the authenticated user. The user id comes from the
// session; the :toolbox_user_id in the path was already checked against it.
func (h *handlers) owned(fn func(c fiber.Ctx, ctx context.Context, playlists *store, userID string) error) fiber.Handler {
	return func(c fiber.Ctx) error {
		userID, err := userCoreModule.CurrentUserID(c)
		if err != nil {
			return harukiAPIHelper.ErrorUnauthorized(c, "user not authenticated")
		}
		ctx, cancel := context.WithTimeout(c.Context(), storeTimeout)
		defer cancel()
		return fn(c, ctx, &store{db: h.api.DBManager.DB}, userID)
	}
}

// onPlaylist is owned for the routes under /:pid.
func (h *handlers) onPlaylist(fn func(c fiber.Ctx, ctx context.Context, playlists *store, userID string, ref playlistRef) error) fiber.Handler {
	return h.owned(func(c fiber.Ctx, ctx context.Context, playlists *store, userID string) error {
		ref, ok := parsePlaylistRef(c.Params("pid"))
		if !ok {
			return respond(c, fiber.StatusNotFound, messagePlaylistNotFound)
		}
		return fn(c, ctx, playlists, userID, ref)
	})
}

// onItem is onPlaylist for the routes under /:pid/items/:music_id.
func (h *handlers) onItem(fn func(c fiber.Ctx, ctx context.Context, playlists *store, userID string, ref playlistRef, musicID int) error) fiber.Handler {
	return h.onPlaylist(func(c fiber.Ctx, ctx context.Context, playlists *store, userID string, ref playlistRef) error {
		musicID, ok := parseMasterDataID(c.Params("music_id"))
		if !ok {
			return respond(c, fiber.StatusBadRequest, messageInvalidRequest)
		}
		return fn(c, ctx, playlists, userID, ref, musicID)
	})
}

func handleList(c fiber.Ctx, ctx context.Context, playlists *store, userID string) error {
	var musicID *int
	if c.Request().URI().QueryArgs().Has("musicId") {
		id, ok := parseMasterDataID(c.Query("musicId"))
		if !ok {
			return respond(c, fiber.StatusBadRequest, messageInvalidRequest)
		}
		musicID = &id
	}
	items, err := playlists.list(ctx, userID, musicID)
	if err != nil {
		return respondStoreError(c, err)
	}
	return harukiAPIHelper.Responses.SuccessResponse(c, "ok", &playlistListResponse{
		Items:  items,
		Total:  len(items),
		Limits: playlistLimits{MaxPlaylists: MaxPlaylistsPerUser, MaxItemsPerPlaylist: MaxItemsPerPlaylist},
	})
}

func handleCreate(c fiber.Ctx, ctx context.Context, playlists *store, userID string) error {
	var payload createPlaylistPayload
	if err := decodeBody(c, &payload); err != nil {
		return respond(c, err.Code, err.Message)
	}
	name, ok := normalizePlaylistName(payload.Name)
	if !ok {
		return respond(c, fiber.StatusBadRequest, messageInvalidName)
	}
	items, ok := normalizeItems(payload.Items)
	if !ok {
		return respond(c, fiber.StatusBadRequest, messageInvalidItems)
	}
	detail, err := playlists.create(ctx, userID, name, items)
	if err != nil {
		return respondStoreError(c, err)
	}
	return harukiAPIHelper.Responses.UpdatedDataResponse(c, fiber.StatusCreated, "playlist created", &detail)
}

func handleDetail(c fiber.Ctx, ctx context.Context, playlists *store, userID string, ref playlistRef) error {
	detail, err := playlists.detail(ctx, userID, ref)
	if err != nil {
		return respondStoreError(c, err)
	}
	return harukiAPIHelper.Responses.SuccessResponse(c, "ok", &detail)
}

func handleRename(c fiber.Ctx, ctx context.Context, playlists *store, userID string, ref playlistRef) error {
	var payload renamePlaylistPayload
	if err := decodeBody(c, &payload); err != nil {
		return respond(c, err.Code, err.Message)
	}
	name, ok := normalizePlaylistName(payload.Name)
	if !ok {
		return respond(c, fiber.StatusBadRequest, messageInvalidName)
	}
	summary, err := playlists.rename(ctx, userID, ref, name)
	if err != nil {
		return respondStoreError(c, err)
	}
	return harukiAPIHelper.Responses.SuccessResponse(c, "playlist renamed", &summary)
}

func handleDelete(c fiber.Ctx, ctx context.Context, playlists *store, userID string, ref playlistRef) error {
	if err := playlists.delete(ctx, userID, ref); err != nil {
		return respondStoreError(c, err)
	}
	return harukiAPIHelper.Responses.SuccessResponse[string](c, "playlist deleted", nil)
}

func handleAddItems(c fiber.Ctx, ctx context.Context, playlists *store, userID string, ref playlistRef) error {
	var payload addItemsPayload
	if err := decodeBody(c, &payload); err != nil {
		return respond(c, err.Code, err.Message)
	}
	items, ok := normalizeItems(payload.Items)
	if !ok || len(payload.Items) == 0 {
		return respond(c, fiber.StatusBadRequest, messageInvalidItems)
	}
	result, err := playlists.addItems(ctx, userID, ref, items)
	if err != nil {
		return respondStoreError(c, err)
	}
	return harukiAPIHelper.Responses.SuccessResponse(c, "playlist items added", &result)
}

func handleSetVocal(c fiber.Ctx, ctx context.Context, playlists *store, userID string, ref playlistRef, musicID int) error {
	var payload setVocalPayload
	if err := decodeBody(c, &payload); err != nil {
		return respond(c, err.Code, err.Message)
	}
	vocalID, ok := payload.vocalID()
	if !ok {
		return respond(c, fiber.StatusBadRequest, messageInvalidRequest)
	}
	item, err := playlists.setVocal(ctx, userID, ref, musicID, vocalID)
	if err != nil {
		return respondStoreError(c, err)
	}
	return harukiAPIHelper.Responses.SuccessResponse(c, "playlist item updated", &item)
}

func handleRemoveItem(c fiber.Ctx, ctx context.Context, playlists *store, userID string, ref playlistRef, musicID int) error {
	summary, err := playlists.removeItem(ctx, userID, ref, musicID)
	if err != nil {
		return respondStoreError(c, err)
	}
	return harukiAPIHelper.Responses.SuccessResponse(c, "playlist item removed", &summary)
}

func handleReorder(c fiber.Ctx, ctx context.Context, playlists *store, userID string, ref playlistRef) error {
	var payload reorderPayload
	if err := decodeBody(c, &payload); err != nil {
		return respond(c, err.Code, err.Message)
	}
	if !payload.valid() {
		return respond(c, fiber.StatusBadRequest, messageInvalidRequest)
	}
	detail, err := playlists.reorder(ctx, userID, ref, payload.Revision, payload.MusicIDs)
	if err != nil {
		return respondStoreError(c, err)
	}
	return harukiAPIHelper.Responses.SuccessResponse(c, "playlist reordered", &detail)
}
