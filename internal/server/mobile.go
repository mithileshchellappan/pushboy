package server

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

func (s *Server) handleMobileApp(w http.ResponseWriter, r *http.Request, actor storage.ServerKeyAccess) {
	var enabled *bool
	if !decodeTenantObjectRequest(w, r, maxTenantObjectRequestBytes, map[string]any{"enabled": &enabled}) || enabled == nil {
		http.Error(w, "Invalid mobile settings", http.StatusBadRequest)
		return
	}
	if err := s.store.SetMobileEnabled(r.Context(), actor, *enabled); err != nil {
		writeKeyManagementError(w, r, err)
		return
	}
	s.respond(w, r, map[string]any{"publicAppKey": actor.TenantID, "enabled": *enabled}, http.StatusOK)
}

func (s *Server) handleRevokeMobile(w http.ResponseWriter, r *http.Request, actor storage.ServerKeyAccess) {
	id, ok := installationID(w, r)
	if !ok {
		return
	}
	if err := s.store.RevokeMobileCredential(r.Context(), actor, id); err != nil {
		writeKeyManagementError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func mobileCredential(raw string) ([sha256.Size]byte, bool) {
	secret, err := base64.RawURLEncoding.Strict().DecodeString(raw)
	if err != nil || len(raw) != 43 || len(secret) != 32 || [32]byte(secret) == [32]byte{} {
		return [sha256.Size]byte{}, false
	}
	return sha256.Sum256(secret), true
}

func (s *Server) mobileRoute(handler func(http.ResponseWriter, *http.Request, storage.MobileAccess)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		app, ok := parseNonzeroUUID(r.Header.Get("X-Pushboy-App-Key"))
		bearer := strings.Fields(r.Header.Get("Authorization"))
		if len(r.Header.Values("Authorization")) != 1 || len(bearer) != 2 || !strings.EqualFold(bearer[0], "Bearer") {
			w.Header().Set("WWW-Authenticate", "Bearer")
			s.respond(w, r, map[string]string{"code": "rejected"}, http.StatusUnauthorized)
			return
		}
		if !ok || len(r.Header.Values("X-Pushboy-App-Key")) != 1 {
			s.mobileError(w, r, storage.ErrMobileAccess)
			return
		}
		hash, valid := mobileCredential(bearer[1])
		raw, err := decodedPathParam(r, "installationUUID")
		id, ok := parseNonzeroUUID(raw)
		if !valid || err != nil || !ok {
			s.mobileError(w, r, storage.ErrMobileAccess)
			return
		}
		access := storage.MobileAccess{AppKey: app, DeviceID: id, CredentialHash: hash}
		if r.Method == http.MethodPost {
			source := r.Header.Values("X-Pushboy-Source-Credential")
			if len(source) != 1 {
				s.mobileError(w, r, storage.ErrMobileAccess)
				return
			}
			access.SourceHash, ok = mobileCredential(source[0])
			if !ok {
				s.mobileError(w, r, storage.ErrMobileAccess)
				return
			}
		}
		handler(w, r, access)
	}
}

func (s *Server) handleMobileInstallation(w http.ResponseWriter, r *http.Request, access storage.MobileAccess) {
	var operationID uuid.UUID
	var os *string
	if r.Method == http.MethodPut {
		var operation string
		var ok bool
		if decodeTenantObjectRequest(w, r, maxTenantObjectRequestBytes, map[string]any{"operationId": &operation, "os": &os}) {
			operationID, ok = parseNonzeroUUID(operation)
		}
		if !ok || os != nil && *os != "ios" && *os != "android" {
			s.mobileError(w, r, storage.ErrInvalidTenantResource)
			return
		}
	}
	installation, created, err := s.store.MobileInstallation(r.Context(), access, operationID, os)
	if err != nil {
		s.mobileError(w, r, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	s.respond(w, r, installation, status)
}

func (s *Server) handleMobileRegistration(w http.ResponseWriter, r *http.Request, access storage.MobileAccess) {
	var registration storage.TenantPushRegistration
	var err error
	if r.Method == http.MethodGet {
		registration, err = s.store.GetMobilePushRegistration(r.Context(), access)
	} else {
		change, claim, ok := decodePushRegistration(w, r)
		if !ok {
			s.mobileError(w, r, storage.ErrInvalidTenantResource)
			return
		}
		registration, err = s.store.RegisterMobilePush(r.Context(), access, change, claim)
	}
	if err != nil {
		s.mobileError(w, r, err)
		return
	}
	s.respond(w, r, registration, http.StatusOK)
}

func (s *Server) mobileError(w http.ResponseWriter, r *http.Request, err error) {
	var bound *storage.PushEndpointBoundError
	status, code := http.StatusForbidden, "rejected"
	switch {
	case errors.As(err, &bound):
		s.respond(w, r, map[string]any{"code": "token_held", "source": bound.Source}, http.StatusConflict)
		return
	case errors.Is(err, storage.ErrPushRegistrationConflict):
		status, code = http.StatusConflict, "registration_conflict"
	case errors.Is(err, storage.ErrTenantInstallationRetired):
		status, code = http.StatusGone, "installation_gone"
	case errors.Is(err, storage.Errors.NotFound):
		status, code = http.StatusNotFound, "provider_not_found"
		if r.Method == http.MethodGet {
			code = "registration_missing"
		}
	case errors.Is(err, storage.ErrInvalidTenantResource):
		status = http.StatusBadRequest
	case errors.Is(err, storage.ErrMobileUnavailable):
		status, code = http.StatusServiceUnavailable, "retry"
	case errors.Is(err, storage.ErrMobileAccess):
	default:
		logAPIError(r, "Mobile installation", apiErrorCause(err), uuid.Nil)
		status, code = http.StatusServiceUnavailable, "retry"
	}
	s.respond(w, r, map[string]string{"code": code}, status)
}
