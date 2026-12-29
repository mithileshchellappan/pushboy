package server

import (
	"time"

	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

func formatAPITime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format(time.RFC3339Nano)
}

func formatAPIOptionalTime(value *time.Time) string {
	if value == nil {
		return ""
	}
	return formatAPITime(*value)
}

type publishJobResponse struct {
	Coverage       string
	PendingCount   int
	ID             string
	NotificationID string
	TopicID        string
	UserID         string
	Payload        *model.NotificationPayload
	Status         model.NotificationJobStatus
	TotalCount     int
	SuccessCount   int
	FailureCount   int
	SkippedCount   int `json:",omitempty"`
	UnknownCount   int `json:",omitempty"`
	CreatedAt      string
	CompletedAt    string
	ScheduledAt    string
	ExpiresAt      string
}

func toPublishJobResponse(job storage.PublishJob) publishJobResponse {
	return publishJobResponse{
		Coverage:       job.Coverage,
		PendingCount:   job.TotalCount - job.SuccessCount - job.FailureCount - job.SkippedCount - job.UnknownCount,
		ID:             job.ID,
		NotificationID: job.ID,
		TopicID:        job.TopicID,
		UserID:         job.UserID,
		Payload:        job.Payload,
		Status:         job.Status,
		TotalCount:     job.TotalCount,
		SuccessCount:   job.SuccessCount,
		FailureCount:   job.FailureCount,
		SkippedCount:   job.SkippedCount,
		UnknownCount:   job.UnknownCount,
		CreatedAt:      formatAPITime(job.CreatedAt),
		CompletedAt:    formatAPIOptionalTime(job.CompletedAt),
		ScheduledAt:    formatAPIOptionalTime(job.ScheduledAt),
		ExpiresAt:      formatAPIOptionalTime(job.ExpiresAt),
	}
}
