package upload

import (
	"context"
	"errors"
	"fmt"
	platform "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/upload"
	"net/http"
	"sync/atomic"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/perfstats"
)

var (
	uploadSemaphore = make(chan struct{}, 10)
	// uploadWaiters counts the uploads that wait for a place in uploadSemaphore for
	// a limited time.
	uploadWaiters atomic.Int32
)

// PlaceStats counts the uploads that are being processed and those that wait.
type PlaceStats struct {
	Running int `json:"running"`
	Max     int `json:"max"`
	Waiting int `json:"waiting"`
}

func Places() PlaceStats {
	return PlaceStats{Running: len(uploadSemaphore), Max: cap(uploadSemaphore), Waiting: int(uploadWaiters.Load())}
}

// Every waiting upload keeps its whole body in memory and its client connected,
// so both the wait and the number that wait are limited.
const maxUploadWaiters = 32

var uploadPlaceWait = 10 * time.Second

// errUploadsBusy refuses an upload that got no place among the running ones. It
// says nothing about the document: the same upload can be sent again.
var errUploadsBusy = errors.New("too many uploads are being processed")

// errUploadUnavailable marks a failure of what an upload needs, such as a database
// that does not answer, as opposed to one of the upload itself.
var errUploadUnavailable = errors.New("upload is temporarily unavailable")

// takeUploadPlace waits for a place among the running uploads. A patient upload
// waits as long as ctx allows.
func takeUploadPlace(ctx context.Context, patient bool) error {
	select {
	case uploadSemaphore <- struct{}{}:
		return nil
	default:
	}
	defer perfstats.Track(perfstats.UploadAdmission)()
	if !patient {
		waiting := uploadWaiters.Add(1)
		defer uploadWaiters.Add(-1)
		if waiting > maxUploadWaiters {
			return fmt.Errorf("%w: %d others wait", errUploadsBusy, maxUploadWaiters)
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, uploadPlaceWait)
		defer cancel()
	}
	select {
	case uploadSemaphore <- struct{}{}:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("%w: %w", errUploadsBusy, ctx.Err())
	}
}

// persistUpload is replaced in tests that run without a game database.
var persistUpload = (*platform.DataHandler).PersistUploadData

const (
	uploadStageBuildContext     = "build_context"
	uploadStageAdmission        = "upload_admission"
	uploadStageAccountPolicy    = "account_policy"
	uploadStageDecodePayload    = "decode_payload"
	uploadStageValidateIdentity = "validate_payload_identity"
	uploadStagePreprocess       = "preprocess"
	uploadStagePersist          = "persist"
	uploadStageValidateResult   = "validate_result"
)

