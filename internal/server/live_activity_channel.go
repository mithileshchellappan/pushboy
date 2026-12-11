package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/service"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

func decodedPathParam(r *http.Request, name string) (string, error) {
	value := chi.URLParam(r, name)
	if r.URL.RawPath == "" {
		return value, nil
	}
	return url.PathUnescape(value)
}

func (s *Server) handleProvisionLAChannel(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	activityID, err := decodedPathParam(r, "activityID")
	if err != nil {
		http.Error(w, "Invalid activityId", http.StatusBadRequest)
		return
	}
	var req struct {
		TopicID          string    `json:"topicId"`
		ProviderConfigID uuid.UUID `json:"providerConfigId"`
		Public           bool      `json:"public"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil || decoder.Decode(new(json.RawMessage)) != io.EOF {
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}
	ch, created, err := s.channels.Provision(r.Context(), tenantID, storage.TenantLAChannel{
		ActivityID: activityID, TopicID: req.TopicID, ProviderConfigID: req.ProviderConfigID,
	}, req.Public)
	if err != nil {
		writeLAChannelError(w, r, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	if ch.State == storage.TenantLAChannelProvisioning || ch.State == storage.TenantLAChannelAmbiguous {
		status = http.StatusAccepted
	}
	if ch.State != storage.TenantLAChannelActive {
		ch.ChannelID = ""
	}
	s.respond(w, r, ch, status)
}

func (s *Server) handleGetLAChannel(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	activityID, err := decodedPathParam(r, "activityID")
	if err != nil {
		http.Error(w, "Invalid activityId", http.StatusBadRequest)
		return
	}
	ch, err := s.channels.Get(r.Context(), tenantID, activityID)
	if err != nil {
		writeLAChannelError(w, r, err)
		return
	}
	if ch.State != storage.TenantLAChannelActive {
		ch.ChannelID = ""
	}
	s.respond(w, r, ch, http.StatusOK)
}

func (s *Server) handleDeleteLAChannel(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	activityID, err := decodedPathParam(r, "activityID")
	if err != nil {
		http.Error(w, "Invalid activityId", http.StatusBadRequest)
		return
	}
	if err := s.channels.Delete(r.Context(), tenantID, activityID); err != nil {
		writeLAChannelError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleBroadcastLAChannelUpdate(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	s.handleBroadcastLAChannel(w, r, tenantID, model.LiveActivityActionUpdate)
}

func (s *Server) handleBroadcastLAChannelEnd(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	s.handleBroadcastLAChannel(w, r, tenantID, model.LiveActivityActionEnd)
}

func (s *Server) handleBroadcastLAChannel(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID, action model.LiveActivityAction) {
	activityID, err := decodedPathParam(r, "activityID")
	if err != nil {
		http.Error(w, "Invalid activityId", http.StatusBadRequest)
		return
	}
	var payload, options json.RawMessage
	if err := readTenantObjectRequest(w, r, maxTenantObjectRequestBytes, map[string]any{
		"payload": &payload,
		"options": &options,
	}); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "Broadcast request exceeds 16 KiB", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "Invalid channel request", http.StatusBadRequest)
		return
	}
	ch, err := s.channels.Broadcast(r.Context(), tenantID, activityID, action, payload, options)
	if err != nil {
		writeLAChannelError(w, r, err)
		return
	}
	s.respond(w, r, struct {
		ActivityID string                   `json:"activityId"`
		ChannelID  string                   `json:"channelId"`
		Action     model.LiveActivityAction `json:"action"`
		Status     string                   `json:"status"`
	}{
		ActivityID: ch.ActivityID,
		ChannelID:  ch.ChannelID,
		Action:     action,
		Status:     "sent",
	}, http.StatusOK)
}

func writeLAChannelError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, model.ErrProviderPayloadTooLarge):
		http.Error(w, "APNs broadcast payload exceeds 5120 bytes", http.StatusRequestEntityTooLarge)
	case errors.Is(err, storage.ErrInvalidTenantResource):
		http.Error(w, "Invalid channel request", http.StatusBadRequest)
	case errors.Is(err, storage.Errors.NotFound):
		http.Error(w, "Resource not found", http.StatusNotFound)
	case errors.Is(err, storage.Errors.Conflict):
		http.Error(w, "Channel state conflicts with the request", http.StatusConflict)
	case errors.Is(err, model.ErrProviderUnavailable), errors.Is(err, storage.ErrProviderRouteUnavailable):
		writeAPIError(w, r, "Provider unavailable", http.StatusServiceUnavailable, err)
	case errors.Is(err, service.ErrLAChannelProviderFailed):
		writeAPIError(w, r, "Provider operation failed", http.StatusBadGateway, err)
	default:
		writeAPIError(w, r, "Channel operation failed", http.StatusInternalServerError, err)
	}
}
