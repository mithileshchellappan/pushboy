package model

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

type LAJobItem struct {
	TenantID   uuid.UUID
	ID         string
	Action     LiveActivityAction
	JobID      string
	DispatchID string
	ActivityID string
	Activity   string
	Payload    json.RawMessage
	Options    json.RawMessage

	TopicID    string
	UserID     string
	TotalCount int
	CreatedAt  time.Time

	ChannelID string
}

type LASendTask struct {
	Target SendTarget
	LAJob  *LAJobItem

	SupportsBroadcastChannels bool
	ChannelID                 string
}

type LASendOutcome struct {
	Task           LASendTask
	Receipt        DeliveryReceipt
	ProviderReason string
}
