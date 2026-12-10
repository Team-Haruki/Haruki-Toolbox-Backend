package userplaylists

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
)

type itemPayload struct {
	MusicID int    `json:"musicId"`
	VocalID *int   `json:"vocalId"`
	Region  string `json:"region"`
}

type createPlaylistPayload struct {
	Name  string        `json:"name"`
	Items []itemPayload `json:"items"`
}

type renamePlaylistPayload struct {
	Name string `json:"name"`
}

type addItemsPayload struct {
	Items []itemPayload `json:"items"`
}

// setVocalPayload keeps the raw member: an explicit null unpins the vocal,
// while a missing member is a malformed request.
type setVocalPayload struct {
	VocalID jsontext.Value `json:"vocalId"`
}

type reorderPayload struct {
	Revision int   `json:"revision"`
	MusicIDs []int `json:"musicIds"`
}

// playlistRef is a parsed :pid: the favorites alias or a canonical id.
type playlistRef struct {
	favorites bool
	id        string
}

// parsePlaylistRef reports false for anything that cannot be a playlist id;
// callers answer that like a missing playlist.
func parsePlaylistRef(raw string) (playlistRef, bool) {
	if raw == favoritesAlias {
		return playlistRef{favorites: true}, true
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return playlistRef{}, false
	}
	return playlistRef{id: id.String()}, true
}

func validMasterDataID(id int) bool {
	return id >= 1 && id <= maxMasterDataID
}

func parseMasterDataID(raw string) (int, bool) {
	id, err := strconv.Atoi(raw)
	if err != nil || !validMasterDataID(id) {
		return 0, false
	}
	return id, true
}

func normalizePlaylistName(raw string) (string, bool) {
	name := strings.TrimSpace(raw)
	if !utf8.ValidString(name) {
		return "", false
	}
	if count := utf8.RuneCountInString(name); count < 1 || count > maxPlaylistNameRunes {
		return "", false
	}
	if strings.ContainsFunc(name, unicode.IsControl) {
		return "", false
	}
	return name, true
}

// normalizeItems validates every entry and keeps the first occurrence of a
// repeated song, in request order.
func normalizeItems(payload []itemPayload) ([]itemInput, bool) {
	if len(payload) > MaxItemsPerPlaylist {
		return nil, false
	}
	items := make([]itemInput, 0, len(payload))
	seen := make(map[int]struct{}, len(payload))
	for _, entry := range payload {
		if !validMasterDataID(entry.MusicID) {
			return nil, false
		}
		if entry.VocalID != nil && !validMasterDataID(*entry.VocalID) {
			return nil, false
		}
		if _, err := harukiUtils.ParseSupportedDataUploadServer(entry.Region); err != nil {
			return nil, false
		}
		if _, repeated := seen[entry.MusicID]; repeated {
			continue
		}
		seen[entry.MusicID] = struct{}{}
		items = append(items, itemInput(entry))
	}
	return items, true
}

func (p setVocalPayload) vocalID() (*int, bool) {
	if len(p.VocalID) == 0 {
		return nil, false
	}
	if p.VocalID.Kind() == 'n' {
		return nil, true
	}
	var id int
	if err := json.Unmarshal(p.VocalID, &id); err != nil || !validMasterDataID(id) {
		return nil, false
	}
	return &id, true
}

func (p reorderPayload) valid() bool {
	if p.Revision < 1 || p.MusicIDs == nil || len(p.MusicIDs) > MaxItemsPerPlaylist {
		return false
	}
	for _, id := range p.MusicIDs {
		if !validMasterDataID(id) {
			return false
		}
	}
	return true
}

// decodeBody reads a JSON body with the project's JSON v2 rules whatever
// decoder the Fiber app is configured with. Unknown members are refused as
// well as wrong types, duplicate members and trailing values: a misspelled
// optional member (vocalId) would otherwise be stored as "not given".
func decodeBody(c fiber.Ctx, out any) *fiber.Error {
	if encoding := c.Get(fiber.HeaderContentEncoding); encoding != "" && !strings.EqualFold(encoding, "identity") {
		return fiber.NewError(fiber.StatusBadRequest, messageInvalidRequest)
	}
	body := c.Request().Body()
	if len(body) > requestBodyLimit {
		return fiber.NewError(fiber.StatusRequestEntityTooLarge, messageRequestTooLarge)
	}
	if !c.Is("json") {
		return fiber.NewError(fiber.StatusBadRequest, messageInvalidRequest)
	}
	if err := json.Unmarshal(body, out, json.RejectUnknownMembers(true)); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, messageInvalidRequest)
	}
	return nil
}
