package service

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestParsePushSchedule(t *testing.T) {
	futureUTC := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	futureOffset := time.Date(2035, 1, 2, 3, 4, 5, 123000000, time.FixedZone("IST", 5*60*60+30*60))
	offsetUTC := futureOffset.UTC()

	tests := []struct {
		name        string
		raw         string
		wantUTC     *time.Time
		errContains string
	}{
		{name: "omitted", raw: ""},
		{name: "future utc", raw: futureUTC.Format(time.RFC3339), wantUTC: &futureUTC},
		{name: "future offset converts to utc", raw: futureOffset.Format(time.RFC3339Nano), wantUTC: &offsetUTC},
		{name: "single digit clock hour", raw: "2035-01-02T3:04:05Z", errContains: "invalid scheduled_at format"},
		{name: "fraction with comma", raw: "2035-01-02T03:04:05,123Z", errContains: "invalid scheduled_at format"},
		{name: "invalid format", raw: "tomorrow", errContains: "invalid scheduled_at format"},
		{name: "past", raw: time.Now().UTC().Add(-time.Hour).Format(time.RFC3339), errContains: "scheduled_at must be in the future"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var raw json.RawMessage
			if tt.raw != "" {
				raw = json.RawMessage(`"` + tt.raw + `"`)
			}
			schedule, err := ParsePushSchedule(raw, nil)
			got := schedule.ScheduledAt
			if tt.errContains != "" {
				if err == nil || !strings.Contains(err.Error(), tt.errContains) {
					t.Fatalf("ParsePushSchedule(%q) error = %v, want containing %q", tt.raw, err, tt.errContains)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParsePushSchedule(%q) error = %v", tt.raw, err)
			}
			if tt.wantUTC == nil {
				if got != nil {
					t.Fatalf("ParsePushSchedule(%q) = %v, want nil", tt.raw, got)
				}
				return
			}
			if got == nil {
				t.Fatalf("ParsePushSchedule(%q) = nil, want %v", tt.raw, tt.wantUTC)
			}
			if !got.Equal(*tt.wantUTC) {
				t.Fatalf("ParsePushSchedule(%q) = %v, want %v", tt.raw, got, tt.wantUTC)
			}
			if got.Location() != time.UTC {
				t.Fatalf("ParsePushSchedule(%q) location = %v, want UTC", tt.raw, got.Location())
			}
		})
	}
}
