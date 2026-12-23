package model

import (
	"errors"
	"time"

	"github.com/google/uuid"
)

type JobType string

const JobTypePush JobType = "push"

type DeliveryStatus string

const (
	DeliveryStatusPending DeliveryStatus = "PENDING"
	DeliveryStatusSkipped DeliveryStatus = "SKIPPED"
	DeliveryStatusUnknown DeliveryStatus = "UNKNOWN"
	DeliveryStatusFailed  DeliveryStatus = "FAILED"
	DeliveryStatusSuccess DeliveryStatus = "SUCCESS"
)

const (
	TenantPushReasonRecipientStale       = "recipient_stale"
	TenantPushReasonProviderRejected     = "provider_rejected"
	TenantPushReasonProviderUnavailable  = "provider_unavailable"
	TenantPushReasonInvalidRegistration  = "invalid_registration"
	TenantPushReasonRegistrationMismatch = "registration_mismatch"
	TenantPushReasonThirdPartyAuth       = "third_party_auth_failed"
	TenantPushReasonPayloadTooLarge      = "payload_too_large"
	TenantPushReasonBadCollapseID        = "invalid_collapse_id"
	TenantPushReasonDeliveryUnknown      = "delivery_unknown"
	TenantPushReasonEnqueueFailed        = "enqueue_failed"

	TenantPushReasonProviderDisabled            = "provider_disabled"
	TenantPushReasonProviderAuthorizationFailed = "provider_authorization_failed"
)

// SetProviderRejection records only the provider errors safe to expose in receipts.
func (r *DeliveryReceipt) SetProviderRejection(err error) {
	switch {
	case errors.Is(err, ErrProviderRegistrationMismatch):
		r.StatusReason = TenantPushReasonRegistrationMismatch
		r.InvalidateRegistration = true
	case errors.Is(err, ErrProviderInvalidToken):
		r.StatusReason = TenantPushReasonInvalidRegistration
		r.InvalidateRegistration = true
		var dated *TokenInvalidSince
		if errors.As(err, &dated) {
			r.TokenInvalidSince = &dated.Time
		}
	case errors.Is(err, ErrProviderThirdPartyAuth):
		r.StatusReason = TenantPushReasonThirdPartyAuth
	case errors.Is(err, ErrProviderPayloadTooLarge):
		r.StatusReason = TenantPushReasonPayloadTooLarge
	case errors.Is(err, ErrProviderBadCollapseID):
		r.StatusReason = TenantPushReasonBadCollapseID
	default:
		r.StatusReason = TenantPushReasonProviderRejected
	}
}

func (r DeliveryReceipt) RejectedRegistration() bool {
	return r.Status == DeliveryStatusFailed && r.InvalidateRegistration &&
		(r.StatusReason == TenantPushReasonInvalidRegistration || r.StatusReason == TenantPushReasonRegistrationMismatch)
}

type SendTarget struct {
	ReceiptID string
	Token     string
}

type SendTask struct {
	Target SendTarget
	Job    *JobItem
}

type JobItem struct {
	ID      string
	JobType JobType
	Payload *NotificationPayload

	TenantID uuid.UUID
	TopicID  string
	UserID   string
}

type SendOutcome struct {
	Task    SendTask
	Receipt DeliveryReceipt
}

type DeliveryReceipt struct {
	ID                          string
	JobID                       string
	TokenID                     string
	Status                      DeliveryStatus
	StatusReason                string
	DispatchedAt                time.Time
	TenantID                    uuid.UUID
	ClaimID                     uuid.UUID
	InvalidateRegistration      bool
	AdmittedRegistrationVersion int64
	TokenInvalidSince           *time.Time
	RetryLimit                  int
	RetryAt                     time.Time
	RetryBackoff                time.Duration
}
