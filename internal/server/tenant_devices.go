package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

const (
	maxTenantObjectRequestBytes     = 16 << 10
	maxPushRegistrationRequestBytes = 32 << 10
)

func (s *Server) handleEnrollInstallation(w http.ResponseWriter, r *http.Request, actor storage.ServerKeyAccess) {
	deviceID, ok := installationID(w, r)
	if !ok {
		return
	}
	var observations storage.InstallationObservations
	var uid *string
	var location json.RawMessage
	if !decodeTenantObjectRequest(w, r, maxTenantObjectRequestBytes, map[string]any{
		"uid":                    &uid,
		"os":                     &observations.OS,
		"osVersion":              &observations.OSVersion,
		"appVersion":             &observations.AppVersion,
		"locale":                 &observations.Locale,
		"timezone":               &observations.Timezone,
		"notificationPermission": &observations.NotificationPermission,
		"location":               &location,
	}) {
		writeInstallationError(w, r, storage.ErrInvalidTenantResource)
		return
	}
	var owner *uuid.UUID
	if uid != nil {
		if !slices.Contains(actor.Scopes, "users:write") {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		parsed, ok := parseNonzeroUUID(*uid)
		if !ok {
			writeInstallationError(w, r, storage.ErrInvalidTenantResource)
			return
		}
		owner = &parsed
	}
	if location != nil {
		observation := new(storage.InstallationLocation)
		var observedAt string
		fields := map[string]any{
			"latitude":   &observation.Latitude,
			"longitude":  &observation.Longitude,
			"source":     &observation.Source,
			"observedAt": &observedAt,
		}
		if !decodeTenantObject(location, fields) || len(fields) != 0 {
			writeInstallationError(w, r, storage.ErrInvalidTenantResource)
			return
		}
		var err error
		observation.ObservedAt, err = time.Parse(time.RFC3339, observedAt)
		if err != nil {
			writeInstallationError(w, r, storage.ErrInvalidTenantResource)
			return
		}
		observations.Location = observation
	}

	device, created, err := s.store.EnrollInstallation(r.Context(), actor.TenantID, deviceID, observations, owner)
	if err != nil {
		writeInstallationError(w, r, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	s.respond(w, r, device, status)
}

func (s *Server) handleIdentifyInstallation(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	s.handleInstallationOwnership(w, r, tenantID, true)
}

func (s *Server) handleLogoutInstallation(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	s.handleInstallationOwnership(w, r, tenantID, false)
}

func (s *Server) handleInstallationOwnership(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID, identify bool) {
	deviceID, ok := installationID(w, r)
	if !ok {
		return
	}
	var change storage.InstallationOwnershipChange
	var operationID string
	var uid *string
	var identity json.RawMessage
	fields := map[string]any{
		"operationId":              &operationID,
		"expectedOwnershipVersion": &change.ExpectedOwnershipVersion,
	}
	if identify {
		fields["uid"] = &uid
		fields["identity"] = &identity
	}
	if !decodeTenantObjectRequest(w, r, maxTenantObjectRequestBytes, fields) || change.ExpectedOwnershipVersion < 1 ||
		identify && (uid == nil) == (identity == nil) {
		writeInstallationError(w, r, storage.ErrInvalidTenantResource)
		return
	}
	change.OperationID, ok = parseNonzeroUUID(operationID)
	if !ok {
		writeInstallationError(w, r, storage.ErrInvalidTenantResource)
		return
	}

	var device storage.TenantInstallation
	var err error
	if identify {
		var target storage.InstallationIdentification
		if uid != nil {
			parsed, ok := parseNonzeroUUID(*uid)
			if !ok {
				writeInstallationError(w, r, storage.ErrInvalidTenantResource)
				return
			}
			target.UID = &parsed
		} else {
			identityTarget := new(storage.TenantUserIdentity)
			fields := map[string]any{
				"namespace":  &identityTarget.Namespace,
				"externalId": &identityTarget.ExternalID,
			}
			if !decodeTenantObject(identity, fields) || len(fields) != 0 ||
				identityTarget.Namespace == "" || identityTarget.ExternalID == "" {
				writeInstallationError(w, r, storage.ErrInvalidTenantResource)
				return
			}
			target.Identity = identityTarget
		}
		device, err = s.store.IdentifyInstallation(r.Context(), tenantID, deviceID, change, target)
	} else {
		device, err = s.store.LogoutInstallation(r.Context(), tenantID, deviceID, change)
	}
	if err != nil {
		writeInstallationError(w, r, err)
		return
	}
	s.respond(w, r, device, http.StatusOK)
}

func (s *Server) handleGetPushRegistration(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	deviceID, ok := installationID(w, r)
	if !ok {
		return
	}
	registration, err := s.store.GetPushRegistration(r.Context(), tenantID, deviceID)
	if err != nil {
		writeInstallationError(w, r, err)
		return
	}
	s.respond(w, r, registration, http.StatusOK)
}

func (s *Server) handleRegisterPush(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	deviceID, ok := installationID(w, r)
	if !ok {
		return
	}
	var change storage.TenantPushRegistrationChange
	var operationID, providerConfigID string
	var expectedID *string
	var expectedVersion *int64
	claiming := r.Method == http.MethodPost
	var claim storage.TenantPushClaim
	var source json.RawMessage
	fields := map[string]any{
		"operationId":                 &operationID,
		"providerConfigId":            &providerConfigID,
		"token":                       &change.Token,
		"expectedRegistrationId":      &expectedID,
		"expectedRegistrationVersion": &expectedVersion,
	}
	if claiming {
		fields["expectedOwnershipVersion"] = &claim.ExpectedOwnershipVersion
		fields["source"] = &source
	}
	if !decodeTenantObjectRequest(w, r, maxPushRegistrationRequestBytes, fields) ||
		expectedVersion == nil || *expectedVersion < 0 || (expectedID == nil) != (*expectedVersion == 0) ||
		len(change.Token) == 0 || len(change.Token) > storage.MaxPushRegistrationTokenBytes {
		writeInstallationError(w, r, storage.ErrInvalidTenantResource)
		return
	}
	change.OperationID, ok = parseNonzeroUUID(operationID)
	providerID, providerOK := parseNonzeroUUID(providerConfigID)
	if !ok || !providerOK {
		writeInstallationError(w, r, storage.ErrInvalidTenantResource)
		return
	}
	change.ProviderConfigID = providerID
	if expectedID != nil {
		id, ok := parseNonzeroUUID(*expectedID)
		if !ok {
			writeInstallationError(w, r, storage.ErrInvalidTenantResource)
			return
		}
		change.ExpectedRegistrationID = &id
	}
	change.ExpectedRegistrationVersion = *expectedVersion

	var registration storage.TenantPushRegistration
	var err error
	if claiming {
		claim.Source, ok = decodeClaimSource(source)
		if !ok || claim.ExpectedOwnershipVersion < 1 {
			writeInstallationError(w, r, storage.ErrInvalidTenantResource)
			return
		}
		registration, err = s.store.ClaimPush(r.Context(), tenantID, deviceID, change, claim)
	} else {
		registration, err = s.store.RegisterPush(r.Context(), tenantID, deviceID, change)
		var bound *storage.PushEndpointBoundError
		if errors.As(err, &bound) {
			s.respond(w, r, struct {
				Source storage.TenantPushClaimSource `json:"source"`
			}{Source: bound.Source}, http.StatusConflict)
			return
		}
	}
	if err != nil {
		writeInstallationError(w, r, err)
		return
	}
	s.respond(w, r, registration, http.StatusOK)
}

func decodeClaimSource(raw json.RawMessage) (storage.TenantPushClaimSource, bool) {
	var source storage.TenantPushClaimSource
	var registrationID string
	if !decodeTenantObject(raw, map[string]any{
		"registrationId":      &registrationID,
		"registrationVersion": &source.RegistrationVersion,
		"ownershipVersion":    &source.OwnershipVersion,
	}) || source.RegistrationVersion < 1 || source.OwnershipVersion < 1 {
		return source, false
	}
	id, ok := parseNonzeroUUID(registrationID)
	source.RegistrationID = id
	return source, ok
}

func installationID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	raw, err := decodedPathParam(r, "installationUUID")
	id, ok := parseNonzeroUUID(raw)
	if err != nil || !ok {
		writeInstallationError(w, r, storage.ErrInvalidTenantResource)
		return uuid.Nil, false
	}
	return id, true
}

func parseNonzeroUUID(raw string) (uuid.UUID, bool) {
	id, err := uuid.Parse(raw)
	return id, len(raw) == 36 && err == nil && id != uuid.Nil
}

func decodeTenantObjectRequest(w http.ResponseWriter, r *http.Request, limit int64, fields map[string]any, nullableFields ...string) bool {
	return readTenantObjectRequest(w, r, limit, fields, nullableFields...) == nil
}

func readTenantObjectRequest(w http.ResponseWriter, r *http.Request, limit int64, fields map[string]any, nullableFields ...string) error {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		return err
	}
	if !validJSONUnicode(body) || !decodeTenantObject(body, fields, nullableFields...) {
		return errors.New("invalid request object")
	}
	return nil
}

func decodeTenantObject(body []byte, fields map[string]any, nullableFields ...string) bool {
	decoder := json.NewDecoder(bytes.NewReader(body))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return false
	}
	for decoder.More() {
		token, err := decoder.Token()
		name, ok := token.(string)
		field := fields[name]
		if err != nil || !ok || field == nil {
			return false
		}
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil ||
			(bytes.Equal(raw, []byte("null")) && !slices.Contains(nullableFields, name)) || json.Unmarshal(raw, field) != nil {
			return false
		}
		delete(fields, name)
	}
	token, err = decoder.Token()
	if err != nil || token != json.Delim('}') {
		return false
	}
	_, err = decoder.Token()
	return err == io.EOF
}

