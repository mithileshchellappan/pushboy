package server

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/pipeline"
	"github.com/mithileshchellappan/pushboy/internal/service"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

type Server struct {
	store       tenantStore
	channels    *service.TenantLAChannels
	providers   *storage.TenantProviderStore
	jobPipeline pipeline.Pipeline[model.JobItem]
	adminOrigin string
	adminHost   string

	mu         sync.Mutex
	httpServer *http.Server
	closed     bool
}

const (
	immediateEnqueueTimeout = 2 * time.Second

	httpReadHeaderTimeout = 10 * time.Second
	httpReadTimeout       = 30 * time.Second
	httpWriteTimeout      = 60 * time.Second
	httpIdleTimeout       = 120 * time.Second
)

func New(store tenantStore, jobs pipeline.Pipeline[model.JobItem], channels *service.TenantLAChannels, providers *storage.TenantProviderStore) *Server {
	return &Server{store: store, jobPipeline: jobs, channels: channels, providers: providers}
}

func (s *Server) newHTTPServer(addr string) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           s.setupRouter(),
		ReadHeaderTimeout: httpReadHeaderTimeout,
		ReadTimeout:       httpReadTimeout,
		WriteTimeout:      httpWriteTimeout,
		IdleTimeout:       httpIdleTimeout,
	}
}

func (s *Server) Start(addr string) error {
	log.Printf("Starting server on %s", addr)
	srv := s.newHTTPServer(addr)

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return http.ErrServerClosed
	}
	s.httpServer = srv
	s.mu.Unlock()

	return srv.ListenAndServe()
}

func (s *Server) setupRouter() chi.Router {
	r := chi.NewRouter()

	r.Use(serverRequestID)
	r.Use(middleware.RealIP)
	r.Use(middleware.Recoverer)

	r.Route("/v1", func(r chi.Router) {
		r.Use(redactKeyRequestURI)
		r.Use(middleware.Logger)
		r.Post("/keys", s.actorRoute("keys:manage", s.handleIssueServerKey))
		r.Delete("/keys/{keyID}", s.actorRoute("keys:manage", s.handleRevokeServerKey))
		r.Get("/ping", s.handlePing)
		r.Get("/notifications/{jobID}", s.tenantRoute("read", s.handleGetJobStatus))
		r.Get("/notifications/{jobID}/receipts", s.tenantRoute("read", s.handleJobReceipts))

		r.Route("/users", func(r chi.Router) {
			r.Get("/", s.tenantRoute("read", s.handleListUsers))
			r.Post("/", s.tenantRoute("users:write", s.handleCreateUser))
			r.Get("/{userID}", s.tenantRoute("read", s.handleGetUser))
			r.Delete("/{userID}", s.tenantRoute("users:write", s.handleDeleteUser))
			r.Post("/{userID}/identities", s.tenantRoute("users:write", s.handleLinkUserIdentity))
			r.Get("/{userID}/properties", s.tenantRoute("read", s.handleGetUserProperties))
			r.Patch("/{userID}/properties", s.tenantRoute("users:write", s.handleUpdateUserProperties))
			r.Get("/{userID}/topics", s.tenantRoute("read", s.handleListUserTopics))
			r.Put("/{userID}/topics/{topicID}", s.tenantRoute("topics:write", s.handleSetUserTopic))
			r.Delete("/{userID}/topics/{topicID}", s.tenantRoute("topics:write", s.handleSetUserTopic))
			r.Get("/{userID}/tokens", s.tenantRoute("read", s.handleGetUserTokens))
			r.Delete("/{userID}/tokens/{tokenID}", s.tenantRoute("devices:write", s.handleDeleteToken))
			r.Get("/{userID}/notifications", s.tenantRoute("read", s.handleListUserNotifications))
			r.Post("/{userID}/send", s.tenantRoute("send", s.handleSendToUser))
		})

		r.Put("/devices/{installationUUID}", s.actorRoute("devices:write", s.handleEnrollInstallation))
		r.Post("/devices/{installationUUID}/identify", s.tenantRoute("devices:write", s.handleIdentifyInstallation, "users:write"))
		r.Post("/devices/{installationUUID}/logout", s.tenantRoute("devices:write", s.handleLogoutInstallation))
		r.Get("/devices/{installationUUID}/push-registration", s.tenantRoute("read", s.handleGetPushRegistration))
		r.Put("/devices/{installationUUID}/push-registration", s.tenantRoute("devices:write", s.handleRegisterPush))
		r.Post("/devices/{installationUUID}/push-registration/claim", s.tenantRoute("devices:write", s.handleRegisterPush))
		r.Get("/devices/{installationUUID}/live-activity-registrations", s.tenantRoute("read", s.handleListLiveActivityRegistrations))
		r.Put("/devices/{installationUUID}/live-activity-registrations", s.tenantRoute("devices:write", s.handleUpdateLiveActivityRegistration))
		r.Post("/devices/{installationUUID}/live-activity-registrations/claim", s.tenantRoute("devices:write", s.handleUpdateLiveActivityRegistration))
		r.Get("/devices/{installationUUID}/live-activity-settings/{activityType}", s.tenantRoute("read", s.handleGetLiveActivitySetting))
		r.Put("/devices/{installationUUID}/live-activity-settings/{activityType}", s.tenantRoute("devices:write", s.handleUpdateLiveActivitySetting))

		r.Route("/topics", func(r chi.Router) {
			r.Get("/", s.tenantRoute("read", s.handleListTopics))
			r.Post("/", s.tenantRoute("topics:write", s.handleCreateTopic))
			r.Get("/{topicID}", s.tenantRoute("read", s.handleGetTopicByID))
			r.Delete("/{topicID}", s.tenantRoute("topics:write", s.handleDeleteTopic))
			r.Post("/{topicID}/publish", s.tenantRoute("send", s.handlePublishToTopic))
		})

		r.Route("/providers", func(r chi.Router) {
			r.Post("/", s.tenantRoute("providers:manage", s.handleCreateTenantProvider))
			r.Get("/", s.tenantRoute("read", s.handleListTenantProviders))
			r.Get("/{providerID}", s.tenantRoute("read", s.handleGetTenantProvider))
			r.Put("/{providerID}", s.tenantRoute("providers:manage", s.handleUpdateTenantProvider))
		})

		if privateActivities, ok := s.store.(privateLAStore); ok {
			s.mountPrivateLiveActivity(r, privateActivities)
		}

		r.Route("/live-activity/channels/{activityID}", func(r chi.Router) {
			r.Put("/", s.tenantRoute("providers:manage", s.handleProvisionLAChannel))
			r.Get("/", s.tenantRoute("read", s.handleGetLAChannel))
			r.Delete("/", s.tenantRoute("providers:manage", s.handleDeleteLAChannel))
			r.Post("/update", s.tenantRoute("send", s.handleBroadcastLAChannelUpdate))
			r.Post("/end", s.tenantRoute("send", s.handleBroadcastLAChannelEnd))
		})
	})

	if s.adminOrigin != "" {
		s.mountAdmin(r, s.store.(adminStore))
	}
	return r
}

