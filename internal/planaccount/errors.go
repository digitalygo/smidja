package planaccount

import (
	"context"
	"errors"
)

type Code string

const (
	CodeInvalidArgument        Code = "invalid_argument"
	CodeStateCorrupt           Code = "state_corrupt"
	CodeStateInsecure          Code = "state_insecure"
	CodeNotSignedIn            Code = "not_signed_in"
	CodeAlreadySignedIn        Code = "already_signed_in"
	CodeCancelled              Code = "cancelled"
	CodeBrowserOpenFailed      Code = "browser_open_failed"
	CodeInvalidCallback        Code = "invalid_callback"
	CodeStateMismatch          Code = "state_mismatch"
	CodeAccessDenied           Code = "access_denied"
	CodeAuthorizationFailed    Code = "authorization_failed"
	CodeRegistrationIncomplete Code = "registration_incomplete"
	CodeClientMismatch         Code = "client_mismatch"
	CodeIdentityMismatch       Code = "identity_mismatch"
	CodeEndpointInvalid        Code = "endpoint_invalid"
	CodeDiscoveryUnavailable   Code = "discovery_unavailable"
	CodeJWKSUnavailable        Code = "jwks_unavailable"
	CodeIDTokenInvalid         Code = "id_token_invalid"
	CodeTokenResponseInvalid   Code = "token_response_invalid"
	CodeTokenExchangeFailed    Code = "token_exchange_failed"
	CodeScopeNotGranted        Code = "scope_not_granted"
	CodePlanNotEnabled         Code = "plan_not_enabled"
	CodeRefreshNotYetAvailable Code = "refresh_not_yet_available"
	CodeRefreshTokenUnusable   Code = "refresh_token_unusable"
	CodeInvalidClient          Code = "invalid_client"
	CodeRevocationUnconfirmed  Code = "revocation_unconfirmed"
	CodeTemporaryFailure       Code = "temporary_failure"
	CodeConfirmationRequired   Code = "confirmation_required"
	CodeConfirmationDeclined   Code = "confirmation_declined"
	CodeLoginTimeout           Code = "login_timeout"
)

type Error struct {
	Code Code
}

func (e *Error) Error() string {
	if e == nil {
		return "planaccount: "
	}
	return "planaccount: " + string(e.Code)
}

func (e *Error) Is(target error) bool {
	if e == nil {
		return false
	}
	var other *Error
	if errors.As(target, &other) {
		return other != nil && other.Code == e.Code
	}
	if e.Code == CodeCancelled {
		return target == context.Canceled || target == context.DeadlineExceeded
	}
	return false
}

var (
	ErrInvalidArgument        = &Error{Code: CodeInvalidArgument}
	ErrStateCorrupt           = &Error{Code: CodeStateCorrupt}
	ErrStateInsecure          = &Error{Code: CodeStateInsecure}
	ErrNotSignedIn            = &Error{Code: CodeNotSignedIn}
	ErrAlreadySignedIn        = &Error{Code: CodeAlreadySignedIn}
	ErrCancelled              = &Error{Code: CodeCancelled}
	ErrBrowserOpenFailed      = &Error{Code: CodeBrowserOpenFailed}
	ErrInvalidCallback        = &Error{Code: CodeInvalidCallback}
	ErrStateMismatch          = &Error{Code: CodeStateMismatch}
	ErrAccessDenied           = &Error{Code: CodeAccessDenied}
	ErrAuthorizationFailed    = &Error{Code: CodeAuthorizationFailed}
	ErrRegistrationIncomplete = &Error{Code: CodeRegistrationIncomplete}
	ErrClientMismatch         = &Error{Code: CodeClientMismatch}
	ErrIdentityMismatch       = &Error{Code: CodeIdentityMismatch}
	ErrEndpointInvalid        = &Error{Code: CodeEndpointInvalid}
	ErrDiscoveryUnavailable   = &Error{Code: CodeDiscoveryUnavailable}
	ErrJWKSUnavailable        = &Error{Code: CodeJWKSUnavailable}
	ErrIDTokenInvalid         = &Error{Code: CodeIDTokenInvalid}
	ErrTokenResponseInvalid   = &Error{Code: CodeTokenResponseInvalid}
	ErrTokenExchangeFailed    = &Error{Code: CodeTokenExchangeFailed}
	ErrScopeNotGranted        = &Error{Code: CodeScopeNotGranted}
	ErrPlanNotEnabled         = &Error{Code: CodePlanNotEnabled}
	ErrRefreshNotYetAvailable = &Error{Code: CodeRefreshNotYetAvailable}
	ErrRefreshTokenUnusable   = &Error{Code: CodeRefreshTokenUnusable}
	ErrInvalidClient          = &Error{Code: CodeInvalidClient}
	ErrRevocationUnconfirmed  = &Error{Code: CodeRevocationUnconfirmed}
	ErrTemporaryFailure       = &Error{Code: CodeTemporaryFailure}
	ErrConfirmationRequired   = &Error{Code: CodeConfirmationRequired}
	ErrConfirmationDeclined   = &Error{Code: CodeConfirmationDeclined}
	ErrLoginTimeout           = &Error{Code: CodeLoginTimeout}
)

func CodeOf(err error) Code {
	if err == nil {
		return ""
	}
	var coded *Error
	if errors.As(err, &coded) && coded != nil {
		return coded.Code
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return CodeCancelled
	}
	return ""
}

func codeError(code Code) error {
	return &Error{Code: code}
}
