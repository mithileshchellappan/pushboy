package server

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

func (s *Server) handleCreateTenantProvider(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	var namespace storage.TenantProviderNamespace
	var enabled *bool
	var credentials json.RawMessage
	if !decodeTenantObjectRequest(w, r, maxTenantObjectRequestBytes, map[string]any{
		"provider":      &namespace.Provider,
		"environment":   &namespace.Environment,
		"applicationId": &namespace.ApplicationID,
		"enabled":       &enabled,
		"credentials":   &credentials,
	}) {
		writeProviderError(w, r, storage.ErrInvalidTenantResource)
		return
	}

	route, err := s.providers.Create(r.Context(), tenantID, namespace, enabled == nil || *enabled, credentials)
	if err != nil {
		writeProviderError(w, r, err)
		return
	}
	w.Header().Set("Location", "/v1/providers/"+route.ID.String())
	s.respond(w, r, route, http.StatusCreated)
}

func (s *Server) handleUpdateTenantProvider(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	id, ok := tenantProviderID(w, r)
	if !ok {
		return
	}
	var version int64
	var enabled *bool
	var credentials json.RawMessage
	if !decodeTenantObjectRequest(w, r, maxTenantObjectRequestBytes, map[string]any{
		"credentialVersion": &version,
		"enabled":           &enabled,
		"credentials":       &credentials,
	}) || version < 1 {
		writeProviderError(w, r, storage.ErrInvalidTenantResource)
		return
	}
	route, err := s.providers.Update(r.Context(), tenantID, id, version, enabled, credentials)
	if err != nil {
		writeProviderError(w, r, err)
		return
	}
	s.respond(w, r, route, http.StatusOK)
}

func (s *Server) handleGetTenantProvider(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	id, ok := tenantProviderID(w, r)
	if !ok {
		return
	}
	route, err := s.providers.Get(r.Context(), tenantID, id)
	if err != nil {
		writeProviderError(w, r, err)
		return
	}
	s.respond(w, r, route, http.StatusOK)
}

func (s *Server) handleListTenantProviders(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	routes, err := s.providers.List(r.Context(), tenantID)
	if err != nil {
		writeProviderError(w, r, err)
		return
	}
	s.respond(w, r, routes, http.StatusOK)
}

func tenantProviderID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	value, err := decodedPathParam(r, "providerID")
	id, ok := parseNonzeroUUID(value)
	if err != nil || !ok {
		writeProviderError(w, r, storage.Errors.NotFound)
		return uuid.Nil, false
	}
	return id, true
}

func writeProviderError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, storage.ErrInvalidTenantResource):
		http.Error(w, "Invalid provider configuration", http.StatusBadRequest)
	case errors.Is(err, storage.Errors.NotFound):
		http.Error(w, "Provider configuration not found", http.StatusNotFound)
	case errors.Is(err, storage.Errors.AlreadyExists):
		http.Error(w, "Provider configuration already exists", http.StatusConflict)
	case errors.Is(err, storage.ErrProviderVersionConflict):
		http.Error(w, "Provider credential version changed", http.StatusConflict)
	case errors.Is(err, storage.ErrProviderEncryptionUnavailable):
		writeAPIError(w, r, "Provider encryption key unavailable", http.StatusServiceUnavailable, err)
	default:
		writeAPIError(w, r, "Provider configuration unavailable", http.StatusInternalServerError, err)
	}
}
