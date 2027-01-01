package upload

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/perfstats"
)

var (
	jpenImagePathPattern  = regexp.MustCompile(`^[a-f0-9]{64}/[a-f0-9]{64}$`)
	otherImagePathPattern = regexp.MustCompile(`^(\d+)_([0-9a-fA-F-]{36})$`)
)

// ErrMysekaiPhotoMissing refuses a MySekai document without a photo. Of a
// complete document it means that the account has not taken one yet. The game
// also sends the apps short updates that leave the photos out, so an upload of
// captured traffic can fail with it although the account has photos.
var ErrMysekaiPhotoMissing = errors.New("no userMysekaiPhotos found, it seems you may not have taken a photo yet")

func (h *DataHandler) PreHandleData(
	data map[string]any,
	expectedUserID *int64,
	parsedUserID *int64,
	server utils.SupportedDataUploadServer,
	dataType utils.UploadDataType,
) (map[string]any, error) {
	defer perfstats.Track(perfstats.UploadPreprocess)()
	if err := validateUserIDMatch(expectedUserID, parsedUserID, dataType); err != nil {
		return nil, err
	}
	if dataType == utils.UploadDataTypeMysekai || dataType == utils.UploadDataTypeMysekaiBirthdayParty || dataType == utils.UploadDataTypeSuite {
		restored, err := h.SuiteRestoreService.MysekaiRestorer().Document(string(server), data)
		if err != nil {
			return nil, err
		}
		data = restored
	}
	if dataType == utils.UploadDataTypeMysekai {
		if err := h.validateMysekaiData(data, expectedUserID, server); err != nil {
			return nil, err
		}
	}
	if dataType == utils.UploadDataTypeSuite {
		if err := validateSuiteData(data); err != nil {
			return nil, err
		}
		restored, report, err := h.SuiteRestoreService.Restore(server, data, SuiteRestoreOptions{Purpose: SuiteRestorePurposeDatabase})
		if err != nil {
			return nil, err
		}
		report.warnAboutMismatches(h.Logger)
		data = restored
	}
	if dataType == utils.UploadDataTypeMysekaiBirthdayParty {
		if err := validateBirthdayPartyData(data); err != nil {
			return nil, err
		}
		data = extractBirthdayPartyData(data)
	}
	data["upload_time"] = time.Now().Unix()
	data["_id"] = expectedUserID
	data["server"] = string(server)
	return data, nil
}

func validateUserIDMatch(expectedUserID, parsedUserID *int64, dataType utils.UploadDataType) error {
	if dataType == utils.UploadDataTypeSuite && parsedUserID != nil && expectedUserID != nil && *expectedUserID != *parsedUserID {
		return fmt.Errorf(
			"invalid userID: %s, expected: %s",
			strconv.FormatInt(*parsedUserID, 10),
			strconv.FormatInt(*expectedUserID, 10),
		)
	}
	return nil
}

func (h *DataHandler) validateMysekaiData(
	data map[string]any,
	expectedUserID *int64,
	server utils.SupportedDataUploadServer,
) error {
	updatedResources, ok := data["updatedResources"].(map[string]any)
	if !ok {
		return fmt.Errorf("invalid data: missing updatedResources")
	}
	photos, ok := updatedResources["userMysekaiPhotos"].([]any)
	if !ok || len(photos) == 0 {
		return ErrMysekaiPhotoMissing
	}
	firstPhoto, ok := photos[0].(map[string]any)
	if !ok {
		return fmt.Errorf("invalid photo data")
	}
	imagePath, ok := firstPhoto["imagePath"].(string)
	if imagePath == "" || !ok {
		return fmt.Errorf("missing imagePath")
	}
	return h.validateImagePath(imagePath, expectedUserID, server)
}

func (h *DataHandler) validateImagePath(
	imagePath string,
	expectedUserID *int64,
	server utils.SupportedDataUploadServer,
) error {
	if server == utils.SupportedDataUploadServerJP || server == utils.SupportedDataUploadServerEN {
		return validateJPENImagePath(imagePath, server)
	}
	return h.validateOtherServerImagePath(imagePath, expectedUserID, server)
}

