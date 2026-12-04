package server

import (
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

func redactKeyRequestURI(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const keyPath = "/v1/keys"
		if r.URL.Path == keyPath || strings.HasPrefix(r.URL.Path, keyPath+"/") {
			redacted := *r
			redacted.RequestURI = keyPath
			r = &redacted
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleIssueServerKey(w http.ResponseWriter, r *http.Request, actor storage.ServerKeyAccess) {
	var scopes []string
	var expiresAt *time.Time
	if !decodeTenantObjectRequest(w, r, maxTenantObjectRequestBytes, map[string]any{
		"scopes":    &scopes,
		"expiresAt": &expiresAt,
	}) || scopes == nil {
		writeKeyManagementError(w, r, storage.ErrInvalidKeyRequest)
		return
	}
	id, key, err := s.store.IssueServerKey(r.Context(), actor, scopes, expiresAt)
	if err != nil {
		writeKeyManagementError(w, r, err)
		return
	}
	logServerKeyAudit(r, "issue_server_key", actor, id)
	s.respond(w, r, struct {
		ID  uuid.UUID `json:"id"`
		Key string    `json:"key"`
	}{ID: id, Key: key}, http.StatusCreated)
}

func (s *Server) handleRevokeServerKey(w http.ResponseWriter, r *http.Request, actor storage.ServerKeyAccess) {
	rawID, err := decodedPathParam(r, "keyID")
	id, ok := parseNonzeroUUID(rawID)
	if err != nil || !ok {
		writeKeyManagementError(w, r, storage.Errors.NotFound)
		return
	}
	if err := s.store.RevokeServerKey(r.Context(), actor, id); err != nil {
		writeKeyManagementError(w, r, err)
		return
	}
	logServerKeyAudit(r, "revoke_server_key", actor, id)
	w.WriteHeader(http.StatusNoContent)
}

func logServerKeyAudit(r *http.Request, operation string, actor storage.ServerKeyAccess, target uuid.UUID) {
	log.Printf("server key audit request_id=%s operation=%s tenant_id=%s actor_key_id=%s target_key_id=%s",
		middleware.GetReqID(r.Context()), operation, actor.TenantID, actor.KeyID, target)
}

func writeKeyManagementError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, storage.ErrInvalidServerKey):
		writeUnauthorizedServerKey(w)
	case errors.Is(err, storage.ErrInsufficientKeyScope):
		http.Error(w, "Forbidden", http.StatusForbidden)
	case errors.Is(err, storage.ErrInvalidKeyRequest):
		http.Error(w, "Invalid key request", http.StatusBadRequest)
	case errors.Is(err, storage.Errors.NotFound):
		http.Error(w, "Key not found", http.StatusNotFound)
	default:
		writeAPIError(w, r, "Key management unavailable", http.StatusInternalServerError, err)
	}
}
