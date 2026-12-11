package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

type privateLAStore interface {
	CreatePrivateLADispatch(context.Context, storage.PrivateLADispatchRequest) (*storage.LiveActivityJob, *storage.LiveActivityDispatch, error)
	GetPrivateLAJob(context.Context, uuid.UUID, string) (*storage.LiveActivityJob, error)
	GetPrivateLADispatch(context.Context, uuid.UUID, string, string) (*storage.LiveActivityDispatch, error)
	BindPrivateLAUpdate(context.Context, storage.PrivateLAUpdateBinding) (storage.PrivateLAUpdateBindingResult, error)
}

var _ privateLAStore = (*storage.PostgresStore)(nil)

type privateLAJobResponse struct {
	ID           string                      `json:"id"`
	ActivityID   string                      `json:"activityId"`
	ActivityType string                      `json:"activityType"`
	UserID       *uuid.UUID                  `json:"userId,omitempty"`
	TopicID      string                      `json:"topicId,omitempty"`
	Status       model.LiveActivityJobStatus `json:"status"`
	ExpiresAt    *time.Time                  `json:"expiresAt,omitempty"`
	ClosedAt     *time.Time                  `json:"closedAt,omitempty"`
}

type privateLADispatchResponse struct {
	ID           string                   `json:"id"`
	Action       model.LiveActivityAction `json:"action"`
	Status       string                   `json:"status"`
	TotalCount   int                      `json:"totalCount"`
	SuccessCount int                      `json:"successCount"`
	FailureCount int                      `json:"failureCount"`
	FailedCount  int                      `json:"failedCount"`
	SkippedCount int                      `json:"skippedCount"`
	UnknownCount int                      `json:"unknownCount"`
	CreatedAt    time.Time                `json:"createdAt"`
	CompletedAt  *time.Time               `json:"completedAt,omitempty"`
}

func (s *Server) mountPrivateLiveActivity(r chi.Router, store privateLAStore) {
	r.Route("/live-activity/activities/{activityID}", func(r chi.Router) {
		r.Get("/", s.tenantRoute("read", func(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
			id, ok := privateLAActivityID(w, r)
			if !ok {
				return
			}
			job, err := store.GetPrivateLAJob(r.Context(), tenantID, id)
			if err != nil {
				writePrivateLAError(w, r, err)
				return
			}
			s.respond(w, r, privateLAJobView(job), http.StatusOK)
		}))
		r.Get("/dispatches/{dispatchID}", s.tenantRoute("read", func(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
			id, ok := privateLAActivityID(w, r)
			if !ok {
				return
			}
			dispatchID, ok := parseNonzeroUUID(chi.URLParam(r, "dispatchID"))
			if !ok {
				writePrivateLAError(w, r, storage.Errors.NotFound)
				return
			}
			dispatch, err := store.GetPrivateLADispatch(r.Context(), tenantID, id, dispatchID.String())
			if err != nil {
				writePrivateLAError(w, r, err)
				return
			}
			s.respond(w, r, privateLADispatchView(dispatch), http.StatusOK)
		}))
		for _, action := range []model.LiveActivityAction{model.LiveActivityActionStart, model.LiveActivityActionUpdate, model.LiveActivityActionEnd} {
			r.Post("/"+string(action), s.tenantRoute("send", func(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
				s.handlePrivateLADispatch(w, r, store, tenantID, action)
			}))
		}
	})

	r.Put("/devices/{installationUUID}/live-activities/{activityID}/update-binding", s.tenantRoute("devices:write", func(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
		s.handlePrivateLAUpdateBinding(w, r, store, tenantID)
	}))
}

