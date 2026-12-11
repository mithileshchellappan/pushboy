package model

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

type LAJobItem struct {
	TenantID   uuid.UUID
	Action     LiveActivityAction
	DispatchID string
	ActivityID string
	Activity   string
	Payload    json.RawMessage
	Options    json.RawMessage

	CreatedAt time.Time
}

type LASendTask struct {
	ReceiptID string
	LAJob     *LAJobItem
}
