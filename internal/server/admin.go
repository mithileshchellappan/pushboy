package server

import (
	"context"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

const (
	adminCookieName = "__Host-pushboy-admin"
	adminSessionTTL = 8 * time.Hour
)

type adminStore interface {
	StartAdminSession(context.Context, string, string, int) (string, error)
	EndAdminSession(context.Context, string) error
	AuthenticateAdminSession(context.Context, string) (string, error)
	ListAdminTenants(context.Context, string) ([]storage.AdminTenant, error)
	AdminTenantRole(context.Context, string, uuid.UUID) (string, error)
	ListAdminServerKeys(context.Context, uuid.UUID) ([]storage.AdminServerKey, error)
}

func (s *Server) EnableAdmin(origin string) error {
	if origin == "" {
		return nil
	}
	u, err := url.Parse(origin)
	if err != nil || u.Hostname() == "" || origin != u.Scheme+"://"+u.Host || u.Host != strings.ToLower(u.Host) || strings.HasSuffix(u.Host, ":") {
		return errors.New("ADMIN_ORIGIN must be the exact lowercase HTTPS browser origin without a path")
	}
	if port := u.Port(); port != "" {
		number, err := strconv.ParseUint(port, 10, 16)
		if err != nil || number == 0 || strconv.FormatUint(number, 10) != port {
			return errors.New("ADMIN_ORIGIN must use a port from 1 through 65535 without leading zeroes")
		}
	}
	loopback := u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1"
	if (u.Scheme != "https" && (u.Scheme != "http" || !loopback)) ||
		(u.Scheme == "https" && u.Port() == "443") || (u.Scheme == "http" && u.Port() == "80") {
		return errors.New("ADMIN_ORIGIN requires HTTPS outside loopback and must omit the default port")
	}
	if _, ok := s.store.(adminStore); !ok {
		return errors.New("operator authentication store is unavailable")
	}
	s.adminOrigin, s.adminHost = origin, u.Host
	return nil
}

func (s *Server) mountAdmin(r chi.Router, store adminStore) {
	r.Route("/admin/v1", func(r chi.Router) {
		r.Use(s.adminRequest)
		r.Post("/login", func(w http.ResponseWriter, r *http.Request) {
			contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if err != nil || contentType != "application/json" {
				http.Error(w, "Expected JSON", http.StatusUnsupportedMediaType)
				return
			}
			var name, credential string
			if !decodeTenantObjectRequest(w, r, 1024, map[string]any{"name": &name, "credential": &credential}) || name == "" || credential == "" {
				http.Error(w, "Invalid operator login request", http.StatusBadRequest)
				return
			}
			session, err := store.StartAdminSession(r.Context(), name, credential, int(adminSessionTTL/time.Second))
			if errors.Is(err, storage.ErrInvalidAdminLogin) {
				http.Error(w, "Invalid operator login", http.StatusUnauthorized)
				return
			}
			if err != nil {
				writeAPIError(w, r, "Operator login unavailable", http.StatusInternalServerError, err)
				return
			}
			setAdminCookie(w, session, int(adminSessionTTL/time.Second))
			w.WriteHeader(http.StatusNoContent)
		})
		r.Post("/logout", func(w http.ResponseWriter, r *http.Request) {
			if err := store.EndAdminSession(r.Context(), adminSession(r)); err != nil {
				writeAPIError(w, r, "Operator logout unavailable", http.StatusInternalServerError, err)
				return
			}
			setAdminCookie(w, "", -1)
			w.WriteHeader(http.StatusNoContent)
		})
		r.Get("/tenants", adminAuthenticated(store, func(w http.ResponseWriter, r *http.Request, operator string) {
			tenants, err := store.ListAdminTenants(r.Context(), operator)
			if err != nil {
				writeAPIError(w, r, "Operator tenant list unavailable", http.StatusInternalServerError, err)
				return
			}
			s.respond(w, r, tenants, http.StatusOK)
		}))
		r.Get("/tenants/{tenantID}/providers", adminTenantRoute(store, false, s.handleListTenantProviders))
		r.Get("/tenants/{tenantID}/keys", adminTenantRoute(store, true, func(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
			keys, err := store.ListAdminServerKeys(r.Context(), tenantID)
			if err != nil {
				writeAPIError(w, r, "Tenant key list unavailable", http.StatusInternalServerError, err)
				return
			}
			s.respond(w, r, keys, http.StatusOK)
		}))
	})
}

func (s *Server) adminRequest(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Host != s.adminHost {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			origins := r.Header.Values("Origin")
			if len(origins) != 1 || origins[0] != s.adminOrigin {
				http.Error(w, "Invalid admin request origin", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func adminAuthenticated(store adminStore, handler func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		operator, err := store.AuthenticateAdminSession(r.Context(), adminSession(r))
		if errors.Is(err, storage.ErrInvalidAdminLogin) {
			http.Error(w, "Operator session required", http.StatusUnauthorized)
			return
		}
		if err != nil {
			writeAPIError(w, r, "Operator session unavailable", http.StatusInternalServerError, err)
			return
		}
		handler(w, r, operator)
	}
}

func adminTenantRoute(store adminStore, managerOnly bool, handler func(http.ResponseWriter, *http.Request, uuid.UUID)) http.HandlerFunc {
	return adminAuthenticated(store, func(w http.ResponseWriter, r *http.Request, operator string) {
		value, err := decodedPathParam(r, "tenantID")
		tenantID, ok := parseNonzeroUUID(value)
		if err != nil || !ok {
			http.NotFound(w, r)
			return
		}
		role, err := store.AdminTenantRole(r.Context(), operator, tenantID)
		if errors.Is(err, storage.Errors.NotFound) {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			writeAPIError(w, r, "Tenant membership unavailable", http.StatusInternalServerError, err)
			return
		}
		if role != storage.AdminManagerRole && (managerOnly || role != storage.AdminViewerRole) {
			http.Error(w, "Operator role does not allow this action", http.StatusForbidden)
			return
		}
		handler(w, r, tenantID)
	})
}

func adminSession(r *http.Request) string {
	cookies := r.CookiesNamed(adminCookieName)
	if len(cookies) != 1 {
		return ""
	}
	return cookies[0].Value
}

func setAdminCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: adminCookieName, Value: value, Path: "/", MaxAge: maxAge,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode,
	})
}
