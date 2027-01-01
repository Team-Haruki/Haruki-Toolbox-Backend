package upload

import (
	"errors"
	"strconv"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiDataHandler "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/upload"
	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"

	"github.com/gofiber/fiber/v3"
)

func mapUploadProcessingError(err error) *fiber.Error {
	switch {
	case errors.Is(err, errUploadOwnershipMismatch):
		return fiber.NewError(fiber.StatusForbidden, "upload is not allowed for this bound account")
	case errors.Is(err, errUploadOwnerBanned):
		return fiber.NewError(fiber.StatusForbidden, "account owner is banned")
	case errors.Is(err, errUploadCNMysekaiDenied):
		return fiber.NewError(fiber.StatusForbidden, "cn mysekai upload is not allowed")
	case errors.Is(err, harukiDataHandler.ErrMysekaiPhotoMissing):
		return fiber.NewError(fiber.StatusBadRequest, "the MySekai data has no photo yet: finish the photo mission of the MySekai tutorial first")
	case harukiDataHandler.DocumentTooLarge(err):
		return fiber.NewError(fiber.StatusRequestEntityTooLarge, "upload is too large")
	case errors.Is(err, harukiDataHandler.ErrLargeDocumentsBusy):
		return fiber.NewError(fiber.StatusServiceUnavailable, "too many large uploads are being processed, please try again later")
	case errors.Is(err, errUploadsBusy):
		return fiber.NewError(fiber.StatusServiceUnavailable, "too many uploads are being processed, please try again later")
	case errors.Is(err, errUploadUnavailable):
		return fiber.NewError(fiber.StatusServiceUnavailable, "upload is temporarily unavailable, please try again later")
	default:
		return nil
	}
}

// The public reasons of a failed upload.
const (
	failureReasonCNMysekai           = "cn_mysekai_not_allowed"
	failureReasonMysekaiPhotoMissing = "mysekai_photo_missing"
)

// uploadFailureReason is the public reason that goes with the error code of a
// failed upload, or "". A failure has one where the sender can do something else
// than for the others with its code: stop sending CN MySekai (with
// upload_not_allowed), or have the player take a photo in the game first (with
// invalid_upload_payload). The error code stays the same for clients that do not
// know the reason.
func uploadFailureReason(err error) string {
	switch {
	case errors.Is(err, errUploadCNMysekaiDenied):
		return failureReasonCNMysekai
	case errors.Is(err, harukiDataHandler.ErrMysekaiPhotoMissing):
		return failureReasonMysekaiPhotoMissing
	}
	return ""
}

// uploadFailureData is the updatedData of a failed iOS script upload.
type uploadFailureData struct {
	Reason string `json:"reason"`
}

func uploadFailureDataFor(err error) *uploadFailureData {
	if reason := uploadFailureReason(err); reason != "" {
		return &uploadFailureData{Reason: reason}
	}
	return nil
}

// uploadBusyRetryAfter is the Retry-After, in seconds, of every 503 to an upload:
// about the time a large one takes.
const uploadBusyRetryAfter = "10"

func setUploadRetryAfter(c fiber.Ctx, status int) {
	if status == fiber.StatusServiceUnavailable {
		c.Set(fiber.HeaderRetryAfter, uploadBusyRetryAfter)
	}
}

func uploadProcessingErrorResponse(c fiber.Ctx, mapped *fiber.Error) error {
	setUploadRetryAfter(c, mapped.Code)
	return harukiAPIHelper.Responses.UpdatedDataResponse[string](c, mapped.Code, mapped.Message, nil)
}

func validateUploadResult(result *harukiUtils.HandleDataResult) error {
	if result.Status != nil && *result.Status != 200 {
		return errors.New("upload failed with status: " + strconv.Itoa(*result.Status))
	}
	return nil
}