func (s *Server) handlePrivateLADispatch(w http.ResponseWriter, r *http.Request, store privateLAStore, tenantID uuid.UUID, action model.LiveActivityAction) {
	activityID, ok := privateLAActivityID(w, r)
	if !ok {
		return
	}
	keys := r.Header.Values("Idempotency-Key")
	if len(keys) != 1 {
		http.Error(w, "A single Idempotency-Key UUID is required", http.StatusBadRequest)
		return
	}
	op, ok := parseNonzeroUUID(keys[0])
	if !ok {
		http.Error(w, "Idempotency-Key must be a UUID", http.StatusBadRequest)
		return
	}

	req := storage.PrivateLADispatchRequest{TenantID: tenantID, ActivityID: activityID, OperationID: op, Action: action}
	var userID string
	fields := map[string]any{"payload": &req.Payload, "options": &req.Options}
	if action == model.LiveActivityActionStart {
		fields["userId"] = &userID
		fields["topicId"] = &req.TopicID
		fields["activityType"] = &req.ActivityType
		fields["expiresAt"] = &req.ExpiresAt
	}
	if !decodeTenantObjectRequest(w, r, 16<<10, fields) || !validPrivateLAOptions(req.Options) ||
		(!privateLAObject(req.Payload) && (action != model.LiveActivityActionEnd || len(req.Payload) != 0)) {
		writePrivateLAError(w, r, storage.ErrInvalidTenantResource)
		return
	}
	if action == model.LiveActivityActionStart {
		_, missingUser := fields["userId"]
		_, missingTopic := fields["topicId"]
		if missingUser == missingTopic || !privateLAText(req.ActivityType, 128) {
			writePrivateLAError(w, r, storage.ErrInvalidTenantResource)
			return
		}
		if !missingUser {
			req.UserUID, ok = parseNonzeroUUID(userID)
		} else {
			ok = privateLAText(req.TopicID, 128)
		}
		if !ok {
			writePrivateLAError(w, r, storage.ErrInvalidTenantResource)
			return
		}
	}

	job, dispatch, err := store.CreatePrivateLADispatch(r.Context(), req)
	if err != nil {
		writePrivateLAError(w, r, err)
		return
	}
	result := struct {
		Activity privateLAJobResponse      `json:"activity"`
		Dispatch privateLADispatchResponse `json:"dispatch"`
	}{privateLAJobView(job), privateLADispatchView(dispatch)}
	s.respond(w, r, result, http.StatusAccepted)
}

func (s *Server) handlePrivateLAUpdateBinding(w http.ResponseWriter, r *http.Request, store privateLAStore, tenantID uuid.UUID) {
	deviceID, ok := installationID(w, r)
	if !ok {
		return
	}
	activityID, ok := privateLAActivityID(w, r)
	if !ok {
		return
	}
	req := storage.PrivateLAUpdateBinding{TenantID: tenantID, DeviceID: deviceID, ActivityID: activityID}
	var instanceID string
	fields := map[string]any{
		"instanceId": &instanceID, "registrationId": &req.RegistrationID, "localActivityId": &req.LocalActivityID,
		"token": &req.Token, "expectedOwnershipVersion": &req.OwnershipVersion, "expectedBindingVersion": &req.ExpectedBindingVersion,
	}
	if !decodeTenantObjectRequest(w, r, 16<<10, fields) || req.OwnershipVersion < 1 ||
		req.ExpectedBindingVersion < 0 || !privateLAText(req.LocalActivityID, 256) ||
		(fields["token"] == nil) == (fields["registrationId"] == nil) {
		writePrivateLAError(w, r, storage.ErrInvalidTenantResource)
		return
	}
	req.InstanceID, ok = parseNonzeroUUID(instanceID)
	if !ok {
		writePrivateLAError(w, r, storage.ErrInvalidTenantResource)
		return
	}
	if fields["registrationId"] == nil {
		registration, ok := parseNonzeroUUID(req.RegistrationID)
		if !ok {
			writePrivateLAError(w, r, storage.ErrInvalidTenantResource)
			return
		}
		req.RegistrationID = registration.String()
	} else if req.Token == "" {
		writePrivateLAError(w, r, storage.ErrInvalidTenantResource)
		return
	}
	binding, err := store.BindPrivateLAUpdate(r.Context(), req)
	if err != nil {
		writePrivateLAError(w, r, err)
		return
	}
	s.respond(w, r, struct {
		RegistrationID string `json:"registrationId"`
		BindingVersion int64  `json:"bindingVersion"`
	}{binding.RegistrationID, binding.BindingVersion}, http.StatusOK)
}

