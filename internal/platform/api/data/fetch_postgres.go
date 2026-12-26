package data

import (
	"context"
	"errors"
	"fmt"

	json "encoding/json/v2"

	"github.com/gofiber/fiber/v3"

	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	harukiGameData "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/gamedata"
)

// The PostgreSQL read path.
//
// It returns a fully rendered response BODY rather than a Go value: the measured
// 14.5-47x read win comes entirely from not re-encoding, so a value handed back
// here and marshalled by the caller would give all of it back. Callers that get
// a non-nil body serve it directly.

// readFailed is the answer to a read that failed, together with why. The two
// travel in one error, because one read can serve several requests and has the
// context of none: a handler answers with the *fiber.Error in it and passes the
// whole to harukiAPIHelper.ErrorInternal.
func readFailed(message string, cause error) error {
	return fmt.Errorf("%w: %w", fiber.NewError(fiber.StatusInternalServerError, message), cause)
}

// suiteBodyFromPostgres renders a suite response from PostgreSQL.
func suiteBodyFromPostgres(
	ctx context.Context,
	store *harukiGameData.Store,
	userID int64,
	server harukiUtils.SupportedDataUploadServer,
	keys []string,
	unwrapSingle bool,
) ([]byte, error) {
	row, err := store.Fetch(ctx, userID, string(server), keys)
	if err != nil {
		if errors.Is(err, harukiGameData.ErrNoRow) {
			return nil, fiber.NewError(fiber.StatusNotFound, "Player data not found.")
		}
		return nil, readFailed("failed to get user data", fmt.Errorf("fetch: %w", err))
	}
	// MongoDB's inclusion projection returned an EMPTY document when none of the
	// requested keys existed, and the handler turned that into a 404. In
	// PostgreSQL the row exists regardless, so without this the same request
	// would answer 200 with a body full of [].
	if !row.HasAny(keys) {
		return nil, fiber.NewError(fiber.StatusNotFound, "Player data not found.")
	}
	body, err := row.SuiteBody(keys, unwrapSingle)
	if errors.Is(err, harukiGameData.ErrPublishedResponseTooLarge) {
		return nil, fiber.NewError(fiber.StatusUnprocessableEntity, harukiGameData.ErrPublishedResponseTooLarge.Error())
	}
	if err != nil {
		return nil, readFailed("failed to get user data", fmt.Errorf("render suite body: %w", err))
	}
	return body, nil
}

// mysekaiBodyFromPostgres renders a mysekai response from PostgreSQL.
func mysekaiBodyFromPostgres(
	ctx context.Context,
	store *harukiGameData.Store,
	userID int64,
	server harukiUtils.SupportedDataUploadServer,
	keys []string,
	payments bool,
) ([]byte, error) {
	row, err := store.Fetch(ctx, userID, string(server), keys)
	if err != nil {
		if errors.Is(err, harukiGameData.ErrNoRow) {
			return nil, fiber.NewError(fiber.StatusNotFound, "Player data not found.")
		}
		return nil, readFailed("failed to get user data", fmt.Errorf("fetch: %w", err))
	}
	if !payments {
		row.WithoutPayments()
	}
	if len(keys) > 0 && !row.HasAny(keys) {
		return nil, fiber.NewError(fiber.StatusNotFound, "Player data not found.")
	}
	body, err := row.PublishedMysekaiBody(keys)
	if errors.Is(err, harukiGameData.ErrPublishedResponseTooLarge) {
		return nil, fiber.NewError(fiber.StatusUnprocessableEntity, harukiGameData.ErrPublishedResponseTooLarge.Error())
	}
	if err != nil {
		return nil, readFailed("failed to get user data", fmt.Errorf("render mysekai body: %w", err))
	}
	return body, nil
}

// PrivateBodyFromPostgres renders the private-surface body.
//
// Its 404 rule differs from every other surface on purpose: here 404 means the
// ROW is absent, never "the requested keys were empty". Harmonising the two
// would reintroduce, by a new mechanism, the bug the private projection test was
// written to block.
// fetchKeys select which columns to read (trimmed, mirroring
// buildKeyProjection); renderKeys are the keys the body is built from
// (untrimmed, mirroring buildPrivateDataResponse). They differ only when a
// caller pads a key with spaces, which today selects the column and then fails
// to find it — answering null. That is preserved, not fixed.
func PrivateBodyFromPostgres(
	ctx context.Context,
	store *harukiGameData.Store,
	userID int64,
	server string,
	fetchKeys []string,
	renderKeys []string,
) ([]byte, error) {
	row, err := store.Fetch(ctx, userID, server, fetchKeys)
	if err != nil {
		if errors.Is(err, harukiGameData.ErrNoRow) {
			return nil, fiber.NewError(fiber.StatusNotFound, "Player data not found.")
		}
		return nil, readFailed("failed to get user data", fmt.Errorf("fetch: %w", err))
	}
	body, err := row.PrivateBody(renderKeys)
	if err != nil {
		return nil, readFailed("failed to get user data", fmt.Errorf("render private body: %w", err))
	}
	return body, nil
}

// PrivateProfileBodyFromPostgres renders a server-defined private profile: the
// whole private document minus the omitted keys, read without their columns.
// It shares PrivateBodyFromPostgres's 404 rule: only a missing row is 404.
func PrivateProfileBodyFromPostgres(
	ctx context.Context,
	store *harukiGameData.Store,
	userID int64,
	server string,
	omit []string,
) ([]byte, error) {
	row, err := store.FetchWithout(ctx, userID, server, omit)
	if err != nil {
		if errors.Is(err, harukiGameData.ErrNoRow) {
			return nil, fiber.NewError(fiber.StatusNotFound, "Player data not found.")
		}
		return nil, readFailed("failed to get user data", fmt.Errorf("fetch: %w", err))
	}
	body, err := row.PrivateBodyWithout(omit)
	if err != nil {
		return nil, readFailed("failed to get user data", fmt.Errorf("render private profile body: %w", err))
	}
	return body, nil
}

// EncodeGameDataBody turns a game-data handler result into response bytes.
//
// It exists because of one sharp edge: the PostgreSQL path returns an ALREADY
// RENDERED body as []byte, and handing that to a JSON marshaller does not
// re-emit it — encoding/json and sonic both encode a []byte as a base64 STRING.
// The response would be a valid JSON document containing garbage, with no error
// anywhere, so the failure would only ever be noticed by a client.
func EncodeGameDataBody(resp any) ([]byte, error) {
	if body, ok := resp.([]byte); ok {
		return body, nil
	}
	return json.Marshal(resp)
}

// SendGameDataResponse writes a game-data handler result to the response.
//
// Same hazard as EncodeGameDataBody: fiber's c.JSON would base64-encode a
// []byte, so the already-rendered PostgreSQL body has to be sent verbatim.
func SendGameDataResponse(c fiber.Ctx, resp any) error {
	if body, ok := resp.([]byte); ok {
		c.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSONCharsetUTF8)
		return c.Send(body)
	}
	return c.JSON(resp)
}