func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.closed = true
	srv := s.httpServer
	s.mu.Unlock()

	if srv == nil {
		return nil
	}
	return srv.Shutdown(ctx)
}

func (s *Server) enqueueImmediateJob(r *http.Request, jobItem model.JobItem) error {
	enqueueCtx, cancel := context.WithTimeout(context.Background(), immediateEnqueueTimeout)
	defer cancel()

	if err := s.jobPipeline.SubmitWithID(enqueueCtx, jobItem.ID, jobItem); err != nil {
		if aborter, ok := s.store.(interface {
			AbortPendingQueueHandoff(ctx context.Context, lane, stage, dedupeKey string) (bool, error)
		}); ok {
			abortCtx, abortCancel := context.WithTimeout(context.Background(), immediateEnqueueTimeout)
			aborted, abortErr := aborter.AbortPendingQueueHandoff(abortCtx, storage.QueueLanePush, storage.QueueStageJob, jobItem.ID)
			abortCancel()
			if abortErr == nil && !aborted {
				// HandoffRelay already leased or published this durably committed job.
				return nil
			}
		}

		statusCtx, statusCancel := context.WithTimeout(context.Background(), immediateEnqueueTimeout)
		defer statusCancel()

		updateErr := s.store.FailTenantJobDispatch(statusCtx, jobItem.TenantID, jobItem.ID)
		cause := apiErrorCause(err)
		if updateErr != nil {
			cause += " mark_failed_cause=" + apiErrorCause(updateErr)
		}
		jobID, valid := parseNonzeroUUID(jobItem.ID)
		if !valid || jobID.String() != jobItem.ID {
			jobID = uuid.Nil
		}
		logAPIError(r, "Enqueue notification job", cause, jobID)
		return err
	}

	if pub, ok := s.store.(interface {
		MarkQueueHandoffPublishedByDedupeKey(ctx context.Context, lane, stage, dedupeKey string) error
	}); ok {
		pubCtx, pubCancel := context.WithTimeout(context.Background(), immediateEnqueueTimeout)
		_ = pub.MarkQueueHandoffPublishedByDedupeKey(pubCtx, storage.QueueLanePush, storage.QueueStageJob, jobItem.ID)
		pubCancel()
	}

	return nil
}

// Health check
func (s *Server) handlePing(w http.ResponseWriter, r *http.Request) {
	_, _ = w.Write([]byte("pong"))
}

