package server

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

func (s *Server) handleListLiveActivityRegistrations(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	deviceID, ok := installationID(w, r)
	if !ok {
		return
	}
	registrations, err := s.store.ListLiveActivityRegistrations(r.Context(), tenantID, deviceID)
	if err != nil {
		writeInstallationError(w, r, err)
		return
	}
	s.respond(w, r, registrations, http.StatusOK)
}

func (s *Server) handleUpdateLiveActivityRegistration(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	deviceID, ok := installationID(w, r)
	if !ok {
		return
	}
	var change storage.TenantLiveActivityRegistrationChange
	var operationID, providerID, expectedID string
	var expectedVersion *int64
	var source json.RawMessage
	fields := map[string]any{
		"operationId":                 &operationID,
		"providerConfigId":            &providerID,
		"expectedOwnershipVersion":    &change.ExpectedOwnershipVersion,
		"expectedRegistrationId":      &expectedID,
		"expectedRegistrationVersion": &expectedVersion,
		"disable":                     &change.Disable,
		"token":                       &change.Token,
		"role":                        &change.Role,
		"supportsBroadcastChannels":   &change.SupportsBroadcastChannels,
	}
	if r.Method == http.MethodPost {
		fields["source"] = &source
	}
	if !decodeTenantObjectRequest(w, r, maxPushRegistrationRequestBytes, fields) || expectedVersion == nil {
		writeInstallationError(w, r, storage.ErrInvalidTenantResource)
		return
	}
	change.OperationID, ok = parseNonzeroUUID(operationID)
	if !ok {
		writeInstallationError(w, r, storage.ErrInvalidTenantResource)
		return
	}
	change.ExpectedRegistrationVersion = *expectedVersion
	if fields["expectedRegistrationId"] == nil {
		id, ok := parseNonzeroUUID(expectedID)
		if !ok {
			writeInstallationError(w, r, storage.ErrInvalidTenantResource)
			return
		}
		change.ExpectedRegistrationID = &id
	}
	if change.Disable {
		if fields["providerConfigId"] == nil || fields["token"] == nil || fields["role"] == nil || fields["supportsBroadcastChannels"] == nil {
			writeInstallationError(w, r, storage.ErrInvalidTenantResource)
			return
		}
	} else {
		change.ProviderConfigID, ok = parseNonzeroUUID(providerID)
		if !ok {
			writeInstallationError(w, r, storage.ErrInvalidTenantResource)
			return
		}
	}
	var registration storage.TenantLiveActivityRegistration
	var err error
	if r.Method == http.MethodPost {
		var claim storage.TenantPushClaimSource
		var sourceID string
		if !decodeTenantObject(source, map[string]any{
			"registrationId":      &sourceID,
			"registrationVersion": &claim.RegistrationVersion,
			"ownershipVersion":    &claim.OwnershipVersion,
		}) {
			writeInstallationError(w, r, storage.ErrInvalidTenantResource)
			return
		}
		claim.RegistrationID, ok = parseNonzeroUUID(sourceID)
		if !ok {
			writeInstallationError(w, r, storage.ErrInvalidTenantResource)
			return
		}
		registration, err = s.store.ClaimLiveActivityRegistration(r.Context(), tenantID, deviceID, change, claim)
	} else {
		registration, err = s.store.UpdateLiveActivityRegistration(r.Context(), tenantID, deviceID, change)
		var bound *storage.LiveActivityEndpointBoundError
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

func (s *Server) handleGetLiveActivitySetting(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	deviceID, ok := installationID(w, r)
	if !ok {
		return
	}
	activityType, err := decodedPathParam(r, "activityType")
	if err != nil {
		writeInstallationError(w, r, storage.ErrInvalidTenantResource)
		return
	}
	setting, err := s.store.GetLiveActivitySetting(r.Context(), tenantID, deviceID, activityType)
	if err != nil {
		writeInstallationError(w, r, err)
		return
	}
	s.respond(w, r, setting, http.StatusOK)
}

func (s *Server) handleUpdateLiveActivitySetting(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	deviceID, ok := installationID(w, r)
	if !ok {
		return
	}
	activityType, err := decodedPathParam(r, "activityType")
	var change storage.TenantLiveActivitySettingChange
	var operationID string
	var selectedID *string
	var enabled *bool
	var version *int64
	if err != nil || !decodeTenantObjectRequest(w, r, maxTenantObjectRequestBytes, map[string]any{
		"operationId":                 &operationID,
		"expectedOwnershipVersion":    &change.ExpectedOwnershipVersion,
		"expectedBindingVersion":      &version,
		"autoStartEnabled":            &enabled,
		"selectedStartRegistrationId": &selectedID,
	}) || version == nil || enabled == nil {
		writeInstallationError(w, r, storage.ErrInvalidTenantResource)
		return
	}
	change.OperationID, ok = parseNonzeroUUID(operationID)
	if !ok {
		writeInstallationError(w, r, storage.ErrInvalidTenantResource)
		return
	}
	change.ExpectedBindingVersion, change.AutoStartEnabled = *version, *enabled
	if selectedID != nil {
		id, ok := parseNonzeroUUID(*selectedID)
		if !ok {
			writeInstallationError(w, r, storage.ErrInvalidTenantResource)
			return
		}
		change.SelectedStartRegistrationID = &id
	}
	setting, err := s.store.UpdateLiveActivitySetting(r.Context(), tenantID, deviceID, activityType, change)
	if err != nil {
		writeInstallationError(w, r, err)
		return
	}
	s.respond(w, r, setting, http.StatusOK)
}
