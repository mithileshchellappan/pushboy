package server

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"log"
	"net"
	"net/http"
	"regexp"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/pipeline"
	"github.com/mithileshchellappan/pushboy/internal/service"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

var sqlstatePattern = regexp.MustCompile(`^[0-9A-Z]{5}$`)

func serverRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var requestID string
		if values := r.Header.Values(middleware.RequestIDHeader); len(values) == 1 {
			if id, ok := parseNonzeroUUID(values[0]); ok && id.String() == values[0] {
				requestID = values[0]
			}
		}
		if requestID == "" {
			requestID = uuid.NewString()
		}
		w.Header().Set(middleware.RequestIDHeader, requestID)
		ctx := context.WithValue(r.Context(), middleware.RequestIDKey, requestID)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func writeAPIError(w http.ResponseWriter, r *http.Request, message string, status int, err error) {
	logAPIError(r, message, apiErrorCause(err), uuid.Nil)
	http.Error(w, message, status)
}

func logAPIError(r *http.Request, operation, cause string, jobID uuid.UUID) {
	route := ""
	if routeContext := chi.RouteContext(r.Context()); routeContext != nil {
		route = routeContext.RoutePattern()
	}
	jobField := ""
	if jobID != uuid.Nil {
		jobField = " job_id=" + jobID.String()
	}
	log.Printf("api error request_id=%s method=%s route=%q operation=%q%s cause=%s",
		middleware.GetReqID(r.Context()), r.Method, route, operation, jobField, cause)
}

func apiErrorCause(err error) string {
	switch {
	case errors.Is(err, storage.ErrProviderEncryptionUnavailable):
		return "provider_encryption_key_unavailable"
	case errors.Is(err, model.ErrProviderAuthorization):
		return "provider_authorization_failed"
	case errors.Is(err, storage.ErrProviderRouteUnavailable):
		return "provider_route_unavailable"
	case errors.Is(err, model.ErrProviderUnavailable):
		return "provider_unavailable"
	case errors.Is(err, service.ErrLAChannelProviderFailed):
		return "provider_operation_failed"
	case errors.Is(err, pipeline.ErrClosed):
		return "queue_closed"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.Is(err, context.Canceled):
		return "context_canceled"
	case errors.Is(err, driver.ErrBadConn), errors.Is(err, sql.ErrConnDone):
		return "database_connection_unavailable"
	case errors.Is(err, sql.ErrTxDone):
		return "database_transaction_closed"
	}
	var pgErr *pq.Error
	if errors.As(err, &pgErr) && pgErr != nil && sqlstatePattern.MatchString(string(pgErr.Code)) {
		return "postgres_sqlstate_" + string(pgErr.Code)
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		if netErr.Timeout() {
			return "network_timeout"
		}
		return "network_error"
	}
	return "unexpected_error"
}
