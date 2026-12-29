package model

import (
	"fmt"
	"time"
)

type Platform string

const (
	APNS Platform = "apns"
	FCM  Platform = "fcm"
)

type NotificationJobStatus string

const (
	NotificationJobStatusQueued     NotificationJobStatus = "QUEUED"
	NotificationJobStatusScheduled  NotificationJobStatus = "SCHEDULED"
	NotificationJobStatusInProgress NotificationJobStatus = "IN_PROGRESS"
	NotificationJobStatusDispatched NotificationJobStatus = "DISPATCHED"
	NotificationJobStatusCompleted  NotificationJobStatus = "COMPLETED"
	NotificationJobStatusFailed     NotificationJobStatus = "FAILED"
)

type NotificationPayload struct {
	ExpiresAt *time.Time `json:"-"`
	OS        *string    `json:"os,omitempty"`
	Provider  *Platform  `json:"provider,omitempty"`

	Title string `json:"title"`
	Body  string `json:"body"`

	ImageURL string `json:"image_url,omitempty"`
	Sound    string `json:"sound,omitempty"`
	Badge    *int   `json:"badge,omitempty"`

	Data map[string]string `json:"data,omitempty"`

	Silent     bool   `json:"silent,omitempty"`
	CollapseID string `json:"collapse_id,omitempty"`
	Priority   string `json:"priority,omitempty"`
	TTL        int    `json:"ttl,omitempty"`

	ThreadID string `json:"thread_id,omitempty"`
	Category string `json:"category,omitempty"`
}

func ParseNotificationJobStatus(s string) (NotificationJobStatus, error) {
	switch NotificationJobStatus(s) {
	case NotificationJobStatusQueued,
		NotificationJobStatusScheduled,
		NotificationJobStatusInProgress,
		NotificationJobStatusDispatched,
		NotificationJobStatusCompleted,
		NotificationJobStatusFailed:
		return NotificationJobStatus(s), nil
	default:
		return "", fmt.Errorf("invalid notification job status: %q", s)
	}
}
