package api

import "github.com/gofiber/fiber/v3"

// MessageMailboxRefused answers a request for a mail that the mailbox of this address does
// not take (422). The page asks for another address; trying again does not help.
const MessageMailboxRefused = "this mailbox does not accept our emails"

// ResponseBuilder owns typed response construction and HTTP serialization.
// It is stateless and can be shared across requests.
type ResponseBuilder struct{}

var Responses ResponseBuilder

func (ResponseBuilder) NewResponse[T any](status int, message string, data *T) *GenericResponse[T] {
	return &GenericResponse[T]{
		Status:      status,
		Message:     message,
		UpdatedData: data,
	}
}

func (ResponseBuilder) UpdatedDataResponse[T any](c fiber.Ctx, status int, message string, data *T) error {
	return c.Status(status).JSON(Responses.NewResponse(status, message, data))
}

func (ResponseBuilder) ResponseWithStruct[T any](c fiber.Ctx, status int, data T) error {
	return c.Status(status).JSON(data)
}

// The Error helpers write the answer and return nil once it is written, so
// their result says nothing about success. Only a handler may return it. A
// function that loads or checks something for a handler returns *fiber.Error
// (or a handled flag) instead, and the handler answers with RespondError:
// otherwise its caller takes the written error for success and overwrites it.

// RespondError answers with the status and message of err.
func RespondError(c fiber.Ctx, err *fiber.Error) error {
	SetErrorCause(c, err)
	return Responses.UpdatedDataResponse[string](c, err.Code, err.Message, nil)
}

func ErrorBadRequest(c fiber.Ctx, message string) error {
	return Responses.UpdatedDataResponse[string](c, fiber.StatusBadRequest, message, nil)
}

func ErrorUnauthorized(c fiber.Ctx, message string) error {
	return Responses.UpdatedDataResponse[string](c, fiber.StatusUnauthorized, message, nil)
}

func ErrorForbidden(c fiber.Ctx, message string) error {
	return Responses.UpdatedDataResponse[string](c, fiber.StatusForbidden, message, nil)
}

func ErrorNotFound(c fiber.Ctx, message string) error {
	return Responses.UpdatedDataResponse[string](c, fiber.StatusNotFound, message, nil)
}

func ErrorServiceUnavailable(c fiber.Ctx, message string) error {
	return Responses.UpdatedDataResponse[string](c, fiber.StatusServiceUnavailable, message, nil)
}

// ErrorInternal answers 500. cause says what failed, for the log only (see
// LogInternalErrors): the client gets message and nothing of the cause.
func ErrorInternal(c fiber.Ctx, cause error, message string) error {
	setErrorCause(c, cause, message)
	return Responses.UpdatedDataResponse[string](c, fiber.StatusInternalServerError, message, nil)
}

func (ResponseBuilder) SuccessResponse[T any](c fiber.Ctx, message string, data *T) error {
	return Responses.UpdatedDataResponse(c, fiber.StatusOK, message, data)
}