func validateJPENImagePath(imagePath string, server utils.SupportedDataUploadServer) error {
	if !jpenImagePathPattern.MatchString(imagePath) {
		return fmt.Errorf("invalid server: %s", server)
	}
	return nil
}

func (h *DataHandler) validateOtherServerImagePath(
	imagePath string,
	expectedUserID *int64,
	server utils.SupportedDataUploadServer,
) error {
	matches := otherImagePathPattern.FindStringSubmatch(imagePath)
	if len(matches) != 3 {
		return fmt.Errorf("invalid imagePath format")
	}
	uid := matches[1]
	uidInt, err := strconv.ParseInt(uid, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid uid format")
	}
	if expectedUserID == nil {
		return fmt.Errorf("expected user ID is nil")
	}
	if uidInt != *expectedUserID {
		return fmt.Errorf("userId %s does not match expected UserId %d", uid, *expectedUserID)
	}

	return h.verifyGameAccountExists(uid, server)
}

// gameAccountVerifyTimeout bounds the synchronous game-API existence check. It runs
// deep in the upload-preprocess chain while the caller holds an uploadSemaphore slot,
// so without an explicit deadline a degraded game API would pin that slot for the
// full client timeout, throttling upload throughput during an outage.
const gameAccountVerifyTimeout = 5 * time.Second

func (h *DataHandler) verifyGameAccountExists(uid string, server utils.SupportedDataUploadServer) error {
	ctx, cancel := context.WithTimeout(context.Background(), gameAccountVerifyTimeout)
	defer cancel()
	resultInfo, _, err := h.SekaiAPIClient.GetUserProfile(ctx, uid, string(server))
	if resultInfo == nil {
		if err != nil {
			return err
		}
		return fmt.Errorf("failed to get user profile")
	}
	if !resultInfo.ServerAvailable {
		return fmt.Errorf("sekai api is unavailable")
	}
	if !resultInfo.AccountExists {
		return fmt.Errorf("game account not found")
	}
	return nil
}

func validateSuiteData(data map[string]any) error {
	_, ok := data["userGamedata"]
	_, ok2 := data["userProfile"]
	if !ok && !ok2 {
		return fmt.Errorf("invalid data, it seems you may have uploaded a wrong suite data")
	}
	return nil
}

// SkipReasonBirthdayPartyNotRefreshed is the public reason for a birthday
// party delivery that is not uploaded: the game answered without refreshing
// the harvest points, so there is nothing new to store.
const SkipReasonBirthdayPartyNotRefreshed = "birthday_party_not_refreshed"

// BirthdayPartyRefreshed reports whether a decoded birthday party delivery
// response refreshed the harvest points. Only such a response carries the
// harvest maps the birthday party data is made of; any other delivery (no
// isRefreshed, or false) is skipped, not stored and not a failure. Every
// upload path decides with this, so they cannot disagree.
func BirthdayPartyRefreshed(data map[string]any) bool {
	refreshed, ok := data["isRefreshed"].(bool)
	return ok && refreshed
}

func validateBirthdayPartyData(data map[string]any) error {
	updatedResources, ok := data["updatedResources"].(map[string]any)
	if !ok {
		return fmt.Errorf("invalid data: missing updatedResources")
	}
	harvestMaps, ok := updatedResources["userMysekaiHarvestMaps"]
	if !ok || harvestMaps == nil {
		return fmt.Errorf("no userMysekaiHarvestMaps found, it seems you may not have participated in the birthday party event yet")
	}
	return nil
}

func extractBirthdayPartyData(data map[string]any) map[string]any {
	updatedResources, _ := data["updatedResources"].(map[string]any)
	harvestMaps := updatedResources["userMysekaiHarvestMaps"]
	return map[string]any{
		"updatedResources": map[string]any{
			"userMysekaiHarvestMaps": harvestMaps,
		},
	}
}
