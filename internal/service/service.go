package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/mithileshchellappan/pushboy/internal/storage"
)

var pushTimeFormat = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]([01]\d|2[0-3]):[0-5]\d)$`)

func ParsePushSchedule(scheduledAt, expiresAt json.RawMessage) (storage.PushSchedule, error) {
	now := time.Now()
	start, err := parsePushTime("scheduled_at", scheduledAt, now)
	if err != nil {
		return storage.PushSchedule{}, err
	}
	expiry, err := parsePushTime("expires_at", expiresAt, now)
	if err != nil {
		return storage.PushSchedule{}, err
	}
	if start != nil && expiry != nil && !expiry.After(*start) {
		return storage.PushSchedule{}, errors.New("expires_at must be after scheduled_at")
	}
	return storage.PushSchedule{ScheduledAt: start, ExpiresAt: expiry}, nil
}

func parsePushTime(field string, raw json.RawMessage, now time.Time) (*time.Time, error) {
	if raw == nil {
		return nil, nil
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil || !pushTimeFormat.MatchString(value) {
		return nil, fmt.Errorf("invalid %s format, must be RFC3339", field)
	}
	stamp, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return nil, fmt.Errorf("invalid %s format, must be RFC3339", field)
	}
	stamp = stamp.UTC().Truncate(time.Microsecond)
	if !stamp.After(now) {
		return nil, fmt.Errorf("%s must be in the future", field)
	}
	return &stamp, nil
}
