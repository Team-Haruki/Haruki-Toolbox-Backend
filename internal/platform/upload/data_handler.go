package upload

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"time"

	apiHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	harukiBackground "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/msgpackcodec"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/gameaccountbinding"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/perfstats"
)

func (h *DataHandler) HandleAndUpdateData(
	ctx context.Context,
	raw []byte,
	server utils.SupportedDataUploadServer,
	isPublicAPI bool,
	dataType utils.UploadDataType,
	expectedUserID *int64,
	settings apiHelper.HarukiToolboxGameAccountPrivacySettings,
) (*utils.HandleDataResult, error) {
	unpackedMap, release, result, err := h.DecodeUploadData(ctx, raw, server, nil)
	defer func() { release() }()
	if err != nil || result != nil {
		return result, err
	}
	parsedUserID, err := extractUserIDFromGameDataWithExpected(unpackedMap, expectedUserID, h.Logger)
	if err != nil {
		return nil, err
	}
	data, err := h.PreHandleData(unpackedMap, expectedUserID, parsedUserID.Value, server, dataType)
	if err != nil {
		return nil, err
	}
	if err := h.PersistUploadData(ctx, data, server, dataType, expectedUserID); err != nil {
		return nil, err
	}
	document := release
	release = func() {}
	h.RunUploadFanout(raw, data, server, dataType, expectedUserID, settings, isPublicAPI, document)
	return &utils.HandleDataResult{UserID: expectedUserID}, nil
}

// DecodeUploadData decrypts and decodes one payload. A large document first
// waits for its share of the DocumentBudget, inside park. Call release, which is
// never nil, once the decoded document is no longer needed.
func (h *DataHandler) DecodeUploadData(ctx context.Context, raw []byte, server utils.SupportedDataUploadServer, park ParkFunc) (decoded map[string]any, release func(), result *utils.HandleDataResult, err error) {
	release = func() {}
	defer func() {
		if err != nil {
			release()
			release = func() {}
		}
	}()
	budget := h.DocumentBudget
	if budget == nil {
		budget = defaultDocumentBudget
	}
	decoded, result, err = h.decodeUploadData(raw, server, func(size msgpackcodec.Size) error {
		admitted, err := budget.admit(ctx, documentCost(size, h.SuiteRestoreService.restoresRows(server)), park)
		if err == nil {
			release = admitted
		}
		return err
	})
	return decoded, release, result, err
}

func (h *DataHandler) decodeUploadData(raw []byte, server utils.SupportedDataUploadServer, admit func(msgpackcodec.Size) error) (map[string]any, *utils.HandleDataResult, error) {
	defer perfstats.Track(perfstats.UploadDecode)()
	unpacked, err := h.ServerCryptor.UnpackAdmitted(raw, server, admit)
	if err != nil {
		h.Logger.Errorf("unpack failed: %v", err)
		return nil, nil, err
	}
	unpackedMap, ok := unpacked.(map[string]any)
	if !ok {
		h.Logger.Errorf("unpack returned unexpected type %T", unpacked)
		return nil, nil, fmt.Errorf("invalid unpacked data type")
	}
	if result := h.checkForHTTPError(unpackedMap); result != nil {
		return nil, result, fmt.Errorf("data retrieve error")
	}
	return unpackedMap, nil, nil
}

func (h *DataHandler) ExtractGameUserID(data map[string]any) (ParsedGameUserID, error) {
	return extractUserIDFromGameData(data, h.Logger)
}

func (h *DataHandler) ExtractGameUserIDForExpected(data map[string]any, expectedUserID *int64) (ParsedGameUserID, error) {
	return extractUserIDFromGameDataWithExpected(data, expectedUserID, h.Logger)
}

func (h *DataHandler) PersistUploadData(ctx context.Context, data map[string]any, server utils.SupportedDataUploadServer, dataType utils.UploadDataType, expectedUserID *int64) error {
	defer perfstats.Track(perfstats.UploadPersist)()
	if expectedUserID == nil {
		return fmt.Errorf("game user ID is required")
	}
	return h.writeGameData(ctx, data, server, dataType, *expectedUserID)
}

