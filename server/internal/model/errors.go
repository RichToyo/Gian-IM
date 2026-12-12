package model

import (
	"errors"
	"fmt"
	"net/http"
)

// ErrorCode enumerates all 27 canonical Gian-IM v0.1 server error codes.
type ErrorCode string

const (
	CodeAuthMissingHeaders         ErrorCode = "AUTH_MISSING_HEADERS"
	CodeAuthInvalidTimestamp       ErrorCode = "AUTH_INVALID_TIMESTAMP"
	CodeAuthTimestampSkew          ErrorCode = "AUTH_TIMESTAMP_SKEW"
	CodeAuthNonceReplay            ErrorCode = "AUTH_NONCE_REPLAY"
	CodeAuthInvalidSignature       ErrorCode = "AUTH_INVALID_SIGNATURE"
	CodeAuthDeviceRevoked          ErrorCode = "AUTH_DEVICE_REVOKED"
	CodeAuthMemberOffboarded       ErrorCode = "AUTH_MEMBER_OFFBOARDED"
	CodeEnrollmentCodeInvalid      ErrorCode = "ENROLLMENT_CODE_INVALID"
	CodeEnrollmentCodeExpired      ErrorCode = "ENROLLMENT_CODE_EXPIRED"
	CodeEnrollmentCodeConsumed     ErrorCode = "ENROLLMENT_CODE_CONSUMED"
	CodePublicKeyAlreadyRegistered ErrorCode = "PUBLIC_KEY_ALREADY_REGISTERED"
	CodeForbidden                  ErrorCode = "FORBIDDEN"
	CodeNotConversationMember      ErrorCode = "NOT_CONVERSATION_MEMBER"
	CodeBotNotFound                ErrorCode = "BOT_NOT_FOUND"
	CodeBotHostMismatch            ErrorCode = "BOT_HOST_MISMATCH"
	CodeBotOffboarded              ErrorCode = "BOT_OFFBOARDED"
	CodeInvalidArgument            ErrorCode = "INVALID_ARGUMENT"
	CodePayloadTooLarge            ErrorCode = "PAYLOAD_TOO_LARGE"
	CodeNotFound                   ErrorCode = "NOT_FOUND"
	CodeHandleAlreadyTaken         ErrorCode = "HANDLE_ALREADY_TAKEN"
	CodeConflict                   ErrorCode = "CONFLICT"
	CodeIdempotencyConflict        ErrorCode = "IDEMPOTENCY_CONFLICT"
	CodeDMMutationNotAllowed       ErrorCode = "DM_MUTATION_NOT_ALLOWED"
	CodeMemberOffboarded           ErrorCode = "MEMBER_OFFBOARDED"
	CodeRateLimited                ErrorCode = "RATE_LIMITED"
	CodeInternalError              ErrorCode = "INTERNAL_ERROR"
	CodeServiceUnavailable         ErrorCode = "SERVICE_UNAVAILABLE"
)

// AllErrorCodes returns all 27 canonical server error codes mapped to their HTTP status codes.
var AllErrorCodes = map[ErrorCode]int{
	CodeAuthMissingHeaders:         http.StatusUnauthorized,
	CodeAuthInvalidTimestamp:       http.StatusUnauthorized,
	CodeAuthTimestampSkew:          http.StatusUnauthorized,
	CodeAuthNonceReplay:            http.StatusUnauthorized,
	CodeAuthInvalidSignature:       http.StatusUnauthorized,
	CodeAuthDeviceRevoked:          http.StatusUnauthorized,
	CodeAuthMemberOffboarded:       http.StatusForbidden,
	CodeEnrollmentCodeInvalid:      http.StatusUnauthorized,
	CodeEnrollmentCodeExpired:      http.StatusGone,
	CodeEnrollmentCodeConsumed:     http.StatusConflict,
	CodePublicKeyAlreadyRegistered: http.StatusConflict,
	CodeForbidden:                  http.StatusForbidden,
	CodeNotConversationMember:      http.StatusForbidden,
	CodeBotNotFound:                http.StatusNotFound,
	CodeBotHostMismatch:            http.StatusForbidden,
	CodeBotOffboarded:              http.StatusForbidden,
	CodeInvalidArgument:            http.StatusBadRequest,
	CodePayloadTooLarge:            http.StatusRequestEntityTooLarge,
	CodeNotFound:                   http.StatusNotFound,
	CodeHandleAlreadyTaken:         http.StatusConflict,
	CodeConflict:                   http.StatusConflict,
	CodeIdempotencyConflict:        http.StatusConflict,
	CodeDMMutationNotAllowed:       http.StatusConflict,
	CodeMemberOffboarded:           http.StatusConflict,
	CodeRateLimited:                http.StatusTooManyRequests,
	CodeInternalError:              http.StatusInternalServerError,
	CodeServiceUnavailable:         http.StatusServiceUnavailable,
}

func (c ErrorCode) HTTPStatus() int {
	if status, ok := AllErrorCodes[c]; ok {
		return status
	}
	return http.StatusInternalServerError
}

type ErrorBody struct {
	Code    ErrorCode      `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}

type ErrorEnvelope struct {
	Error ErrorBody `json:"error"`
}

type AppError struct {
	Code    ErrorCode
	Message string
	Details map[string]any
	Cause   error
}

func (e *AppError) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("%s: %s (%v)", e.Code, e.Message, e.Cause)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func (e *AppError) Unwrap() error {
	return e.Cause
}

func (e *AppError) HTTPStatus() int {
	return e.Code.HTTPStatus()
}

func (e *AppError) Envelope() ErrorEnvelope {
	return ErrorEnvelope{
		Error: ErrorBody{
			Code:    e.Code,
			Message: e.Message,
			Details: e.Details,
		},
	}
}

func NewError(code ErrorCode, message string) *AppError {
	return &AppError{Code: code, Message: message}
}

func NewErrorWithDetails(code ErrorCode, message string, details map[string]any) *AppError {
	return &AppError{Code: code, Message: message, Details: details}
}

func WrapError(code ErrorCode, message string, cause error) *AppError {
	return &AppError{Code: code, Message: message, Cause: cause}
}

func AsAppError(err error) (*AppError, bool) {
	var ae *AppError
	if errors.As(err, &ae) {
		return ae, true
	}
	return nil, false
}
