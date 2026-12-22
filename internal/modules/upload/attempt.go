package upload

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	api "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	platform "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/upload"
	utils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/gameaccountbinding"
	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
)

func newAttempt(method utils.UploadMethod, size int) *platform.Attempt {
	a := &platform.Attempt{RequestID: uuid.NewString(), ReceivedAt: time.Now().UTC(), RequestBytes: int64(size)}
	switch method {
	case utils.UploadMethodManual:
		a.AuthMethod = "browser_session"
	case utils.UploadMethodOAuth2:
		a.AuthMethod = "oauth2"
	case utils.UploadMethodIOSScript:
		a.AuthMethod = "ios_user_code"
	case utils.UploadMethodIOSProxy:
		a.AuthMethod = "game_session_proxy"
	case utils.UploadMethodInternal:
		a.AuthMethod = internalUploadAuthMethod
	}
	if method == utils.UploadMethodInherit || method == utils.UploadMethodInternal {
		a.Client.Platform = "not_applicable"
	}
	return a
}

// newRequestAttempt is newAttempt for an upload that one request brings: the
// attempt is logged under the ID of the request.
func newRequestAttempt(c fiber.Ctx, method utils.UploadMethod, size int) *platform.Attempt {
	a := newAttempt(method, size)
	a.RequestID = api.RequestID(c)
	return a
}

func classifyAttemptFailure(a *platform.Attempt, stage string, err error) {
	a.FailureStage = stage
	a.ErrorCode = "invalid_upload_payload"
	a.HTTPStatus = 400
	a.Retryable = false
	switch {
	case errors.Is(err, errUploadOwnershipMismatch), errors.Is(err, errUploadOwnerBanned), errors.Is(err, errUploadCNMysekaiDenied):
		a.ErrorCode = "upload_not_allowed"
		a.HTTPStatus = 403
	case platform.DocumentTooLarge(err):
		a.HTTPStatus = 413
	case errors.Is(err, errUploadsBusy), stage == uploadStageAccountPolicy,
		// Decoding only waits for others (platform.DocumentBudget).
		stage == uploadStageDecodePayload && (errors.Is(err, platform.ErrLargeDocumentsBusy) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)):
		a.ErrorCode = "temporarily_unavailable"
		a.HTTPStatus = 503
		a.Retryable = true
	case stage == uploadStagePersist || stage == uploadStageValidateResult:
		// A write may have committed before its error reached us.
		a.ErrorCode = "internal_error"
		a.HTTPStatus = 500
	}
}

func resolveAttemptOwner(ctx context.Context, helper *api.HarukiToolboxRouterHelpers, uc *uploadContext) error {
	if !uc.Attempt.IdentityVerified {
		uc.ToolboxUserID = ""
		return nil
	}
	binding, err := helper.DBManager.DB.GameAccountBinding.Query().Where(
		gameaccountbinding.ServerEQ(string(uc.Server)), gameaccountbinding.GameUserIDEQ(uc.expectedGameUserIDString()),
	).WithUser().Only(ctx)
	if postgresql.IsNotFound(err) {
		uc.ToolboxUserID = ""
		return nil
	}
	if err != nil {
		return err
	}
	uc.ToolboxUserID = ""
	if binding.Edges.User != nil {
		uc.ToolboxUserID = strings.Clone(binding.Edges.User.ID)
	}
	return nil
}

func finishAttempt(uc *uploadContext, success bool) {
	if uc.Attempt == nil {
		return
	}
	uc.Attempt.DurationMS = max(0, time.Since(uc.Attempt.ReceivedAt).Milliseconds())
	if success {
		uc.Attempt.HTTPStatus = 200
		uc.Attempt.ErrorCode = ""
		uc.Attempt.FailureStage = ""
		uc.Attempt.Retryable = false
	}
}

func uploadAttemptRequestID(uc *uploadContext) *string {
	if uc.Attempt == nil {
		return nil
	}
	id := uc.Attempt.RequestID
	return &id
}

func applyAttemptLogFields(create *postgresql.UploadLogCreate, uc *uploadContext) {
	a := uc.Attempt
	if a == nil {
		return
	}
	create.SetReceivedAt(a.ReceivedAt).SetRequestID(a.RequestID).SetRequestBytes(a.RequestBytes).
		SetProcessingDurationMs(a.DurationMS).SetIdentityVerified(a.IdentityVerified).
		SetClaimedGameUserID(uc.expectedGameUserIDString())
	if a.ActorUserID != "" {
		create.SetActorUserID(a.ActorUserID)
	}
	if a.AuthMethod != "" {
		create.SetAuthMethod(a.AuthMethod)
	}
	if a.AuthorizationSource != "" {
		create.SetAuthorizationSource(a.AuthorizationSource)
	}
	if a.GrantID != 0 {
		create.SetGrantID(a.GrantID)
	}
	m := a.Client
	setters := []struct {
		value string
		set   func(string) *postgresql.UploadLogCreate
	}{
		{m.Name, create.SetClientName}, {m.Version, create.SetClientVersion}, {m.Channel, create.SetClientChannel},
		{m.Format, create.SetClientMetadataFormat}, {m.Protocol, create.SetProtocolVersion}, {m.Platform, create.SetPlatform},
		{m.OSVersion, create.SetOsVersion}, {m.OSBuild, create.SetOsBuild}, {m.OSArch, create.SetOsArch}, {m.AppArch, create.SetAppArch},
		{m.OAuthClientID, create.SetOauthClientID}, {a.FailureStage, create.SetFailureStage}, {a.ErrorCode, create.SetErrorCode},
	}
	for _, s := range setters {
		if s.value != "" {
			s.set(s.value)
		}
	}
}

// uploadFailure is the public status and error code of a failed upload, the
// ones the HarukiProxy v3 API already reports (invalid_upload_payload,
// upload_not_allowed, temporarily_unavailable, internal_error).
func uploadFailure(attempt *platform.Attempt) (int, string) {
	if attempt == nil || attempt.ErrorCode == "" || attempt.HTTPStatus < 400 {
		return http.StatusInternalServerError, "internal_error"
	}
	return attempt.HTTPStatus, attempt.ErrorCode
}
