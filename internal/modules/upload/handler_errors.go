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
	case harukiDataHandler.DocumentTooLarge(err):
		return fiber.NewError(fiber.StatusRequestEntityTooLarge, "upload is too large")
	case errors.Is(err, harukiDataHandler.ErrLargeDocumentsBusy):
		return fiber.NewError(fiber.StatusServiceUnavailable, "too many large uploads are being processed, please try again later")
	default:
		return nil
	}
}

// uploadBusyRetryAfter is the Retry-After, in seconds, of an upload refused
// only because of others: about the time a large one takes.
const uploadBusyRetryAfter = "10"

func uploadProcessingErrorResponse(c fiber.Ctx, mapped *fiber.Error) error {
	if mapped.Code == fiber.StatusServiceUnavailable {
		c.Set(fiber.HeaderRetryAfter, uploadBusyRetryAfter)
	}
	return harukiAPIHelper.Responses.UpdatedDataResponse[string](c, mapped.Code, mapped.Message, nil)
}

func validateUploadResult(result *harukiUtils.HandleDataResult) error {
	if result.Status != nil && *result.Status != 200 {
		return errors.New("upload failed with status: " + strconv.Itoa(*result.Status))
	}
	return nil
}
