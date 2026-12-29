package storage

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/model"
)

type PageCursor struct {
	SortValue time.Time
	ID        string
}

type PageQuery struct {
	Limit  int
	Cursor PageCursor
}

type TopicListQuery struct {
	Limit   int
	AfterID *string
}

type NotificationListQuery struct {
	Limit  int
	Cursor PageCursor
	Status model.NotificationJobStatus
}

type Topic struct {
	ID                    string
	Name                  string
	NormalSubscriberCount int64
}

type TenantTopicMembership struct {
	TopicID                  string     `json:"topicId"`
	NormalSubscribedAt       *time.Time `json:"normalSubscribedAt"`
	LiveActivitySubscribedAt *time.Time `json:"liveActivitySubscribedAt"`
}

const (
	TopicMembershipLaneAll          = "all"
	TopicMembershipLaneNormal       = "normal"
	TopicMembershipLaneLiveActivity = "liveActivity"
)

type PushSchedule struct {
	ScheduledAt *time.Time
	ExpiresAt   *time.Time
}

type PublishJob struct {
	Coverage     string
	TenantID     uuid.UUID
	ID           string
	TopicID      string
	UserID       string
	Payload      *model.NotificationPayload
	Status       model.NotificationJobStatus
	TotalCount   int
	SuccessCount int
	FailureCount int
	SkippedCount int
	UnknownCount int
	CreatedAt    time.Time
	CompletedAt  *time.Time
	ScheduledAt  *time.Time
	ExpiresAt    *time.Time
}

type LiveActivityJob struct {
	TenantID      uuid.UUID
	UserUID       uuid.UUID
	TenantTopicID string
	ID            string
	ActivityID    string
	ActivityType  string
	Status        model.LiveActivityJobStatus
	LatestPayload json.RawMessage
	Options       json.RawMessage
	CreatedAt     time.Time
	UpdatedAt     time.Time
	ExpiresAt     *time.Time
	ClosedAt      *time.Time
}

type LiveActivityDispatch struct {
	TenantID          uuid.UUID
	OperationID       uuid.UUID
	ID                string
	LiveActivityJobID string
	Action            model.LiveActivityAction
	Payload           json.RawMessage
	Options           json.RawMessage
	Status            string
	TotalCount        int
	SuccessCount      int
	FailureCount      int
	SkippedCount      int
	UnknownCount      int
	CreatedAt         time.Time
	CompletedAt       *time.Time
}

type errorCollection struct {
	AlreadyExists error
	Conflict      error
	NotFound      error
}

var Errors = errorCollection{
	AlreadyExists: errors.New("resource already exists"),
	Conflict:      errors.New("resource is in use"),
	NotFound:      errors.New("resource not found"),
}
