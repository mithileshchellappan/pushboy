package server

import (
	"errors"
	"log"
	"net/http"
	"net/url"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

func (s *Server) handleGetUserTokens(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	uid, ok := tenantUserUID(r)
	if !ok {
		http.Error(w, "User not found", http.StatusNotFound)
		return
	}

	registrations, err := s.store.ListTenantUserPushRegistrations(r.Context(), tenantID, uid)
	switch {
	case errors.Is(err, storage.Errors.NotFound):
		http.Error(w, "User not found", http.StatusNotFound)
	case err != nil:
		http.Error(w, "Error listing push registrations", http.StatusInternalServerError)
		log.Printf("Error listing tenant user push registrations: %v", err)
	default:
		s.respond(w, r, registrations, http.StatusOK)
	}
}

func (s *Server) handleDeleteToken(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	uid, ok := tenantUserUID(r)
	rawID := chi.URLParam(r, "tokenID")
	registrationID, err := uuid.Parse(rawID)
	if !ok || err != nil || len(rawID) != 36 || registrationID == uuid.Nil {
		http.Error(w, "Push registration not found", http.StatusNotFound)
		return
	}

	query, queryErr := url.ParseQuery(r.URL.RawQuery)
	ownershipVersion, ownerErr := strconv.ParseInt(query.Get("ownershipVersion"), 10, 64)
	registrationVersion, registrationErr := strconv.ParseInt(query.Get("registrationVersion"), 10, 64)
	if queryErr != nil || ownerErr != nil || registrationErr != nil || ownershipVersion < 1 || registrationVersion < 1 ||
		len(query["ownershipVersion"]) != 1 || len(query["registrationVersion"]) != 1 {
		http.Error(w, "Valid ownershipVersion and registrationVersion are required", http.StatusBadRequest)
		return
	}

	err = s.store.InvalidateTenantUserPushRegistration(r.Context(), tenantID, uid, registrationID, ownershipVersion, registrationVersion)
	switch {
	case errors.Is(err, storage.Errors.NotFound):
		http.Error(w, "Push registration not found", http.StatusNotFound)
	case errors.Is(err, storage.ErrPushRegistrationConflict):
		http.Error(w, "Push registration or installation ownership changed", http.StatusConflict)
	case err != nil:
		http.Error(w, "Error invalidating push registration", http.StatusInternalServerError)
		log.Printf("Error invalidating tenant user push registration: %v", err)
	default:
		s.respond(w, r, nil, http.StatusNoContent)
	}
}