func validJSONUnicode(body []byte) bool {
	if !utf8.Valid(body) {
		return false
	}
	for i := bytes.IndexByte(body, '\\'); i >= 0; i = bytes.IndexByte(body, '\\') {
		body = body[i+1:]
		if len(body) == 0 {
			return false
		}
		if body[0] != 'u' {
			body = body[1:]
			continue
		}
		if len(body) < 5 {
			return false
		}
		unit, err := strconv.ParseUint(string(body[1:5]), 16, 16)
		if err != nil || unit == 0 {
			return false
		}
		body = body[5:]
		if unit < 0xd800 || unit > 0xdfff {
			continue
		}
		if unit >= 0xdc00 || !bytes.HasPrefix(body, []byte(`\u`)) || len(body) < 6 {
			return false
		}
		low, err := strconv.ParseUint(string(body[2:6]), 16, 16)
		if err != nil || low < 0xdc00 || low > 0xdfff {
			return false
		}
		body = body[6:]
	}
	return true
}

func writeInstallationError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, storage.ErrInvalidTenantResource):
		http.Error(w, "Invalid resource request", http.StatusBadRequest)
	case errors.Is(err, storage.Errors.NotFound):
		http.Error(w, "Resource not found", http.StatusNotFound)
	case errors.Is(err, storage.ErrTenantInstallationRetired):
		http.Error(w, "Installation retired", http.StatusGone)
	case errors.Is(err, storage.ErrInstallationOwnershipConflict):
		http.Error(w, "Installation ownership conflict", http.StatusConflict)
	case errors.Is(err, storage.ErrLiveActivityRegistrationConflict):
		http.Error(w, "Live Activity registration or setting conflict", http.StatusConflict)
	case errors.Is(err, storage.ErrPushRegistrationConflict), errors.Is(err, storage.Errors.AlreadyExists):
		http.Error(w, "Push registration conflict", http.StatusConflict)
	default:
		writeAPIError(w, r, "Installation operation failed", http.StatusInternalServerError, err)
	}
}
