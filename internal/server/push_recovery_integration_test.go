package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

func TestPushProcessCrashRecovery(t *testing.T) {
	dsn := tenantUserSendTestDSN(t, t.Context())
	store := openServerTestStore(t, dsn)
	binary := filepath.Join(t.TempDir(), "pushboy")
	args := []string{"build", "-o", binary}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			if setting.Key == "-race" && setting.Value == "true" {
				args = append(args, "-race")
			}
		}
	}
	if out, err := exec.CommandContext(t.Context(), "go", append(args, "./cmd/pushboy")...).CombinedOutput(); err != nil {
		t.Fatalf("build server: %v: %s", err, out)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()

	var tenant uuid.UUID
	var bearer string
	if err := store.BootstrapTenant(ctx, "Recovery", func(app storage.Tenant, key string) error {
		tenant, bearer = app.ID, key
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	const encryptionKeys = `{"test-key":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}`
	providers, err := storage.NewTenantProviderStore(store, "test-key", encryptionKeys)
	if err != nil {
		t.Fatal(err)
	}
	_, key := testAPNsKey(t)
	credentials, err := json.Marshal(storage.APNsCredentials{KeyID: "AAAA000001", TeamID: "Z1Y2X3W4V5", PrivateKey: key})
	if err != nil {
		t.Fatal(err)
	}
	const appID = "com.example.recovery"
	route, err := providers.Create(ctx, tenant, storage.TenantProviderNamespace{Provider: "apns", Environment: "sandbox", ApplicationID: appID}, true, credentials)
	if err != nil {
		t.Fatal(err)
	}
	user, err := store.CreateTenantUser(ctx, tenant, &storage.TenantUserIdentity{Namespace: "account", ExternalID: "recovery"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	expected := map[string]uuid.UUID{}
	for i := 1; i <= 3; i++ {
		device, _, err := store.EnrollInstallation(ctx, tenant, uuid.New(), storage.InstallationObservations{}, &user.UID)
		if err != nil {
			t.Fatal(err)
		}
		token := fmt.Sprintf("%064x", i)
		reg, err := store.RegisterPush(ctx, tenant, device.ID, storage.TenantPushRegistrationChange{OperationID: uuid.New(), ProviderConfigID: route.ID, Token: token})
		if err != nil {
			t.Fatal(err)
		}
		expected["/3/device/"+token] = reg.ID
	}
	router := New(store, newTenantJobQueue(1), nil, providers).setupRouter()
	request := func(method, path, body string, want int, result any) {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, method, "/v1/"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+bearer)
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		if res.Code != want {
			t.Fatalf("%s %s: HTTP %d", method, path, res.Code)
		}
		if err := json.Unmarshal(res.Body.Bytes(), result); err != nil {
			t.Fatal(err)
		}
	}
	var accepted map[string]string
	request("POST", "users/"+user.UID.String()+"/send", `{"title":"Recovery"}`, http.StatusAccepted, &accepted)
	jobID := accepted["job_id"]
	if _, err := uuid.Parse(jobID); err != nil {
		t.Fatal("missing job ID")
	}

	var mu sync.Mutex
	calls := 0
	var interruptedRegistration uuid.UUID
	interrupted := make(chan struct{})
	apns := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			NotificationID string `json:"notification_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload.NotificationID != jobID {
			t.Errorf("missing or changed notification_id during recovery: %v", err)
		}
		mu.Lock()
		calls++
		n := calls
		if expected[r.URL.Path] == uuid.Nil || r.Method != "POST" || r.Header.Get("apns-topic") != appID {
			t.Errorf("wrong or duplicate APNs identity on request %d", n)
		}
		if n == 2 {
			interruptedRegistration = expected[r.URL.Path]
		}
		delete(expected, r.URL.Path)
		mu.Unlock()
		if n == 2 {
			close(interrupted)
			select {
			case <-r.Context().Done():
			case <-ctx.Done():
			}
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(apns.Close)
	start := func() *exec.Cmd {
		t.Helper()
		cmd := exec.CommandContext(ctx, binary)
		cmd.Env = []string{
			"DATABASE_URL=" + dsn, "SERVER_PORT=127.0.0.1:0", "WORKER_COUNT=1",
			"SENDER_COUNT=1", "LA_SENDER_COUNT=1",
			"APNS_ENDPOINT=" + apns.URL, "PROVIDER_ENCRYPTION_ACTIVE_KEY_ID=test-key",
			"PROVIDER_ENCRYPTION_KEYS=" + encryptionKeys, "GORACE=halt_on_error=1",
		}
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if cmd.ProcessState == nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		})
		return cmd
	}
	waitForSuccess := func(want int) {
		t.Helper()
		for {
			job, err := store.GetTenantJob(ctx, tenant, jobID)
			if err != nil {
				t.Fatal(err)
			}
			if job.SuccessCount == want {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("persisted %d successes, want %d", job.SuccessCount, want)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	first := start()
	select {
	case <-interrupted:
	case <-ctx.Done():
		t.Fatal("second request never reached APNs")
	}
	waitForSuccess(1)
	mu.Lock()
	beforeKill := calls
	mu.Unlock()
	if beforeKill != 2 {
		t.Fatalf("got %d requests before the crash, want 2", beforeKill)
	}
	if err := first.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := first.Wait(); err == nil || first.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("expected killed server: %v", err)
	}
	pending, err := store.GetTenantJob(ctx, tenant, jobID)
	if err != nil || pending.SuccessCount != 1 || pending.UnknownCount != 0 || pending.CompletedAt != nil {
		t.Fatalf("interrupted send settled before lease expiration: %+v %v", pending, err)
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	}()
	var reserved, settled string
	if err := db.QueryRowContext(ctx, `UPDATE push_batches SET lease_until=now()-interval '1 second'
       WHERE tenant_id=$1 AND job_id=$2 AND lease_until>now() RETURNING reserved::text,settled::text`, tenant, jobID).Scan(&reserved, &settled); err != nil || reserved != "110" || settled != "100" {
		t.Fatalf("interrupted progress = %s/%s %v", reserved, settled, err)
	}
	second := start()
	waitForSuccess(2)
	if err := second.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := second.Wait(); err != nil {
		t.Fatal(err)
	}
	apns.Close()
	var exceptions listResponse[storage.TenantJobReceipt]
	request("GET", "notifications/"+jobID+"/receipts", "", http.StatusOK, &exceptions)
	if len(exceptions.Items) != 1 || exceptions.Items[0].RegistrationID != interruptedRegistration || exceptions.Items[0].Status != model.DeliveryStatusUnknown || exceptions.HasMore {
		t.Fatalf("exceptions = %+v", exceptions)
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM delivery_receipts WHERE job_id=$1)+(SELECT count(*) FROM push_batches WHERE job_id=$1)+(SELECT count(*) FROM queue_handoffs WHERE dedupe_key=$1)`, jobID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("retained %d transient or receipt rows: %v", count, err)
	}
	var final publishJobResponse
	request("GET", "notifications/"+jobID, "", http.StatusOK, &final)
	if final.Coverage != "complete" || final.PendingCount != 0 || calls != 3 || len(expected) != 0 || final.ID != jobID ||
		final.Status != model.NotificationJobStatusCompleted || final.TotalCount != 3 || final.SuccessCount != 2 ||
		final.UnknownCount != 1 || final.FailureCount != 0 || final.SkippedCount != 0 || final.CompletedAt == "" {
		t.Fatalf("requests=%d missing=%d job=%+v", calls, len(expected), final)
	}
}
