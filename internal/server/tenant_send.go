package server

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

type tenantStore interface {
	SetMobileEnabled(context.Context, storage.ServerKeyAccess, bool) error
	RevokeMobileCredential(context.Context, storage.ServerKeyAccess, uuid.UUID) error
	MobileInstallation(context.Context, storage.MobileAccess, uuid.UUID, *string) (storage.MobileInstallation, bool, error)
	GetMobilePushRegistration(context.Context, storage.MobileAccess) (storage.TenantPushRegistration, error)
	RegisterMobilePush(context.Context, storage.MobileAccess, storage.TenantPushRegistrationChange, *storage.TenantPushClaim) (storage.TenantPushRegistration, error)
	EnrollInstallation(context.Context, uuid.UUID, uuid.UUID, storage.InstallationObservations, *uuid.UUID) (storage.TenantInstallation, bool, error)
	IdentifyInstallation(context.Context, uuid.UUID, uuid.UUID, storage.InstallationOwnershipChange, storage.InstallationIdentification) (storage.TenantInstallation, error)
	LogoutInstallation(context.Context, uuid.UUID, uuid.UUID, storage.InstallationOwnershipChange) (storage.TenantInstallation, error)
	GetPushRegistration(context.Context, uuid.UUID, uuid.UUID) (storage.TenantPushRegistration, error)
	RegisterPush(context.Context, uuid.UUID, uuid.UUID, storage.TenantPushRegistrationChange) (storage.TenantPushRegistration, error)
	ClaimPush(context.Context, uuid.UUID, uuid.UUID, storage.TenantPushRegistrationChange, storage.TenantPushClaim) (storage.TenantPushRegistration, error)
	ListLiveActivityRegistrations(context.Context, uuid.UUID, uuid.UUID) ([]storage.TenantLiveActivityRegistration, error)
	UpdateLiveActivityRegistration(context.Context, uuid.UUID, uuid.UUID, storage.TenantLiveActivityRegistrationChange) (storage.TenantLiveActivityRegistration, error)
	ClaimLiveActivityRegistration(context.Context, uuid.UUID, uuid.UUID, storage.TenantLiveActivityRegistrationChange, storage.TenantPushClaimSource) (storage.TenantLiveActivityRegistration, error)
	GetLiveActivitySetting(context.Context, uuid.UUID, uuid.UUID, string) (storage.TenantLiveActivitySetting, error)
	UpdateLiveActivitySetting(context.Context, uuid.UUID, uuid.UUID, string, storage.TenantLiveActivitySettingChange) (storage.TenantLiveActivitySetting, error)
	CreateTenantTopic(context.Context, uuid.UUID, string, string) (storage.Topic, error)
	ListTenantTopics(context.Context, uuid.UUID, storage.TopicListQuery) ([]storage.Topic, error)
	GetTenantTopic(context.Context, uuid.UUID, string) (storage.Topic, error)
	DeleteTenantTopic(context.Context, uuid.UUID, string) error
	ListTenantTopicMemberships(context.Context, uuid.UUID, uuid.UUID, storage.TopicListQuery) ([]storage.TenantTopicMembership, error)
	SetTenantTopicMembership(context.Context, uuid.UUID, uuid.UUID, string, string, bool) error
	ListTenantUserNotifications(context.Context, uuid.UUID, uuid.UUID, storage.NotificationListQuery) ([]storage.PublishJob, error)
	ListTenantUserPushRegistrations(context.Context, uuid.UUID, uuid.UUID) ([]storage.TenantUserPushRegistration, error)
	InvalidateTenantUserPushRegistration(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, int64, int64) error
	AuthenticateServerKey(context.Context, string) (storage.ServerKeyAccess, error)
	IssueServerKey(context.Context, storage.ServerKeyAccess, []string, *time.Time) (uuid.UUID, string, error)
	RevokeServerKey(context.Context, storage.ServerKeyAccess, uuid.UUID) error
	CreateTenantUser(context.Context, uuid.UUID, *storage.TenantUserIdentity, *uuid.UUID) (storage.TenantUser, error)
	LinkTenantUserIdentity(context.Context, uuid.UUID, uuid.UUID, storage.TenantUserIdentity) error
	ListTenantUsers(context.Context, uuid.UUID, storage.PageQuery) ([]storage.TenantUserListItem, error)
	GetTenantUser(context.Context, uuid.UUID, uuid.UUID) (storage.TenantUser, error)
	GetTenantUserProperties(context.Context, uuid.UUID, uuid.UUID) (storage.TenantUserProperties, error)
	UpdateTenantUserProperties(context.Context, uuid.UUID, uuid.UUID, storage.TenantUserProperties) error
	DeleteTenantUser(context.Context, uuid.UUID, uuid.UUID) error
	CreateTenantUserJob(context.Context, uuid.UUID, uuid.UUID, *model.NotificationPayload, storage.PushSchedule) (*storage.PublishJob, error)
	CreateTenantTopicJob(context.Context, uuid.UUID, string, *model.NotificationPayload, storage.PushSchedule) (*storage.PublishJob, error)
	GetTenantJob(context.Context, uuid.UUID, string) (*storage.PublishJob, error)
	ListTenantJobReceipts(context.Context, uuid.UUID, string, string, int) ([]storage.TenantJobReceipt, error)
}

