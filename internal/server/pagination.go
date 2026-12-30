package server

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

const (
	defaultPageLimit = 50
	maxPageLimit     = 200
	cursorVersion    = 1
)

type listResponse[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor"`
	HasMore    bool   `json:"has_more"`
}

type pageCursor struct {
	Version   int     `json:"v"`
	Route     string  `json:"route"`
	Status    string  `json:"status,omitempty"`
	SortValue string  `json:"sort_value,omitempty"`
	ID        *string `json:"id"`
}

func parseLimit(raw string) (int, error) {
	if raw == "" {
		return defaultPageLimit, nil
	}

	limit, err := strconv.Atoi(raw)
	if err != nil {
		return 0, err
	}
	if limit <= 0 || limit > maxPageLimit {
		return 0, errors.New("limit out of range")
	}

	return limit, nil
}

func parseNotificationStatus(raw string) (model.NotificationJobStatus, error) {
	if raw == "" {
		return "", nil
	}
	return model.ParseNotificationJobStatus(raw)
}

func parseCursor(raw string, route string, status model.NotificationJobStatus) (storage.PageCursor, error) {
	if raw == "" {
		return storage.PageCursor{}, nil
	}

	cursor, err := decodeCursor(raw, route, status)
	if err != nil {
		return storage.PageCursor{}, err
	}
	if *cursor.ID == "" {
		return storage.PageCursor{}, errors.New("invalid cursor")
	}
	sortValue, err := time.Parse(time.RFC3339Nano, cursor.SortValue)
	if err != nil {
		return storage.PageCursor{}, err
	}

	return storage.PageCursor{
		SortValue: sortValue.UTC(),
		ID:        *cursor.ID,
	}, nil
}

func decodeCursor(raw, route string, status model.NotificationJobStatus) (pageCursor, error) {
	payload, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return pageCursor{}, err
	}

	var cursor pageCursor
	if err := json.Unmarshal(payload, &cursor); err != nil {
		return pageCursor{}, err
	}

	if cursor.ID == nil || cursor.Version != cursorVersion || cursor.Route != route || cursor.Status != string(status) {
		return pageCursor{}, errors.New("invalid cursor")
	}
	return cursor, nil
}

func encodeCursor(route string, status model.NotificationJobStatus, sortValue, id string) string {
	payload, err := json.Marshal(pageCursor{
		Version:   cursorVersion,
		Route:     route,
		Status:    string(status),
		SortValue: sortValue,
		ID:        &id,
	})
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(payload)
}

func topicPageQuery(r *http.Request, route string) (storage.TopicListQuery, int, error) {
	params, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return storage.TopicListQuery{}, 0, err
	}
	if !params.Has("limit") && !params.Has("cursor") {
		return storage.TopicListQuery{}, 0, nil
	}
	if len(params["limit"]) > 1 || len(params["cursor"]) > 1 {
		return storage.TopicListQuery{}, 0, errors.New("duplicate page parameter")
	}
	limit, err := parseLimit(params.Get("limit"))
	if err != nil {
		return storage.TopicListQuery{}, 0, err
	}
	query := storage.TopicListQuery{Limit: limit + 1}
	if raw := params.Get("cursor"); raw != "" {
		c, err := decodeCursor(raw, route, "")
		if err != nil || c.SortValue != "" || strings.ContainsRune(*c.ID, 0) {
			return storage.TopicListQuery{}, 0, errors.New("invalid topic cursor")
		}
		query.AfterID = c.ID
	}
	return query, limit, nil
}

func topicPage[T any](w http.ResponseWriter, r *http.Request, items []T, limit int, route string, id func(T) string) []T {
	if limit == 0 || len(items) <= limit {
		return items
	}
	query := r.URL.Query()
	query.Set("cursor", encodeCursor(route, "", "", id(items[limit-1])))
	query.Set("limit", strconv.Itoa(limit))
	w.Header().Set("Link", "<?"+query.Encode()+`>; rel="next"`)
	return items[:limit]
}

func pageQueryFromRequest(r *http.Request, route string) (storage.PageQuery, int, error) {
	limit, err := parseLimit(r.URL.Query().Get("limit"))
	if err != nil {
		return storage.PageQuery{}, 0, err
	}

	cursor, err := parseCursor(r.URL.Query().Get("cursor"), route, "")
	if err != nil {
		return storage.PageQuery{}, 0, err
	}

	return storage.PageQuery{
		Limit:  limit + 1,
		Cursor: cursor,
	}, limit, nil
}

func notificationListQueryFromRequest(r *http.Request, route string) (storage.NotificationListQuery, int, error) {
	status, err := parseNotificationStatus(r.URL.Query().Get("status"))
	if err != nil {
		return storage.NotificationListQuery{}, 0, err
	}

	limit, err := parseLimit(r.URL.Query().Get("limit"))
	if err != nil {
		return storage.NotificationListQuery{}, 0, err
	}

	cursor, err := parseCursor(r.URL.Query().Get("cursor"), route, status)
	if err != nil {
		return storage.NotificationListQuery{}, 0, err
	}

	return storage.NotificationListQuery{
		Limit:  limit + 1,
		Cursor: cursor,
		Status: status,
	}, limit, nil
}

func notificationJobCursorTime(job storage.PublishJob) time.Time {
	if job.ScheduledAt != nil {
		return *job.ScheduledAt
	}
	return job.CreatedAt
}

func makeMappedListResponse[In any, Out any](items []In, limit int, route string, status model.NotificationJobStatus, keyFunc func(In) (time.Time, string), mapFunc func(In) Out) listResponse[Out] {
	if items == nil {
		items = make([]In, 0)
	}

	mappedItems := make([]Out, 0, min(len(items), limit))
	response := listResponse[Out]{
		Items: mappedItems,
	}

	if len(items) <= limit {
		for _, item := range items {
			response.Items = append(response.Items, mapFunc(item))
		}
		return response
	}

	response.HasMore = true
	visibleItems := items[:limit]
	for _, item := range visibleItems {
		response.Items = append(response.Items, mapFunc(item))
	}
	sortValue, id := keyFunc(visibleItems[len(visibleItems)-1])
	if !sortValue.IsZero() && id != "" {
		response.NextCursor = encodeCursor(route, status, formatAPITime(sortValue), id)
	}
	return response
}
