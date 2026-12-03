package apns

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/mithileshchellappan/pushboy/internal/model"
)

const laTopicSuffix = ".push-type.liveactivity"

func (c *Client) SendLiveActivity(ctx context.Context, token string, request *model.LiveActivityRequest) error {
	return c.SendLiveActivityWithAdmission(ctx, token, request, nil)
}

func (c *Client) SendLiveActivityWithAdmission(ctx context.Context, token string, request *model.LiveActivityRequest, admit model.ProviderAdmission) error {
	if admit != nil {
		if request == nil || request.InputPushChannel != "" {
			return model.ErrProviderFailed
		}
		return safeAdmittedError(c.sendLiveActivity(ctx, token, request, admit), admit)
	}
	return c.sendLiveActivity(ctx, token, request, nil)
}

func (c *Client) sendLiveActivity(ctx context.Context, token string, request *model.LiveActivityRequest, admit model.ProviderAdmission) error {
	if token == "" {
		return fmt.Errorf("apns live activity token is required")
	}
	if request == nil {
		return fmt.Errorf("live activity request is required")
	}
	if request.Private != nil && (!request.Private.Valid() || request.InputPushChannel != "") {
		return model.ErrProviderFailed
	}

	jwtToken, err := c.getJWT()
	if err != nil {
		return fmt.Errorf("failed to get JWT: %w", err)
	}

	options, err := model.ParseLiveActivityOptions(request.Options)
	if err != nil {
		return err
	}

	payloadBytes, headers, err := c.buildLAMessage(request, options)
	if err != nil {
		return err
	}

	url := fmt.Sprintf("%s/3/device/%s", c.endpoint, token)
	return c.sendWithRetryAdmission(ctx, url, payloadBytes, jwtToken, headers, admit, request.Private != nil && admit != nil)
}

func (c *Client) buildLAMessage(request *model.LiveActivityRequest, options model.ParsedLiveActivityOptions) ([]byte, map[string]string, error) {
	if c.bundleID == "" {
		return nil, nil, fmt.Errorf("apns bundle id is not configured")
	}

	now := time.Now().UTC()
	timestamp, ok, err := model.ParseLiveActivityTime(options.Timestamp)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid la options.timestamp: %w", err)
	}
	if !ok {
		timestamp = now.Unix()
		if !request.CreatedAt.IsZero() {
			timestamp = request.CreatedAt.Unix()
		}
	}

	contentState, err := decodeOptionalJSON(request.Payload)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid la payload: %w", err)
	}

	aps := map[string]any{
		"timestamp": timestamp,
		"event":     string(request.Action),
	}
	if contentState != nil {
		aps["content-state"] = contentState
	}

	switch request.Action {
	case model.LiveActivityActionStart:
		if request.Private != nil && !options.ValidAPNsStart() {
			return nil, nil, fmt.Errorf("private APNs start requires an alert, attributes type, and attributes object")
		}
		if request.InputPushChannel != "" && request.RequestUpdateToken {
			return nil, nil, fmt.Errorf("apns live activity start cannot include both input-push-channel and input-push-token")
		}
		if options.Alert == nil {
			return nil, nil, fmt.Errorf("apns live activity start requires options.alert")
		}
		if options.AttributesType == "" {
			return nil, nil, fmt.Errorf("apns live activity start requires options.attributesType")
		}
		attributes, err := decodeOptionalJSON(options.Attributes)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid la options.attributes: %w", err)
		}
		if attributes == nil {
			return nil, nil, fmt.Errorf("apns live activity start requires options.attributes")
		}
		if identity := request.Private; identity != nil {
			fields, ok := attributes.(map[string]any)
			if !ok {
				return nil, nil, fmt.Errorf("private live activity start requires an attributes object")
			}
			fields["pushboyActivityId"] = request.ActivityID
			fields["pushboyInstanceId"] = identity.InstanceID.String()
			fields["pushboyInstallationId"] = identity.InstallationID.String()
			fields["pushboyOwnershipVersion"] = identity.OwnershipVersion
		}
		aps["attributes-type"] = options.AttributesType
		aps["attributes"] = attributes
		if request.InputPushChannel != "" {
			aps["input-push-channel"] = request.InputPushChannel
		} else if request.RequestUpdateToken {
			aps["input-push-token"] = 1
		}
	case model.LiveActivityActionUpdate, model.LiveActivityActionEnd:
	default:
		return nil, nil, fmt.Errorf("unsupported live activity action: %s", request.Action)
	}

	if options.Alert != nil {
		aps["alert"] = options.Alert
	}
	if options.RelevanceScore != nil {
		aps["relevance-score"] = *options.RelevanceScore
	}
	if staleDate, ok, err := model.ParseLiveActivityTime(options.StaleDate); err != nil {
		return nil, nil, fmt.Errorf("invalid la options.staleDate: %w", err)
	} else if ok {
		aps["stale-date"] = staleDate
	}
	if dismissalDate, ok, err := model.ParseLiveActivityTime(options.DismissalDate); err != nil {
		return nil, nil, fmt.Errorf("invalid la options.dismissalDate: %w", err)
	} else if ok {
		aps["dismissal-date"] = dismissalDate
	}

	body, err := json.Marshal(map[string]any{"aps": aps})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to marshal la request: %w", err)
	}

	headers := map[string]string{
		"apns-topic":      c.laTopic(),
		"apns-push-type":  "liveactivity",
		"apns-priority":   "10",
		"apns-expiration": "0",
	}
	switch options.Priority {
	case "normal":
		headers["apns-priority"] = "5"
	case "high":
		headers["apns-priority"] = "10"
	}
	if expiration, ok, err := model.ParseLiveActivityTime(options.Expiration); err != nil {
		return nil, nil, fmt.Errorf("invalid la options.expiration: %w", err)
	} else {
		switch {
		case ok:
			headers["apns-expiration"] = strconv.FormatInt(expiration, 10)
		case options.TTL < 0:
			return nil, nil, fmt.Errorf("live activity options.ttl must be >= 0")
		case options.TTL > 0:
			expiration = now.Add(time.Duration(options.TTL) * time.Second).Unix()
			headers["apns-expiration"] = strconv.FormatInt(expiration, 10)
		}
	}
	collapseID := options.CollapseID
	if collapseID == "" {
		collapseID = request.ActivityID
	}
	if collapseID != "" {
		headers["apns-collapse-id"] = collapseID
	}

	return body, headers, nil
}

func (c *Client) laTopic() string {
	if c.bundleID == "" {
		return ""
	}
	if strings.HasSuffix(c.bundleID, laTopicSuffix) {
		return c.bundleID
	}
	return c.bundleID + laTopicSuffix
}

func decodeOptionalJSON(raw json.RawMessage) (any, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}

	var value any
	if err := json.Unmarshal([]byte(trimmed), &value); err != nil {
		return nil, err
	}
	return value, nil
}
