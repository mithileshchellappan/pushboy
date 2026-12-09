package model

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

type LAJobItem struct {
	TenantID   uuid.UUID
	Action     LiveActivityAction
	JobID      string
	DispatchID string
	ActivityID string
	Activity   string
	Payload    json.RawMessage
	Options    json.RawMessage

	CreatedAt time.Time
}

type LASendTask struct {
	Target SendTarget
	LAJob  *LAJobItem

	ChannelID string
}