// RunUploadFanout starts what follows a stored upload. It works from raw. Only a
// birthday party upload needs the document too, until its subscription has been
// served; any other gives it back before the wait for a fanout slot.
// RunUploadFanout takes releaseDocument over and always calls it.
func (h *DataHandler) RunUploadFanout(raw []byte, data map[string]any, server utils.SupportedDataUploadServer, dataType utils.UploadDataType, expectedUserID *int64, settings apiHelper.HarukiToolboxGameAccountPrivacySettings, isPublicAPI bool, releaseDocument func()) {
	transferred := false
	defer func() {
		if !transferred {
			releaseDocument()
		}
	}()
	// A normal upload must not retain the DB-preprocessed object in its closure.
	var birthdayData map[string]any
	if dataType == utils.UploadDataTypeMysekaiBirthdayParty {
		birthdayData = data
	} else {
		releaseDocument()
	}
	if h == nil || expectedUserID == nil {
		return
	}
	userID := *expectedUserID
	targets := buildSyncTargets(h.DataSync.providers, dataType, settings)
	inputBytes := int64(0)
	if len(targets) > 0 {
		inputBytes = int64(len(raw))
	}
	stopWait := perfstats.Track(perfstats.FanoutAdmission)
	release := uploadFanoutLimit.acquire(inputBytes)
	stopWait()
	defer func() {
		if !transferred {
			release()
		}
	}()

	var syncBody []byte
	if len(targets) > 0 {
		if dataType != utils.UploadDataTypeMysekaiBirthdayParty {
			syncBody = append([]byte(nil), raw...)
		} else {
			packedBody, err := h.ServerCryptor.Pack(birthdayData, server)
			if err != nil {
				h.Logger.Errorf("pack birthday party data failed: %v", err)
			} else {
				syncBody = packedBody
			}
		}
	}

	transferred = h.submitBackgroundTask("upload-fanout", func() {
		defer release()
		var fanout sync.WaitGroup
		start := func(name string, task func()) {
			fanout.Add(1)
			go func() {
				defer fanout.Done()
				harukiBackground.Guard("upload fanout task "+name, task)
			}()
		}

		if dataType == utils.UploadDataTypeMysekaiBirthdayParty {
			start("birthday-subscription", func() {
				defer releaseDocument()
				h.processBirthdaySubscription(userID, server, birthdayData)
			})
		}
		if len(syncBody) > 0 {
			start("data-sync", func() {
				refreshTargets := func(queued []syncTarget) []syncTarget {
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					current := h.currentUploadPrivacy(ctx, settings, userID, server)
					allowed := buildSyncTargets(h.DataSync.providers, dataType, current)
					return slices.DeleteFunc(queued, func(target syncTarget) bool { return !slices.Contains(allowed, target) })
				}
				runDataSyncerTargets(targets, userID, server, dataType, syncBody, h.ServerCryptor, h.SuiteRestoreService, sendData, refreshTargets)
			})
		}
		if isPublicAPI {
			start("webhook", func() {
				ctx, cancel := context.WithTimeout(context.Background(), webhookCallbackTimeout)
				defer cancel()
				h.callPublicWebhook(ctx, userID, server, dataType, settings)
			})
		}
		start("oauth2-webhook", func() {
			h.CallOAuth2WebhookAsync(userID, server, dataType)
		})
		fanout.Wait()
	})
}

func (h *DataHandler) currentUploadPrivacy(ctx context.Context, original apiHelper.HarukiToolboxGameAccountPrivacySettings, userID int64, server utils.SupportedDataUploadServer) apiHelper.HarukiToolboxGameAccountPrivacySettings {
	if original.BindingID == 0 || original.OwnerID == "" || h.DBManager == nil || h.DBManager.DB == nil {
		return apiHelper.HarukiToolboxGameAccountPrivacySettings{}
	}
	binding, err := h.DBManager.DB.GameAccountBinding.Query().Where(
		gameaccountbinding.IDEQ(original.BindingID),
		gameaccountbinding.ServerEQ(string(server)),
		gameaccountbinding.GameUserIDEQ(strconv.FormatInt(userID, 10)),
		gameaccountbinding.VerifiedEQ(true),
		gameaccountbinding.HasUserWith(user.IDEQ(original.OwnerID), user.BannedEQ(false)),
	).Select(gameaccountbinding.FieldSuite, gameaccountbinding.FieldMysekai).Only(ctx)
	if err != nil {
		return apiHelper.HarukiToolboxGameAccountPrivacySettings{}
	}
	return apiHelper.HarukiToolboxGameAccountPrivacySettings{Suite: binding.Suite, Mysekai: binding.Mysekai}
}

func (h *DataHandler) submitBackgroundTask(name string, task func()) bool {
	if h == nil || task == nil {
		return false
	}
	if h.BackgroundTasks == nil {
		go harukiBackground.Guard("background task "+name, task)
		return true
	}
	if h.BackgroundTasks.Go(name, task) {
		return true
	}
	if h.Logger != nil {
		h.Logger.Warnf("Background task %q rejected because application shutdown is draining uploads", name)
	} else {
		harukiLogger.Warnf("Background task %q rejected because application shutdown is draining uploads", name)
	}
	return false
}

func (h *DataHandler) checkForHTTPError(unpackedMap map[string]any) *utils.HandleDataResult {
	status, ok := unpackedMap["httpStatus"]
	if !ok {
		return nil
	}
	errCode, _ := unpackedMap["errorCode"].(string)
	statusCode := convertToStatusCode(status, h.Logger)
	return &utils.HandleDataResult{
		Status:       &statusCode,
		ErrorMessage: &errCode,
	}
}
