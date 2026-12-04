package service

import (
	"errors"
	"fmt"
	"regexp"
	"time"
)

var scheduledAtFormat = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]([01]\d|2[0-3]):[0-5]\d)$`)

func ParseScheduledAt(scheduledAt string) (*time.Time, error) {
	if scheduledAt == "" {
		return nil, nil
	}
	if !scheduledAtFormat.MatchString(scheduledAt) {
		return nil, errors.New("invalid scheduled_at format, must be RFC3339")
	}
	t, err := time.Parse(time.RFC3339, scheduledAt)
	if err != nil {
		return nil, fmt.Errorf("invalid scheduled_at format, must be RFC3339 (e.g., 2025-01-15T10:00:00Z): %w", err)
	}
	if t.Before(time.Now()) {
		return nil, fmt.Errorf("scheduled_at must be in the future")
	}
	t = t.UTC()
	return &t, nil
}
