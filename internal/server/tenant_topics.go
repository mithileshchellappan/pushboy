package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

func (s *Server) handleCreateTopic(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	var req *storage.Topic
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil || req == nil || decoder.Decode(new(json.RawMessage)) != io.EOF {
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}

	topic, err := s.store.CreateTenantTopic(r.Context(), tenantID, req.ID, req.Name)
	switch {
	case errors.Is(err, storage.ErrInvalidTenantResource):
		http.Error(w, "Invalid topic ID or name", http.StatusBadRequest)
	case errors.Is(err, storage.Errors.AlreadyExists):
		http.Error(w, "Topic already exists", http.StatusConflict)
	case err != nil:
		writeAPIError(w, r, "Error creating topic", http.StatusInternalServerError, err)
	default:
		s.respond(w, r, topic, http.StatusCreated)
	}
}

func (s *Server) handleListTopics(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	route := "/v1/topics?tenant=" + tenantID.String()
	query, limit, err := topicPageQuery(r, route)
	if err != nil {
		http.Error(w, "Invalid pagination", http.StatusBadRequest)
		return
	}
	topics, err := s.store.ListTenantTopics(r.Context(), tenantID, query)
	if err != nil {
		writeAPIError(w, r, "Error listing topics", http.StatusInternalServerError, err)
		return
	}
	s.respond(w, r, topicPageResponse(topics, limit, route, func(t storage.Topic) string { return t.ID }), http.StatusOK)
}

func (s *Server) handleGetTopicByID(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	id, err := decodedPathParam(r, "topicID")
	if err != nil || id == "" {
		http.Error(w, "Topic not found", http.StatusNotFound)
		return
	}

	topic, err := s.store.GetTenantTopic(r.Context(), tenantID, id)
	switch {
	case errors.Is(err, storage.Errors.NotFound):
		http.Error(w, "Topic not found", http.StatusNotFound)
	case err != nil:
		writeAPIError(w, r, "Error getting topic", http.StatusInternalServerError, err)
	default:
		s.respond(w, r, topic, http.StatusOK)
	}
}

func (s *Server) handleDeleteTopic(w http.ResponseWriter, r *http.Request, actor storage.ServerKeyAccess) {
	id, err := decodedPathParam(r, "topicID")
	if err != nil || id == "" {
		http.Error(w, "Topic not found", http.StatusNotFound)
		return
	}

	err = s.store.DeleteTenantTopic(r.Context(), actor.TenantID, id)
	var blocker *storage.TopicActivityConflict
	switch {
	case errors.As(err, &blocker) && slices.Contains(actor.Scopes, "read"):
		s.respond(w, r, blocker, http.StatusConflict)
	case errors.Is(err, storage.Errors.NotFound):
		http.Error(w, "Topic not found", http.StatusNotFound)
	case errors.Is(err, storage.Errors.Conflict):
		http.Error(w, "Topic is still referenced", http.StatusConflict)
	case err != nil:
		writeAPIError(w, r, "Error deleting topic", http.StatusInternalServerError, err)
	default:
		s.respond(w, r, nil, http.StatusNoContent)
	}
}

func (s *Server) handleListUserTopics(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	uid, ok := tenantUserUID(r)
	if !ok {
		http.Error(w, "User not found", http.StatusNotFound)
		return
	}

	route := "/v1/users/" + uid.String() + "/topics?tenant=" + tenantID.String()
	query, limit, err := topicPageQuery(r, route)
	if err != nil {
		http.Error(w, "Invalid pagination", http.StatusBadRequest)
		return
	}
	memberships, err := s.store.ListTenantTopicMemberships(r.Context(), tenantID, uid, query)
	switch {
	case errors.Is(err, storage.Errors.NotFound):
		http.Error(w, "User not found", http.StatusNotFound)
	case err != nil:
		writeAPIError(w, r, "Error listing user topics", http.StatusInternalServerError, err)
	default:
		s.respond(w, r, topicPageResponse(memberships, limit, route, func(m storage.TenantTopicMembership) string { return m.TopicID }), http.StatusOK)
	}
}

func (s *Server) handleSetUserTopic(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	uid, ok := tenantUserUID(r)
	topicID, err := decodedPathParam(r, "topicID")
	if !ok || err != nil || topicID == "" {
		http.Error(w, "User or topic not found", http.StatusNotFound)
		return
	}

	query, err := url.ParseQuery(r.URL.RawQuery)
	lane := storage.TopicMembershipLaneAll
	if len(query) != 0 {
		lane = query.Get("lane")
	}
	if err != nil || len(query) > 1 || len(query["lane"]) > 1 ||
		(lane != storage.TopicMembershipLaneNormal && lane != storage.TopicMembershipLaneLiveActivity && lane != storage.TopicMembershipLaneAll) {
		http.Error(w, "Invalid lane query parameter", http.StatusBadRequest)
		return
	}

	var body [1]byte
	if _, err := io.ReadFull(r.Body, body[:]); err != io.EOF {
		http.Error(w, "Request body is not allowed", http.StatusBadRequest)
		return
	}

	err = s.store.SetTenantTopicMembership(r.Context(), tenantID, uid, topicID, lane, r.Method == http.MethodPut)
	switch {
	case errors.Is(err, storage.Errors.NotFound):
		http.Error(w, "User or topic not found", http.StatusNotFound)
	case err != nil:
		writeAPIError(w, r, "Error updating topic membership", http.StatusInternalServerError, err)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}
