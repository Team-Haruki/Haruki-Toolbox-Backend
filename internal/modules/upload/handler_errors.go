package upload

import (
	"errors"
	"strconv"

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
	default:
		return nil
	}
}

func validateUploadResult(result *harukiUtils.HandleDataResult) error {
	if result.Status != nil && *result.Status != 200 {
		return errors.New("upload failed with status: " + strconv.Itoa(*result.Status))
	}
	return nil
}