func (s *Server) tenantRoute(scope string, handler func(http.ResponseWriter, *http.Request, uuid.UUID), additionalScopes ...string) http.HandlerFunc {
	return s.actorRoute(scope, func(w http.ResponseWriter, r *http.Request, actor storage.ServerKeyAccess) {
		handler(w, r, actor.TenantID)
	}, additionalScopes...)
}

func (s *Server) actorRoute(scope string, handler func(http.ResponseWriter, *http.Request, storage.ServerKeyAccess), additionalScopes ...string) http.HandlerFunc {
	scopes := append([]string{scope}, additionalScopes...)
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		headers := r.Header.Values("Authorization")
		if len(headers) == 1 {
			fields := strings.Fields(headers[0])
			if len(fields) == 2 && strings.EqualFold(fields[0], "Bearer") {
				actor, err := s.store.AuthenticateServerKey(r.Context(), fields[1])
				switch {
				case err == nil:
					for _, scope := range scopes {
						if !slices.Contains(actor.Scopes, scope) {
							http.Error(w, "Forbidden", http.StatusForbidden)
							return
						}
					}
					handler(w, r, actor)
					return
				case !errors.Is(err, storage.ErrInvalidServerKey):
					writeAPIError(w, r, "Key verification unavailable", http.StatusServiceUnavailable, err)
					return
				}
			}
		}
		writeUnauthorizedServerKey(w)
	}
}

func writeUnauthorizedServerKey(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	http.Error(w, "Unauthorized", http.StatusUnauthorized)
}

func (s *Server) handleJobReceipts(w http.ResponseWriter, r *http.Request, tid uuid.UUID) {
	q := r.URL.Query()
	limit, err := parseLimit(q.Get("limit"))
	if err != nil {
		http.Error(w, "Invalid limit", http.StatusBadRequest)
		return
	}
	cursor := q.Get("cursor")
	if cursor != "" {
		if id, e := uuid.Parse(cursor); e != nil || id.String() != cursor {
			http.Error(w, "Invalid cursor", http.StatusBadRequest)
			return
		}
	}
	items, err := s.store.ListTenantJobReceipts(r.Context(), tid, chi.URLParam(r, "jobID"), cursor, limit+1)
	if errors.Is(err, storage.Errors.NotFound) {
		http.Error(w, "Job not found", http.StatusNotFound)
		return
	}
	if err != nil {
		writeAPIError(w, r, "Error reading receipts", http.StatusInternalServerError, err)
		return
	}
	result := listResponse[storage.TenantJobReceipt]{Items: items}
	if len(items) > limit {
		result.Items = items[:limit]
		result.HasMore = true
		result.NextCursor = result.Items[limit-1].ID
	}
	s.respond(w, r, result, http.StatusOK)
}
