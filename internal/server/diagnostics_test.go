package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/pipeline"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

type diagnosticStore struct {
	tenantStore
	privateLAStore
	actor        storage.ServerKeyAccess
	targetID     uuid.UUID
	issuedBearer string
	authErr      error
	receiptsErr  error
	bindingErr   error
	issueErr     error
	revokeErr    error
	createdJobID string
	claimedJobID string
}

func (s *diagnosticStore) AuthenticateServerKey(context.Context, string) (storage.ServerKeyAccess, error) {
	return s.actor, s.authErr
}

func (s *diagnosticStore) ListTenantJobReceipts(context.Context, uuid.UUID, string, string, int) ([]storage.TenantJobReceipt, error) {
	return nil, s.receiptsErr
}

func (s *diagnosticStore) BindPrivateLAUpdate(context.Context, storage.PrivateLAUpdateBinding) (storage.PrivateLAUpdateBindingResult, error) {
	return storage.PrivateLAUpdateBindingResult{}, s.bindingErr
}

func (s *diagnosticStore) IssueServerKey(context.Context, storage.ServerKeyAccess, []string, *time.Time) (uuid.UUID, string, error) {
	return s.targetID, s.issuedBearer, s.issueErr
}

func (s *diagnosticStore) RevokeServerKey(context.Context, storage.ServerKeyAccess, uuid.UUID) error {
	return s.revokeErr
}

func (s *diagnosticStore) CreateTenantTopicJob(context.Context, uuid.UUID, string, *model.NotificationPayload, *time.Time) (*storage.PublishJob, error) {
	return &storage.PublishJob{ID: s.createdJobID}, nil
}

func (s *diagnosticStore) ClaimPushJobHandoff(_ context.Context, _ uuid.UUID, id, _ string, _ time.Duration) (uuid.UUID, error) {
	s.claimedJobID = id
	return uuid.New(), nil
}

type diagnosticJobPipeline struct {
	pipeline.Pipeline[model.JobItem]
	submitErr error
	messageID string
}

func (p *diagnosticJobPipeline) SubmitWithID(_ context.Context, id string, _ model.JobItem) error {
	p.messageID = id
	return p.submitErr
}

