package model

import (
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
	TenantPushReasonDeliveryUnknown      = "delivery_unknown"
	TenantPushReasonEnqueueFailed        = "enqueue_failed"
	TenantPushReasonExpired              = "expired"

	TenantPushReasonProviderDisabled            = "provider_disabled"
	TenantPushReasonProviderAuthorizationFailed = "provider_authorization_failed"
)

type SendTarget struct {
	ReceiptID string
	Token     string
}

const PushBatchReplay = -1

type PushPlan struct {
	EstimatedMembers int64
	Ordinals         []int
	RouteVersions    map[uuid.UUID]int64
}

type PushBatch struct {
	EstimatedMembers int64
	RouteVersions    map[uuid.UUID]int64
	Job              JobItem
	Ordinal          int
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
