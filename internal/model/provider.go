package model

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
)

var (
	ErrProviderAuthorization        = errors.New("provider authorization failed")
	ErrProviderUnavailable          = errors.New("provider unavailable before submission")
	ErrProviderTransientRefusal     = errors.New("provider temporarily refused delivery")
	ErrProviderRouteUnavailable     = errors.New("tenant provider route unavailable")
	ErrProviderAdmission            = errors.New("provider delivery is no longer eligible")
	ErrProviderAdmissionCheck       = errors.New("provider delivery eligibility check failed")
	ErrProviderInvalidToken         = errors.New("provider rejected the registration token")
	ErrProviderRegistrationMismatch = errors.New("registration does not match provider route")
	ErrProviderThirdPartyAuth       = errors.New("third-party push credentials rejected")
	ErrProviderPayloadTooLarge      = errors.New("notification exceeds provider payload limit")
	ErrProviderBadCollapseID        = errors.New("invalid provider collapse identifier")
	ErrProviderFailed               = errors.New("provider request failed")
	ErrProviderOutcomeUnknown       = errors.New("provider delivery outcome unknown")
)

type TokenInvalidSince struct {
	Time time.Time
}

func (e *TokenInvalidSince) Error() string { return ErrProviderInvalidToken.Error() }
func (e *TokenInvalidSince) Unwrap() error { return ErrProviderInvalidToken }

type ProviderRetryAfter struct {
	Time    time.Time
	Backoff time.Duration
}

func (e *ProviderRetryAfter) Error() string { return ErrProviderTransientRefusal.Error() }
func (e *ProviderRetryAfter) Unwrap() error { return ErrProviderTransientRefusal }

type ProviderRef struct {
	TenantID uuid.UUID
	RouteID  uuid.UUID
}

type ProviderAdmission func(context.Context) error

func (admit ProviderAdmission) Check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if admit == nil {
		return nil
	}
	if err := admit(ctx); err != nil {
		if errors.Is(err, ErrProviderAdmission) {
			return ErrProviderAdmission
		}
		return ErrProviderAdmissionCheck
	}
	return ctx.Err()
}

func SafeProviderError(err error) error {
	if err == nil {
		return nil
	}
	var retryAfter *ProviderRetryAfter
	if errors.As(err, &retryAfter) {
		return retryAfter
	}
	for _, safe := range []error{
		ErrProviderOutcomeUnknown, ErrProviderAdmission, ErrProviderAdmissionCheck, ErrProviderAuthorization,
		ErrProviderRouteUnavailable, ErrProviderUnavailable, ErrProviderTransientRefusal, ErrProviderInvalidToken,
		ErrProviderRegistrationMismatch, ErrProviderThirdPartyAuth, ErrProviderPayloadTooLarge, ErrProviderBadCollapseID,
	} {
		if errors.Is(err, safe) {
			return safe
		}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return ErrProviderUnavailable
	}
	return ErrProviderFailed
}
