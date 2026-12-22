package data

import (
	"context"
	"encoding/binary"
	"errors"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/fairslots"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

// PublishedGameDataCacheVersion separates entries written before the response
// size limit from entries known to fit it.
const PublishedGameDataCacheVersion = ":bounded-v1"

// Reads of the public and the OAuth2 game-data endpoints. Rendering a document,
// or decoding a stored one for a client that does not take gzip, needs tens of
// MiB, so four at a time is the bound on memory. Sending a cache entry as it is
// stored needs only that entry, a few MiB.
var (
	publishedRenders   = fairslots.New(4, 128)
	publishedCacheHits = fairslots.New(16, 256)

	// publishedReadPatience is how long a read waits for its turn.
	publishedReadPatience = 2 * time.Second
)

// maxDecodedCacheHit is what a cache hit may decode to without a render place.
const maxDecodedCacheHit = 4 << 20

// ErrPublishedReadsBusy reports that a read did not get its turn. Answer it with
// RespondPublishedReadsBusy.
var ErrPublishedReadsBusy = errors.New("game data reads are busy")

// PublishedReader is who a published read counts for.
type PublishedReader struct {
	// Surface is the group of endpoints. One place is always left to the other.
	Surface string
	// Caller is the client address (fairslots.AddressName), or the user an OAuth2
	// token stands for.
	Caller string
	// ClientID is the OAuth2 client. Its share is larger than that of one of its
	// users, because every user can get a token for it.
	ClientID string
}

// renderShares gives a line of its own to the caller only: a few callers could
// fill up one of the client or the surface and turn away everybody else there.
func (r PublishedReader) renderShares() []fairslots.Share {
	shares := []fairslots.Share{{Name: r.Surface, Running: 3}}
	if r.ClientID == "" {
		return append(shares, fairslots.Share{Name: r.Surface + "|caller|" + r.Caller, Running: 2, Waiting: 16})
	}
	return append(shares,
		fairslots.Share{Name: r.Surface + "|client|" + r.ClientID, Running: 2},
		fairslots.Share{Name: r.Surface + "|caller|" + r.Caller, Running: 1, Waiting: 8})
}

func (r PublishedReader) cacheHitShare() fairslots.Share {
	return fairslots.Share{Name: r.Surface + "|caller|" + r.Caller, Running: 8, Waiting: 32}
}

// ServePublishedGameData answers with the cache entry cacheKey, which may be
// empty, or with the stored body that load returns.
func ServePublishedGameData(ctx context.Context, c fiber.Ctx, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, reader PublishedReader, cacheKey string, load func() (string, error)) error {
	readCache := func() []byte {
		if cacheKey == "" {
			return nil
		}
		cached, found, err := apiHelper.DBManager.Redis.GetRawCacheBytes(ctx, cacheKey)
		if err != nil {
			harukiLogger.Warnf("Failed to read %s game data cache: %v", reader.Surface, err)
		}
		if err != nil || !found {
			return nil
		}
		return cached
	}
	serve := func(cached []byte) bool {
		if cached == nil {
			return false
		}
		err := ServeGameDataBody(c, cached)
		if err != nil {
			harukiLogger.Warnf("Failed to serve cached %s game data, refetching: %v", reader.Surface, err)
		}
		return err == nil
	}

	var cached []byte
	if cacheKey != "" {
		release, _, ok := publishedCacheHits.Acquire(ctx, publishedReadPatience, reader.cacheHitShare())
		if !ok {
			return ErrPublishedReadsBusy
		}
		cached = readCache()
		served := cached != nil && decodedCacheHitSize(cached, c.Get(fiber.HeaderAcceptEncoding)) <= maxDecodedCacheHit && serve(cached)
		release()
		if served {
			return nil
		}
	}

	release, queued, ok := publishedRenders.Acquire(ctx, publishedReadPatience, reader.renderShares()...)
	if !ok {
		return ErrPublishedReadsBusy
	}
	defer release()
	if cached == nil && queued {
		// The place may have been waited for by several requests for the same
		// document, and the first of them stored it.
		cached = readCache()
	}
	if serve(cached) {
		return nil
	}
	body, err := load()
	if err != nil {
		return err
	}
	return ServeGameDataBody(c, body)
}

// decodedCacheHitSize is the size of what has to be decoded to send a stored
// entry: nothing when it can be sent as it is.
func decodedCacheHitSize(stored []byte, acceptEncoding string) int64 {
	switch encoding := storedEncoding(stored); {
	case encoding == "", encoding == encodingGzip && acceptsGzip(acceptEncoding), encoding == encodingZstd && acceptsZstd(acceptEncoding):
		return 0
	case encoding == encodingGzip && len(stored) >= 18:
		// The size of the content is the end of the only member we write.
		return int64(binary.LittleEndian.Uint32(stored[len(stored)-4:]))
	default:
		return maxDecodedCacheHit + 1
	}
}

// RespondPublishedReadsBusy answers a read that did not get its turn.
func RespondPublishedReadsBusy(c fiber.Ctx) error {
	c.Set(fiber.HeaderRetryAfter, "1")
	return harukiAPIHelper.Responses.UpdatedDataResponse[string](c, fiber.StatusServiceUnavailable, ErrPublishedReadsBusy.Error(), nil)
}