// HandleUpload runs one upload to its end or to asyncUploadTimeout, whether or not
// ctx has a deadline of its own.
func HandleUpload(
	ctx context.Context,
	data []byte,
	server harukiUtils.SupportedDataUploadServer,
	dataType harukiUtils.UploadDataType,
	gameUserID *int64,
	userID *string,
	helper *harukiAPIHelper.HarukiToolboxRouterHelpers,
	dependencies Dependencies,
	uploadMethod harukiUtils.UploadMethod,
	attempts ...*platform.Attempt,
) (*harukiUtils.HandleDataResult, error) {

	// The wait of a large document for room depends on whether the caller has set a
	// deadline (platform.DocumentBudget), so it does not see this one.
	callerCtx := ctx
	ctx, cancel := context.WithTimeout(ctx, asyncUploadTimeout)
	defer cancel()

	attempt := newAttempt(uploadMethod, len(data))
	if len(attempts) > 0 && attempts[0] != nil {
		attempt = attempts[0]
	}

	uploadCtx, err := buildUploadContext(server, dataType, gameUserID, userID, uploadMethod)
	if err != nil {
		return nil, err
	}
	uploadCtx.Attempt = attempt
	if userID != nil {
		attempt.ActorUserID = *userID
	}
	handler := newUploadDataHandler(helper, dependencies)
	auditWritten := false
	writeUploadAudit := func(success bool, errorMessage *string) {
		if auditWritten {
			return
		}
		finishAttempt(uploadCtx, success)
		dispatchUploadAuditLog(helper, handler.Logger, dependencies.BackgroundTasks, uploadCtx, success, errorMessage)
		auditWritten = true
	}
	fail := func(stage string, result *harukiUtils.HandleDataResult, err error) (*harukiUtils.HandleDataResult, error) {
		uploadCtx.FailureStage = stage
		classifyAttemptFailure(attempt, stage, err)
		if err != nil && handler.Logger != nil {
			handler.Logger.Warnf(
				"Upload failed requestId=%s stage=%s method=%s server=%s dataType=%s expectedGameUserId=%s parsedGameUserId=%s parsedGameUserIdType=%s err=%v",
				attempt.RequestID,
				stage,
				uploadCtx.UploadMethod,
				uploadCtx.Server,
				uploadCtx.DataType,
				uploadCtx.expectedGameUserIDString(),
				uploadCtx.parsedGameUserIDString(),
				uploadCtx.ParsedGameUserIDType,
				err,
			)
		}
		writeUploadAudit(false, buildUploadAuditErrorMessage(err, result))
		if attempt.HTTPStatus == http.StatusServiceUnavailable {
			err = fmt.Errorf("%w: %w", errUploadUnavailable, err)
		}
		return result, err
	}

	placeHeld := false
	takePlace := func() error {
		// What a transfer job uploads exists nowhere else. Neither does a script
		// upload: its stored chunks are gone by now, and iosUploadAssemblySlots
		// limits how many of these wait.
		patient := uploadMethod == harukiUtils.UploadMethodInherit || uploadMethod == harukiUtils.UploadMethodIOSScript
		if err := takeUploadPlace(ctx, patient); err != nil {
			return err
		}
		placeHeld = true
		return nil
	}
	leavePlace := func() {
		if placeHeld {
			placeHeld = false
			<-uploadSemaphore
		}
	}
	defer leavePlace()
	if err := takePlace(); err != nil {
		return fail(uploadStageAdmission, nil, err)
	}

	authorize := func() error {
		if dependencies.ValidateUploadIdentity != nil {
			if err := dependencies.ValidateUploadIdentity(ctx); err != nil {
				return err
			}
		}
		if userID == nil {
			if uploadMethod == harukiUtils.UploadMethodManual || uploadMethod == harukiUtils.UploadMethodOAuth2 || uploadMethod == harukiUtils.UploadMethodIOSScript {
				return errUploadOwnershipMismatch
			}
			return nil // Explicit legacy v2, iOS module proxy and existing inherit paths.
		}
		access, err := helper.DBManager.DB.CanWriteGameAccountData(ctx, *userID, string(server), uploadCtx.expectedGameUserIDString(), string(dataType), time.Now().UTC())
		if err != nil {
			return err
		}
		if !access.Allowed {
			return errUploadOwnershipMismatch
		}
		attempt.ActorUserID = *userID
		attempt.AuthorizationSource = "owner"
		attempt.GrantID = access.GrantID
		if access.ViaGrant {
			attempt.AuthorizationSource = "grant"
		}
		return nil
	}
	if err := authorize(); err != nil {
		return fail(uploadStageAccountPolicy, nil, err)
	}
	loadAccountPolicy := func() error {
		exists, belongs, settings, allowCNMySekai, userBanned, banReason, err := ParseGameAccountSetting(ctx, helper.DBManager.DB, string(uploadCtx.Server), uploadCtx.expectedGameUserIDString(), uploadCtx.UploadMethod, userID)
		if err != nil {
			return err
		}
		if userBanned != nil && *userBanned {
			banMessage := "account owner is banned"
			if banReason != nil && *banReason != "" {
				banMessage += ": " + *banReason
			}
			return fmt.Errorf("%w: %s", errUploadOwnerBanned, banMessage)
		}
		if userID == nil {
			if err := validateGameAccountBelonging(belongs); err != nil {
				return err
			}
		}
		uploadCtx.Settings = settings
		uploadCtx.AllowPublicAPI = determinePublicAPIPermission(exists, uploadCtx.DataType, settings)
		return validateCNMysekaiAccess(uploadCtx.DataType, uploadCtx.Server, allowCNMySekai)
	}
	if err := loadAccountPolicy(); err != nil {
		return fail(uploadStageAccountPolicy, nil, err)
	}

	// A large document waits for room without its place, so that ordinary
	// uploads get past it. Whoever holds a place never waits for room, so the
	// place comes back.
	unpackedMap, releaseDocument, result, err := handler.DecodeUploadData(callerCtx, data, uploadCtx.Server, func(wait func() error) error {
		leavePlace()
		if err := wait(); err != nil {
			return err
		}
		return takePlace()
	})
	defer func() { releaseDocument() }()
	if err != nil {
		return fail(uploadStageDecodePayload, result, err)
	}
	parsedUserID, err := handler.ExtractGameUserIDForExpected(unpackedMap, &uploadCtx.ExpectedGameUserID)
	uploadCtx.ParsedGameUserID = parsedUserID.Value
	uploadCtx.ParsedGameUserIDType = parsedUserID.RawType
	if err != nil {
		return fail(uploadStageValidateIdentity, nil, err)
	}
	if uploadCtx.DataType == harukiUtils.UploadDataTypeMysekaiBirthdayParty && !platform.BirthdayPartyRefreshed(unpackedMap) {
		// Not a failure: nothing is stored, audited or fanned out, and the
		// account's stored birthday party data stays as it was.
		if handler.Logger != nil {
			handler.Logger.Debugf("Upload skipped method=%s server=%s dataType=%s expectedGameUserId=%s reason=%s",
				uploadCtx.UploadMethod, uploadCtx.Server, uploadCtx.DataType, uploadCtx.expectedGameUserIDString(), platform.SkipReasonBirthdayPartyNotRefreshed)
		}
		return nil, &uploadSkippedError{reason: platform.SkipReasonBirthdayPartyNotRefreshed}
	}
	processedData, err := handler.PreHandleData(unpackedMap, &uploadCtx.ExpectedGameUserID, uploadCtx.ParsedGameUserID, uploadCtx.Server, uploadCtx.DataType)
	if err != nil {
		return fail(uploadStagePreprocess, nil, err)
	}
	// Only attribute an identity corroborated by the payload or authenticated ownership.
	attempt.IdentityVerified = (uploadCtx.ParsedGameUserID != nil && *uploadCtx.ParsedGameUserID == uploadCtx.ExpectedGameUserID) || userID != nil
	if err := resolveAttemptOwner(ctx, helper, uploadCtx); err != nil {
		return fail(uploadStageAccountPolicy, nil, err)
	}
	// The account stays reserved until the write: a deletion of its data comes
	// either before the checks below or after what is written here.
	owner := uploadCtx.ToolboxUserID
	var actors []string
	if userID != nil {
		actors = []string{*userID, owner}
	}
	release, err := helper.DBManager.DB.LockGameAccountAndUserMutations(ctx, string(server), uploadCtx.expectedGameUserIDString(), actors...)
	if err != nil {
		return fail(uploadStageAccountPolicy, nil, err)
	}
	defer release()
	if err := resolveAttemptOwner(ctx, helper, uploadCtx); err != nil {
		return fail(uploadStageAccountPolicy, nil, err)
	}
	if userID != nil && uploadCtx.ToolboxUserID != owner {
		return fail(uploadStageAccountPolicy, nil, errUploadOwnershipMismatch)
	}
	if err := authorize(); err != nil {
		return fail(uploadStageAccountPolicy, nil, err)
	}
	if err := loadAccountPolicy(); err != nil {
		return fail(uploadStageAccountPolicy, nil, err)
	}
	if bound := uploadCtx.Settings.BindingID != 0; !bound {
		deleted, err := helper.DBManager.Redis.GameDataDeletedLately(ctx, string(server), uploadCtx.ExpectedGameUserID)
		if err == nil && deleted {
			err = errUploadDataDeleted
		}
		if err != nil {
			return fail(uploadStageAccountPolicy, nil, err)
		}
	}
	if err := persistUpload(handler, ctx, processedData, uploadCtx.Server, uploadCtx.DataType, &uploadCtx.ExpectedGameUserID); err != nil {
		return fail(uploadStagePersist, nil, err)
	}
	release()
	// The data is saved. What is left needs neither the document nor a place
	// among the running uploads, except that a birthday party document is also
	// matched against a subscription.
	if uploadCtx.DataType != harukiUtils.UploadDataTypeMysekaiBirthdayParty {
		processedData = nil
		releaseDocument()
		leavePlace()
	}
	result = &harukiUtils.HandleDataResult{UserID: &uploadCtx.ExpectedGameUserID}
	if err := validateUploadResult(result); err != nil {
		return fail(uploadStageValidateResult, result, err)
	}
	writeUploadAudit(true, nil)
	clearCtx, cancelClear := harukiAPIHelper.CleanupContext(ctx)
	defer cancelClear()
	if err = helper.DBManager.Redis.ClearUploadedGameDataCaches(clearCtx, string(uploadCtx.DataType), string(uploadCtx.Server), uploadCtx.ExpectedGameUserID); err != nil {
		handler.Logger.Warnf("Failed to clear redis cache: %v", err)
	}
	document := releaseDocument
	releaseDocument = func() {}
	handler.RunUploadFanout(data, processedData, uploadCtx.Server, uploadCtx.DataType, &uploadCtx.ExpectedGameUserID, uploadCtx.Settings, uploadCtx.AllowPublicAPI, document)
	return result, nil
}