func privateLAActivityID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id, err := decodedPathParam(r, "activityID")
	if err != nil || len(id) > 64 || !privateLAText(id, 64) || id == "." || id == ".." ||
		strings.ContainsAny(id, "/\\") || strings.IndexFunc(id, unicode.IsControl) != -1 {
		writePrivateLAError(w, r, storage.ErrInvalidTenantResource)
		return "", false
	}
	return id, true
}

func privateLAText(value string, maxRunes int) bool {
	return strings.TrimSpace(value) != "" && utf8.ValidString(value) && utf8.RuneCountInString(value) <= maxRunes && !strings.ContainsRune(value, 0)
}

func privateLAObject(raw json.RawMessage) bool {
	return bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{"))
}

func validPrivateLAOptions(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return true
	}
	if !privateLAObject(raw) {
		return false
	}
	var alert json.RawMessage
	var unused json.RawMessage
	if !decodeTenantObject(raw, map[string]any{
		"alert": &alert, "attributesType": &unused, "attributes": &unused,
		"timestamp": &unused, "staleDate": &unused, "dismissalDate": &unused, "expiration": &unused,
		"priority": &unused, "ttl": &unused, "collapse_id": &unused, "relevanceScore": &unused,
	}) {
		return false
	}
	if len(alert) != 0 && !decodeTenantObject(alert, map[string]any{"title": &unused, "body": &unused, "sound": &unused}) {
		return false
	}
	options, err := model.ParseLiveActivityOptions(raw)
	if err != nil || options.TTL < 0 || len(options.CollapseID) > model.MaxCollapseIDBytes ||
		(len(options.Attributes) != 0 && !privateLAObject(options.Attributes)) {
		return false
	}
	return options.ValidPrivateTimes()
}

func privateLAJobView(job *storage.LiveActivityJob) privateLAJobResponse {
	view := privateLAJobResponse{
		ID: job.ID, ActivityID: job.ActivityID, ActivityType: job.ActivityType, TopicID: job.TenantTopicID,
		Status: job.Status, ExpiresAt: job.ExpiresAt, ClosedAt: job.ClosedAt,
	}
	if job.UserUID != uuid.Nil {
		view.UserID = &job.UserUID
	}
	return view
}

func privateLADispatchView(dispatch *storage.LiveActivityDispatch) privateLADispatchResponse {
	return privateLADispatchResponse{
		ID: dispatch.ID, Action: dispatch.Action, Status: dispatch.Status,
		TotalCount: dispatch.TotalCount, SuccessCount: dispatch.SuccessCount, FailureCount: dispatch.FailureCount,
		FailedCount:  dispatch.FailureCount - dispatch.SkippedCount - dispatch.UnknownCount,
		SkippedCount: dispatch.SkippedCount, UnknownCount: dispatch.UnknownCount,
		CreatedAt: dispatch.CreatedAt, CompletedAt: dispatch.CompletedAt,
	}
}

func writePrivateLAError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, storage.ErrInvalidTenantResource):
		http.Error(w, "Invalid Live Activity request", http.StatusBadRequest)
	case errors.Is(err, storage.Errors.NotFound):
		http.Error(w, "Resource not found", http.StatusNotFound)
	case errors.Is(err, storage.Errors.Conflict), errors.Is(err, storage.ErrInstallationOwnershipConflict):
		http.Error(w, "Live Activity state conflicts with the request", http.StatusConflict)
	default:
		writeAPIError(w, r, "Private Live Activity operation failed", http.StatusInternalServerError, err)
	}
}
