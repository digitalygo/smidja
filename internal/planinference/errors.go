package planinference

import (
	"context"
	"errors"
)

type Kind string

const (
	KindSessionUnavailable Kind = "session_unavailable"
	KindModelUnavailable   Kind = "model_unavailable"
	KindPlanExhausted      Kind = "plan_exhausted"
	KindIncompleteResponse Kind = "incomplete_response"
	KindClientUnavailable  Kind = "client_unavailable"
	KindMalformedResponse  Kind = "malformed_response"
	KindCancelled          Kind = "cancelled"
	KindInvalidRequest     Kind = "invalid_request"
)

type Error struct {
	kind Kind
}

func (e *Error) Error() string {
	return "planinference: " + string(e.kind)
}

func (e *Error) Kind() Kind {
	return e.kind
}

func (e *Error) Is(target error) bool {
	var other *Error
	if errors.As(target, &other) {
		return other.kind == e.kind
	}
	if e.kind == KindCancelled && (target == context.Canceled || target == context.DeadlineExceeded) {
		return true
	}
	return false
}

var (
	ErrSessionUnavailable = &Error{kind: KindSessionUnavailable}
	ErrModelUnavailable   = &Error{kind: KindModelUnavailable}
	ErrPlanExhausted      = &Error{kind: KindPlanExhausted}
	ErrIncompleteResponse = &Error{kind: KindIncompleteResponse}
	ErrClientUnavailable  = &Error{kind: KindClientUnavailable}
	ErrMalformedResponse  = &Error{kind: KindMalformedResponse}
	ErrCancelled          = &Error{kind: KindCancelled}
	ErrInvalidRequest     = &Error{kind: KindInvalidRequest}
)

type ErrorClassifier interface {
	PlanErrorKind() Kind
}

func knownKind(kind Kind) bool {
	switch kind {
	case KindSessionUnavailable, KindModelUnavailable, KindPlanExhausted, KindIncompleteResponse, KindClientUnavailable, KindMalformedResponse, KindCancelled, KindInvalidRequest:
		return true
	default:
		return false
	}
}

func classifyError(ctx context.Context, err error) *Error {
	if ctx != nil && ctx.Err() != nil {
		return &Error{kind: KindCancelled}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return &Error{kind: KindCancelled}
	}
	var target *Error
	if errors.As(err, &target) && knownKind(target.Kind()) {
		return &Error{kind: target.Kind()}
	}
	var classifier ErrorClassifier
	if errors.As(err, &classifier) {
		if kind := classifier.PlanErrorKind(); knownKind(kind) {
			return &Error{kind: kind}
		}
	}
	return &Error{kind: KindClientUnavailable}
}