func TestRequestDiagnostics(t *testing.T) {
	var diagnostics, access bytes.Buffer
	oldOutput, oldFlags := log.Writer(), log.Flags()
	oldLogger := middleware.DefaultLogger
	log.SetOutput(&diagnostics)
	log.SetFlags(0)
	middleware.DefaultLogger = middleware.RequestLogger(&middleware.DefaultLogFormatter{
		Logger: log.New(&access, "", 0), NoColor: true,
	})
	t.Cleanup(func() {
		log.SetOutput(oldOutput)
		log.SetFlags(oldFlags)
		middleware.DefaultLogger = oldLogger
	})

	actor := storage.ServerKeyAccess{TenantID: uuid.New(), KeyID: uuid.New(), Scopes: []string{"read", "keys:manage", "devices:write", "send"}}
	targetID := uuid.New()
	jobID := uuid.NewString()
	const authSecret = "authorization-secret"
	const issuedSecret = "issued-secret"
	const callerID = "caller-chosen-secret"
	const dbURL = "postgres://db-user:db-password@db.example/app"
	const dbDetail = "nested-db-detail"
	const dbValue = "nested-db-value"
	const updateToken = "private-apns-update-token"
	const receiptPath = "/v1/notifications/private-job-path/receipts?token=private-receipt-query"
	const receiptRoute = "/v1/notifications/{jobID}/receipts"
	const keyPath = "/v1/keys?token=private-key-query"
	const body = `{"scopes":["read"]}`
	bindingPath := "/v1/devices/" + uuid.NewString() + "/live-activities/private-activity/update-binding"
	binding := fmt.Sprintf(`{"instanceId":%q,"token":%q,"localActivityId":"local-1","expectedOwnershipVersion":2}`, uuid.NewString(), updateToken)
	revokePath := "/v1/keys/" + targetID.String() + "?token=private-key-query"
	opaque := errors.New("connection to " + dbURL)
	dbErr := fmt.Errorf("receipt query %s: %w", dbURL, errors.Join(opaque, &pq.Error{
		Code: "25P04", Message: dbValue, Detail: dbDetail, Where: "row contains " + dbValue,
	}))

	for _, tc := range []struct {
		name, method, uri, body    string
		auth, receipts, bindingErr error
		issue, revoke              error
		enqueueErr                 error
		status                     int
		operation, route, cause    string
		audit                      bool
		requestIDs                 []string
	}{
		{name: "auth backend unavailable", method: http.MethodGet, uri: receiptPath, auth: &pq.Error{Code: dbValue, Message: dbURL},
			status: http.StatusServiceUnavailable, operation: "Key verification unavailable", route: receiptRoute, cause: "unexpected_error",
			requestIDs: []string{callerID}},
		{name: "wrapped PostgreSQL error", method: http.MethodGet, uri: receiptPath, receipts: dbErr,
			status: http.StatusInternalServerError, operation: "Error reading receipts", route: receiptRoute, cause: "postgres_sqlstate_25P04",
			requestIDs: []string{uuid.NewString(), callerID}},
		{name: "private activity binding", method: http.MethodPut, uri: bindingPath, body: binding,
			bindingErr: fmt.Errorf("write rejected for token %s: %w", updateToken, dbErr), status: http.StatusInternalServerError,
			operation: "Private Live Activity operation failed", route: "/v1/devices/{installationUUID}/live-activities/{activityID}/update-binding", cause: "postgres_sqlstate_25P04"},
		{name: "enqueue failure", method: http.MethodPost, uri: "/v1/topics/topic/publish", body: `{"silent":true}`,
			enqueueErr: fmt.Errorf("%s: %w", updateToken, pipeline.ErrClosed), status: http.StatusAccepted,
			operation: "Enqueue notification job", route: "/v1/topics/{topicID}/publish", cause: "queue_closed"},
		{name: "ordinary invalid key", method: http.MethodGet, uri: receiptPath,
			auth: storage.ErrInvalidServerKey, status: http.StatusUnauthorized},
		{name: "ordinary missing job", method: http.MethodGet, uri: receiptPath,
			receipts: storage.Errors.NotFound, status: http.StatusNotFound},
		{name: "failed issue", method: http.MethodPost, uri: keyPath, body: body, issue: opaque,
			status: http.StatusInternalServerError, operation: "Key management unavailable", route: "/v1/keys", cause: "unexpected_error"},
		{name: "revocation deadline", method: http.MethodDelete, uri: revokePath,
			revoke: fmt.Errorf("%s: %w", dbURL, context.DeadlineExceeded), status: http.StatusInternalServerError,
			operation: "Key management unavailable", route: "/v1/keys/{keyID}", cause: "deadline_exceeded"},
		{name: "ordinary forbidden issue", method: http.MethodPost, uri: keyPath, body: body,
			issue: storage.ErrInsufficientKeyScope, status: http.StatusForbidden},
		{name: "issue audit", method: http.MethodPost, uri: keyPath, body: body,
			status: http.StatusCreated, operation: "issue_server_key", audit: true},
		{name: "revoke audit", method: http.MethodDelete, uri: revokePath,
			status: http.StatusNoContent, operation: "revoke_server_key", audit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			diagnostics.Reset()
			access.Reset()
			store := &diagnosticStore{actor: actor, targetID: targetID, issuedBearer: targetID.String() + "." + issuedSecret,
				authErr: tc.auth, receiptsErr: tc.receipts, bindingErr: tc.bindingErr, issueErr: tc.issue, revokeErr: tc.revoke,
				createdJobID: jobID}
			queue := &diagnosticJobPipeline{submitErr: tc.enqueueErr}
			router := New(store, queue, nil, nil).setupRouter()
			req := httptest.NewRequest(tc.method, tc.uri, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+actor.KeyID.String()+"."+authSecret)
			for _, id := range tc.requestIDs {
				req.Header.Add(middleware.RequestIDHeader, id)
			}
			res := httptest.NewRecorder()
			router.ServeHTTP(res, req)

			id := res.Header().Get(middleware.RequestIDHeader)
			parsed, err := uuid.Parse(id)
			if err != nil || parsed == uuid.Nil || parsed.String() != id || slices.Contains(tc.requestIDs, id) {
				t.Fatalf("response request ID = %q, want a generated UUID", id)
			}
			if res.Code != tc.status || !strings.Contains(access.String(), "["+id+"]") {
				t.Fatalf("status %d, access log %q; want status %d and request ID %s",
					res.Code, access.String(), tc.status, id)
			}
			var want string
			switch {
			case tc.audit:
				want = fmt.Sprintf("server key audit request_id=%s operation=%s tenant_id=%s actor_key_id=%s target_key_id=%s\n",
					id, tc.operation, actor.TenantID, actor.KeyID, targetID)
			case tc.cause != "":
				jobField := ""
				if tc.enqueueErr != nil {
					var accepted map[string]string
					if err := json.Unmarshal(res.Body.Bytes(), &accepted); err != nil || accepted["job_id"] != jobID ||
						store.claimedJobID != jobID || queue.messageID != jobID {
						t.Fatalf("accepted body=%q claimed=%q message ID=%q, want %q", res.Body, store.claimedJobID, queue.messageID, jobID)
					}
					jobField = " job_id=" + jobID
				}
				want = fmt.Sprintf("api error request_id=%s method=%s route=%q operation=%q%s cause=%s\n",
					id, tc.method, tc.route, tc.operation, jobField, tc.cause)
			}
			if got := diagnostics.String(); got != want {
				t.Fatalf("diagnostics = %q, want %q", got, want)
			}
			for _, secret := range []string{authSecret, issuedSecret, callerID, dbURL, dbDetail, dbValue, updateToken, "private-key-query"} {
				if strings.Contains(diagnostics.String(), secret) || strings.Contains(access.String(), secret) ||
					(tc.status >= 400 && strings.Contains(res.Body.String(), secret)) {
					t.Errorf("unexpected disclosure of %q", secret)
				}
			}
		})
	}
}