func (s *Server) handleListUserNotifications(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	userID, ok := tenantUserUID(r)
	if !ok {
		http.Error(w, "User not found", http.StatusNotFound)
		return
	}
	route := "/v1/users/" + userID.String() + "/notifications?tenant=" + tenantID.String()
	query, limit, err := notificationListQueryFromRequest(r, route)
	if err != nil {
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}

	jobs, err := s.store.ListTenantUserNotifications(r.Context(), tenantID, userID, query)
	if err != nil {
		if errors.Is(err, storage.Errors.NotFound) {
			http.Error(w, "User not found", http.StatusNotFound)
			return
		}
		writeAPIError(w, r, "Error listing user notifications", http.StatusInternalServerError, err)
		return
	}

	response := makeMappedListResponse(jobs, limit, route, query.Status, func(job storage.PublishJob) (time.Time, string) {
		return notificationJobCursorTime(job), job.ID
	}, toPublishJobResponse)
	s.respond(w, r, response, http.StatusOK)
}

func (s *Server) handleSendToUser(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	userID, ok := tenantUserUID(r)
	if !ok {
		http.Error(w, "User not found", http.StatusNotFound)
		return
	}
	s.handleSendNotification(w, r, tenantID, "User not found", func(payload *model.NotificationPayload, scheduledAt *time.Time) (*storage.PublishJob, error) {
		return s.store.CreateTenantUserJob(r.Context(), tenantID, userID, payload, scheduledAt)
	})
}

func (s *Server) handlePublishToTopic(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	topicID, err := decodedPathParam(r, "topicID")
	if err != nil || topicID == "" {
		http.Error(w, "Topic not found", http.StatusNotFound)
		return
	}
	s.handleSendNotification(w, r, tenantID, "Topic not found", func(payload *model.NotificationPayload, scheduledAt *time.Time) (*storage.PublishJob, error) {
		return s.store.CreateTenantTopicJob(r.Context(), tenantID, topicID, payload, scheduledAt)
	})
}

func (s *Server) handleSendNotification(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID, notFound string, createJob func(*model.NotificationPayload, *time.Time) (*storage.PublishJob, error)) {
	var payload model.NotificationPayload
	var scheduleJSON json.RawMessage
	if !decodeTenantObjectRequest(w, r, maxTenantObjectRequestBytes, map[string]any{
		"title":        &payload.Title,
		"body":         &payload.Body,
		"image_url":    &payload.ImageURL,
		"sound":        &payload.Sound,
		"badge":        &payload.Badge,
		"data":         &payload.Data,
		"silent":       &payload.Silent,
		"collapse_id":  &payload.CollapseID,
		"priority":     &payload.Priority,
		"ttl":          &payload.TTL,
		"thread_id":    &payload.ThreadID,
		"category":     &payload.Category,
		"scheduled_at": &scheduleJSON,
	}, "badge", "scheduled_at") {
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}

	if payload.Title == "" && payload.Body == "" && !payload.Silent {
		http.Error(w, "title or body is required (unless silent notification)", http.StatusBadRequest)
		return
	}

	var schedule string
	if scheduleJSON != nil {
		if err := json.Unmarshal(scheduleJSON, &schedule); err != nil || schedule == "" {
			http.Error(w, "invalid scheduled_at format, must be RFC3339", http.StatusBadRequest)
			return
		}
	}
	scheduledAt, err := service.ParseScheduledAt(schedule)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	job, err := createJob(&payload, scheduledAt)
	if err != nil {
		if errors.Is(err, storage.Errors.NotFound) {
			http.Error(w, notFound, http.StatusNotFound)
			return
		}
		writeAPIError(w, r, "Error sending notification", http.StatusInternalServerError, err)
		return
	}

	jobItem := model.JobItem{
		ID:       job.ID,
		JobType:  model.JobTypePush,
		MaxRetry: 3,
		Payload:  &payload,
		TenantID: tenantID,
		UserID:   job.UserID,
		TopicID:  job.TopicID,
	}

	if job.ScheduledAt == nil {
		if err := s.enqueueImmediateJob(r, jobItem); err != nil {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, pipeline.ErrClosed) {
				http.Error(w, "Job queue unavailable", http.StatusServiceUnavailable)
				return
			}
			http.Error(w, "Error queueing notification", http.StatusInternalServerError)
			return
		}
	}

	s.respond(w, r, map[string]string{"status": "queued", "job_id": job.ID}, http.StatusAccepted)
}

func (s *Server) handleGetJobStatus(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	job, err := s.store.GetTenantJob(r.Context(), tenantID, chi.URLParam(r, "jobID"))
	if err != nil {
		if errors.Is(err, storage.Errors.NotFound) {
			http.Error(w, "Job not found", http.StatusNotFound)
			return
		}
		writeAPIError(w, r, "Error getting job status", http.StatusInternalServerError, err)
		return
	}

	s.respond(w, r, toPublishJobResponse(*job), http.StatusOK)
}

func (s *Server) respond(w http.ResponseWriter, r *http.Request, data interface{}, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)

	if data != nil {
		if err := json.NewEncoder(w).Encode(data); err != nil {
			logAPIError(r, "Encode response", apiErrorCause(err), uuid.Nil)
		}
	}
}
