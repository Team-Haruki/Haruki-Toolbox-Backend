package userplaylists

import (
	"errors"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
)

const (
	// MaxPlaylistsPerUser counts the favorites playlist too.
	MaxPlaylistsPerUser = 100
	// MaxItemsPerPlaylist is also the most entries one request may carry.
	MaxItemsPerPlaylist = 1000

	maxPlaylistNameRunes = 40
	// Game master data ids; this backend does not hold master data, so only
	// the range is checked.
	maxMasterDataID = 9_999_999
	coverItemCount  = 4

	// favoritesAlias addresses the caller's favorites playlist wherever a
	// playlist id is accepted.
	favoritesAlias = "favorites"
	// The stored name of a favorites playlist is never shown.
	favoritesStoredName = "Favorites"

	// A full request (1000 items) is about 60 KiB.
	requestBodyLimit = 128 << 10
	// Fiber v3 request contexts carry no deadline of their own.
	storeTimeout = 5 * time.Second
)

// Messages are part of the frontend contract: it maps them to translations.
const (
	messageInvalidName      = "invalid playlist name"
	messageInvalidItems     = "invalid playlist items"
	messageInvalidRequest   = "invalid playlist request"
	messageRequestTooLarge  = "playlist request too large"
	messageFavoritesRename  = "favorites playlist cannot be renamed"
	messageFavoritesDelete  = "favorites playlist cannot be deleted"
	messagePlaylistNotFound = "playlist not found"
	messageItemNotFound     = "playlist item not found"
	messagePlaylistLimit    = "playlist limit reached"
	messageItemLimit        = "playlist item limit reached"
	messageRevisionConflict = "playlist revision conflict"
	messageRateLimited      = "too many playlist requests"
	messageUnavailable      = "playlists temporarily unavailable"
	messageInternal         = "failed to process playlist request"
)

var (
	// errPlaylistNotFound also covers a playlist owned by someone else: the
	// two are never told apart.
	errPlaylistNotFound = errors.New(messagePlaylistNotFound)
	errItemNotFound     = errors.New(messageItemNotFound)
	errPlaylistLimit    = errors.New(messagePlaylistLimit)
	errItemLimit        = errors.New(messageItemLimit)
	errRevisionConflict = errors.New(messageRevisionConflict)
	errFavoritesRename  = errors.New(messageFavoritesRename)
	errFavoritesDelete  = errors.New(messageFavoritesDelete)
)

// itemInput is one validated song to store.
type itemInput struct {
	MusicID int
	VocalID *int
	Region  string
}

type coverItem struct {
	MusicID int    `json:"musicId"`
	Region  string `json:"region"`
}

type playlistSummary struct {
	ID         string      `json:"id"`
	Name       string      `json:"name"`
	Kind       string      `json:"kind"`
	ItemCount  int         `json:"itemCount"`
	CoverItems []coverItem `json:"coverItems"`
	Revision   int         `json:"revision"`
	CreatedAt  time.Time   `json:"createdAt"`
	UpdatedAt  time.Time   `json:"updatedAt"`
	// Present only when the list was asked about one song.
	ContainsMusic *bool `json:"containsMusic,omitzero"`
}

type playlistItem struct {
	MusicID int       `json:"musicId"`
	VocalID *int      `json:"vocalId"`
	Region  string    `json:"region"`
	AddedAt time.Time `json:"addedAt"`
}

type playlistDetail struct {
	playlistSummary
	Items []playlistItem `json:"items"`
}

type playlistLimits struct {
	MaxPlaylists        int `json:"maxPlaylists"`
	MaxItemsPerPlaylist int `json:"maxItemsPerPlaylist"`
}

type playlistListResponse struct {
	Items  []playlistSummary `json:"items"`
	Total  int               `json:"total"`
	Limits playlistLimits    `json:"limits"`
}

type addItemsResponse struct {
	Added    []int           `json:"added"`
	Skipped  []int           `json:"skipped"`
	Playlist playlistSummary `json:"playlist"`
}

func buildSummary(row *postgresql.Playlist, itemCount int, covers []coverItem) playlistSummary {
	if covers == nil {
		covers = []coverItem{}
	}
	return playlistSummary{
		ID:         row.ID,
		Name:       row.Name,
		Kind:       string(row.Kind),
		ItemCount:  itemCount,
		CoverItems: covers,
		Revision:   row.Revision,
		CreatedAt:  row.CreatedAt.UTC(),
		UpdatedAt:  row.UpdatedAt.UTC(),
	}
}

func buildItem(row *postgresql.PlaylistItem) playlistItem {
	return playlistItem{
		MusicID: row.MusicID,
		VocalID: row.VocalID,
		Region:  row.Region,
		AddedAt: row.AddedAt.UTC(),
	}
}

// buildDetail expects rows in playlist order.
func buildDetail(row *postgresql.Playlist, rows []*postgresql.PlaylistItem) playlistDetail {
	items := make([]playlistItem, len(rows))
	covers := make([]coverItem, 0, coverItemCount)
	for i, item := range rows {
		items[i] = buildItem(item)
		if i < coverItemCount {
			covers = append(covers, coverItem{MusicID: item.MusicID, Region: item.Region})
		}
	}
	return playlistDetail{playlistSummary: buildSummary(row, len(rows), covers), Items: items}
}
