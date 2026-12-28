package model

import (
	"time"

	"github.com/google/uuid"
)

type DeliveryStatus string

const (
	DeliveryStatusPending DeliveryStatus = "PENDING"
	DeliveryStatusSkipped DeliveryStatus = "SKIPPED"
	DeliveryStatusUnknown DeliveryStatus = "UNKNOWN"
	DeliveryStatusFailed  DeliveryStatus = "FAILED"
	DeliveryStatusSuccess DeliveryStatus = "SUCCESS"
)

const (
	TenantPushReasonRecipientStale      = "recipient_stale"
	TenantPushReasonProviderRejected    = "provider_rejected"
	TenantPushReasonProviderUnavailable = "provider_unavailable"
	TenantPushReasonMismatch            = "registration_mismatch"
	TenantPushReasonThirdPartyAuth      = "third_party_auth_failed"
	TenantPushReasonInvalidRegistration = "invalid_registration"
	TenantPushReasonDeliveryUnknown     = "delivery_unknown"

	TenantPushReasonProviderDisabled            = "provider_disabled"
	TenantPushReasonProviderAuthorizationFailed = "provider_authorization_failed"
)

type SendTarget struct {
	ReceiptID string
	Token     string
}

type PushPlan struct {
	EstimatedMembers int64
	Ordinals         []int
	RouteVersions    map[uuid.UUID]int64
}

type PushBatch struct {
	Generation       int64
	RetryLimit       int
	EstimatedMembers int64
	RouteVersions    map[uuid.UUID]int64
	Job              JobItem
	Ordinal          int
}

type JobItem struct {
	ID       string
	Payload  *NotificationPayload
	TenantID uuid.UUID
}

type DeliveryReceipt struct {
	ID                     string
	JobID                  string
	Status                 DeliveryStatus
	StatusReason           string
	DispatchedAt           time.Time
	TenantID               uuid.UUID
	ClaimID                uuid.UUID
	InvalidateRegistration bool
	TokenInvalidSince      *time.Time
	RetryLimit             int
	RetryAt                time.Time
	RetryBackoff           time.Duration
}
