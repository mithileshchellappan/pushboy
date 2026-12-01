package server

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"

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
		http.Error(w, "Error creating topic", http.StatusInternalServerError)
		log.Printf("Error creating tenant topic: %v", err)
	default:
		s.respond(w, r, topic, http.StatusCreated)
	}
}

func (s *Server) handleListTopics(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	topics, err := s.store.ListTenantTopics(r.Context(), tenantID)
	if err != nil {
		http.Error(w, "Error listing topics", http.StatusInternalServerError)
		log.Printf("Error listing tenant topics: %v", err)
		return
	}
	s.respond(w, r, topics, http.StatusOK)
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
		http.Error(w, "Error getting topic", http.StatusInternalServerError)
		log.Printf("Error getting tenant topic: %v", err)
	default:
		s.respond(w, r, topic, http.StatusOK)
	}
}

func (s *Server) handleDeleteTopic(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	id, err := decodedPathParam(r, "topicID")
	if err != nil || id == "" {
		http.Error(w, "Topic not found", http.StatusNotFound)
		return
	}

	err = s.store.DeleteTenantTopic(r.Context(), tenantID, id)
	switch {
	case errors.Is(err, storage.Errors.NotFound):
		http.Error(w, "Topic not found", http.StatusNotFound)
	case errors.Is(err, storage.Errors.Conflict):
		http.Error(w, "Topic is still referenced", http.StatusConflict)
	case err != nil:
		http.Error(w, "Error deleting topic", http.StatusInternalServerError)
		log.Printf("Error deleting tenant topic: %v", err)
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

	memberships, err := s.store.ListTenantTopicMemberships(r.Context(), tenantID, uid)
	switch {
	case errors.Is(err, storage.Errors.NotFound):
		http.Error(w, "User not found", http.StatusNotFound)
	case err != nil:
		http.Error(w, "Error listing user topics", http.StatusInternalServerError)
		log.Printf("Error listing tenant user topics: %v", err)
	default:
		s.respond(w, r, memberships, http.StatusOK)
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
		http.Error(w, "Error updating topic membership", http.StatusInternalServerError)
		log.Printf("Error updating tenant topic membership: %v", err)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}
