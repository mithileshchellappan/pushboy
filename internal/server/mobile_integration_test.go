package server

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

func TestMobileInstallationHTTP(t *testing.T) {
	ctx := t.Context()
	dsn := tenantUserSendTestDSN(t, ctx)
	store := openServerTestStore(t, dsn)
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	providers, err := storage.NewTenantProviderStore(store, "fixture", `{"fixture":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}`)
	if err != nil {
		t.Fatal(err)
	}
	router := New(store, nil, nil, providers).setupRouter()
	type caller struct{ app, bearer, source string }
	phone := func(app string) caller {
		var secret [32]byte
		rand.Read(secret[:])
		return caller{app: app, bearer: base64.RawURLEncoding.EncodeToString(secret[:])}
	}
	send := func(c caller, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+c.bearer)
		if c.app != "" {
			req.Header.Set("X-Pushboy-App-Key", c.app)
		}
		if c.source != "" {
			req.Header.Set("X-Pushboy-Source-Credential", c.source)
		}
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		return res
	}
	check := func(res *httptest.ResponseRecorder, status int, out any) {
		t.Helper()
		if res.Code != status || res.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("got %d, want %d with no-store: %s", res.Code, status, res.Body)
		}
		if code, ok := out.(string); ok {
			var failure struct{ Code string }
			if json.Unmarshal(res.Body.Bytes(), &failure) != nil || failure.Code != code {
				t.Fatalf("wanted %s, got %s", code, res.Body)
			}
		} else if out != nil {
			if err := json.Unmarshal(res.Body.Bytes(), out); err != nil {
				t.Fatal(err)
			}
		}
	}
	path := "/v1/mobile/devices/" + uuid.NewString()
	enroll := fmt.Sprintf(`{"operationId":%q,"os":"ios"}`, uuid.New())
	const settings = "/v1/mobile-app"
	const enable = `{"enabled":true}`
	bootstrap := func(name string) (caller, caller, uuid.UUID) {
		t.Helper()
		var server, client caller
		if err := store.BootstrapTenant(ctx, name, func(app storage.Tenant, issued string) error {
			server.bearer = issued
			client = phone(app.ID.String())
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		check(send(client, "PUT", path, enroll), 503, "retry")
		var app struct{ PublicAppKey string }
		check(send(server, "PUT", settings, enable), 200, &app)
		if app.PublicAppKey != client.app {
			t.Fatal("wrong public app key")
		}
		_, privateKey := testAPNsKey(t)
		route := fmt.Sprintf(`{"provider":"apns","environment":"production","applicationId":"com.example.phone","credentials":{"keyId":"AAAA000001","teamId":"Z1Y2X3W4V5","privateKey":%q}}`, privateKey)
		var provider struct{ ID uuid.UUID }
		check(send(server, "POST", "/v1/providers", route), 201, &provider)
		return server, client, provider.ID
	}
	server, client, route := bootstrap("mobile A")
	other, foreign, foreignRoute := bootstrap("mobile B")
	backend := strings.Replace(path, "/mobile", "", 1)

	for _, scope := range []string{"devices:write", "keys:manage"} {
		var restricted struct{ Key string }
		check(send(server, "POST", "/v1/keys", fmt.Sprintf(`{"scopes":[%q]}`, scope)), 201, &restricted)
		check(send(caller{bearer: restricted.Key}, "PUT", settings, enable), 403, nil)
		check(send(caller{bearer: restricted.Key}, "DELETE", backend+"/mobile-credential", ""), 403, nil)
	}
	check(send(client, "PUT", settings, enable), 401, nil)
	check(send(server, "PUT", path, enroll), 403, "rejected")
	check(send(client, "PUT", path, `{"uid":"other"}`), 400, "rejected")
	check(send(client, "PUT", path, strings.Replace(enroll, "ios", "unsupported", 1)), 400, "rejected")
	check(send(client, "GET", path, ""), 410, "installation_gone")
	results := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { results <- send(client, "PUT", path, enroll) }()
	}
	first, second := <-results, <-results
	if first.Code == 200 {
		first, second = second, first
	}
	var guest, replay storage.MobileInstallation
	check(first, 201, &guest)
	check(second, 200, &replay)
	if replay != guest || guest.UID == uuid.Nil || guest.Kind != "anonymous" || guest.OwnershipVersion != 1 || !strings.HasSuffix(path, guest.ID.String()) {
		t.Fatalf("guest = %+v, replay = %+v", guest, replay)
	}
	check(send(client, "PUT", path, strings.Replace(enroll, "ios", "android", 1)), 200, nil)
	var os string
	if err := db.QueryRowContext(ctx, `SELECT os FROM devices WHERE tenant_id = $1 AND id = $2`, client.app, guest.ID).Scan(&os); err != nil || os != "ios" {
		t.Fatalf("enrollment OS after replay: %q, %v", os, err)
	}
	check(send(foreign, "PUT", path, enroll), 201, nil)
	check(send(caller{app: foreign.app, bearer: client.bearer}, "GET", path, ""), 403, "rejected")
	check(send(phone(client.app), "PUT", path, enroll), 403, "rejected")
	check(send(client, "PUT", path, fmt.Sprintf(`{"operationId":%q}`, uuid.New())), 403, "rejected")
	check(send(client, "GET", "/v1/users/"+guest.UID.String(), ""), 401, nil)
	check(send(client, "PUT", backend, "{}"), 401, nil)
	assigned := "/v1/devices/" + uuid.NewString()
	check(send(server, "PUT", assigned, "{}"), 201, nil)
	check(send(client, "PUT", strings.Replace(assigned, "/v1/", "/v1/mobile/", 1), enroll), 410, "installation_gone")
	identify := fmt.Sprintf(`{"operationId":%q,"expectedOwnershipVersion":1,"identity":{"namespace":"shop","externalId":"customer"}}`, uuid.New())
	var account storage.TenantInstallation
	check(send(server, "POST", backend+"/identify", identify), 200, &account)
	check(send(client, "GET", path, ""), 200, &replay)
	if replay.Kind != "identified" || replay.TenantInstallation != account || account.OwnershipVersion != 2 {
		t.Fatalf("stale owner: %+v", replay)
	}

	const suffix = "/push-registration"
	register := func(provider uuid.UUID, token string) string {
		return fmt.Sprintf(`{"operationId":%q,"providerConfigId":%q,"token":%q,"expectedRegistrationVersion":0}`, uuid.New(), provider, token)
	}
	check(send(client, "GET", path+suffix, ""), 404, "registration_missing")
	check(send(client, "PUT", path+suffix, register(foreignRoute, "01")), 404, "provider_not_found")
	initial := register(route, "01")
	check(send(server, "PUT", settings, `{"enabled":false}`), 200, nil)
	check(send(client, "PUT", path+suffix, initial), 503, "retry")
	check(send(client, "GET", path+suffix, ""), 503, "retry")
	check(send(phone(uuid.NewString()), "GET", path, ""), 503, "retry")
	check(send(server, "PUT", settings, enable), 200, nil)
	check(send(phone(client.app), "PUT", path+suffix, initial), 403, "rejected")
	check(send(client, "GET", path+suffix, ""), 404, "registration_missing")
	var registered, current storage.TenantPushRegistration
	check(send(client, "PUT", path+suffix, initial), 200, &registered)
	check(send(client, "PUT", path+suffix, initial), 200, &current)
	if current != registered || !registered.Valid || registered.RegistrationVersion != 1 {
		t.Fatalf("unexpected registration replay: %+v", current)
	}
	invalidate := fmt.Sprintf("/v1/users/%s/tokens/%s?ownershipVersion=2&registrationVersion=1", account.UID, registered.ID)
	check(send(server, "DELETE", invalidate, ""), 204, nil)
	check(send(client, "PUT", path+suffix, initial), 200, &current)
	if current.Valid || current.ID != registered.ID || current.RegistrationVersion != 1 {
		t.Fatalf("lost reply restored invalidated token: %+v", current)
	}
	for range 2 {
		body := fmt.Sprintf(`{"operationId":%q,"providerConfigId":%q,"token":"00abff","expectedRegistrationId":%q,"expectedRegistrationVersion":1}`, uuid.New(), route, registered.ID)
		go func() { results <- send(client, "PUT", path+suffix, body) }()
	}
	first, second = <-results, <-results
	if first.Code == 409 {
		first, second = second, first
	}
	var rotated storage.TenantPushRegistration
	check(first, 200, &rotated)
	check(second, 409, "registration_conflict")
	check(send(client, "PUT", path+suffix, initial), 409, "registration_conflict")
	current = storage.TenantPushRegistration{}
	check(send(client, "GET", path+suffix, ""), 200, &current)
	if current != rotated || current.ID == registered.ID || current.RegistrationVersion != 2 || !current.Valid {
		t.Fatalf("unexpected rotation: %+v", current)
	}

	next := phone(client.app)
	target := "/v1/mobile/devices/10000000-0000-4000-8000-000000000001"
	check(send(next, "PUT", target, enroll), 201, nil)
	check(send(client, "GET", target+suffix, ""), 403, "rejected")
	check(send(next, "PUT", path+suffix, initial), 403, "rejected")
	confirm := fmt.Sprintf(`{"operationId":%q,"providerConfigId":%q,"token":"00abff","expectedRegistrationId":%q,"expectedRegistrationVersion":2}`, uuid.New(), route, rotated.ID)
	check(send(client, "PUT", path+suffix, confirm), 200, &current)
	if current.ID != rotated.ID || current.RegistrationVersion != 3 || !current.Valid {
		t.Fatalf("same-token reconfirmation: %+v", current)
	}
	var held struct {
		Code   string
		Source storage.TenantPushClaimSource
	}
	check(send(next, "PUT", target+suffix, register(route, "00abff")), 409, &held)
	if held.Code != "token_held" || held.Source.RegistrationID != current.ID || held.Source.OwnershipVersion != 2 {
		t.Fatalf("unexpected binding: %+v", held)
	}
	source, err := json.Marshal(held.Source)
	if err != nil {
		t.Fatal(err)
	}
	claim := fmt.Sprintf(`{"operationId":%q,"providerConfigId":%q,"token":"00abff","expectedRegistrationVersion":0,"expectedOwnershipVersion":1,"source":%s}`, uuid.New(), route, source)
	claimPath := target + suffix + "/claim"
	check(send(next, "POST", claimPath, claim), 403, "rejected")
	next.source = foreign.bearer
	check(send(next, "POST", claimPath, claim), 403, "rejected")
	next.source = client.bearer
	stale := strings.Replace(claim, `"registrationVersion":3`, `"registrationVersion":2`, 1)
	check(send(next, "POST", claimPath, stale), 409, "registration_conflict")
	check(send(next, "GET", target+suffix, ""), 404, "registration_missing")
	check(send(next, "GET", target, ""), 200, nil)
	check(send(next, "POST", claimPath, claim), 200, &registered)
	check(send(next, "POST", claimPath, claim), 200, &current)
	if registered != current || !current.Valid || current.RegistrationVersion != 1 {
		t.Fatalf("claim replay: %+v", current)
	}
	current = storage.TenantPushRegistration{}
	check(send(client, "GET", path+suffix, ""), 200, &current)
	if current.Valid || current.RegistrationVersion != held.Source.RegistrationVersion+1 {
		t.Fatal("claim failed to invalidate source")
	}
	check(send(other, "DELETE", backend+"/mobile-credential", ""), 204, nil)
	check(send(client, "GET", path, ""), 200, nil)
	check(send(server, "DELETE", backend+"/mobile-credential", ""), 204, nil)
	check(send(client, "PUT", path, enroll), 410, "installation_gone")
	check(send(client, "PUT", path+suffix, initial), 410, "installation_gone")
	check(send(server, "PUT", backend, "{}"), 200, nil)
	check(send(server, "DELETE", "/v1/users/"+account.UID.String(), ""), 204, nil)
	var recovered storage.TenantPushRegistration
	check(send(next, "POST", claimPath, claim), 200, &recovered)
	if recovered != registered {
		t.Fatal("lost claim reply changed after deleting the old owner")
	}

	check(send(next, "GET", target, ""), 200, &guest)
	waitBlocked := func(pid, count int, pending <-chan *httptest.ResponseRecorder) int {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			var waiting, first int
			if err := db.QueryRowContext(ctx, `SELECT count(*), COALESCE(min(pid), 0) FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))`, pid).Scan(&waiting, &first); err != nil {
				t.Fatal(err)
			}
			if waiting == count {
				return first
			}
			select {
			case early := <-pending:
				t.Fatalf("request returned %d before the lock was released", early.Code)
			case <-deadline:
				t.Fatalf("wanted %d blocked requests, got %d", count, waiting)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	revokeDuring := func(app string, id uuid.UUID, attempt func() *httptest.ResponseRecorder) *httptest.ResponseRecorder {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		var pid int
		if err := tx.QueryRowContext(ctx, `
			UPDATE devices SET mobile_enrollment_id = NULL, mobile_credential_hash = NULL
			WHERE tenant_id = $1 AND id = $2 RETURNING pg_backend_pid()`, app, id).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		go func() { results <- attempt() }()
		waitBlocked(pid, 1, results)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return <-results
	}
	check(revokeDuring(foreign.app, account.ID, func() *httptest.ResponseRecorder {
		return send(foreign, "PUT", path+suffix, register(foreignRoute, "aa"))
	}), 410, "installation_gone")
	check(send(other, "GET", backend+suffix, ""), 404, nil)
	reinstall := phone(client.app)
	newPath := "/v1/mobile/devices/10000000-0000-4000-8000-000000000002"
	var destination storage.MobileInstallation
	check(send(reinstall, "PUT", newPath, enroll), 201, &destination)
	check(send(reinstall, "PUT", newPath+suffix, register(route, "00abff")), 409, &held)
	reinstall.source = next.bearer
	claim = fmt.Sprintf(`{"operationId":%q,"providerConfigId":%q,"token":"00abff","expectedRegistrationVersion":0,"expectedOwnershipVersion":1,"source":{"registrationId":%q,"registrationVersion":1,"ownershipVersion":1}}`, uuid.New(), route, held.Source.RegistrationID)
	var claimed, reconfirmed storage.TenantPushRegistration
	check(send(reinstall, "POST", newPath+suffix+"/claim", claim), 200, &claimed)
	invalidate = fmt.Sprintf("/v1/users/%s/tokens/%s?ownershipVersion=1&registrationVersion=1", destination.UID, claimed.ID)
	check(send(server, "DELETE", invalidate, ""), 204, nil)
	confirm = fmt.Sprintf(`{"operationId":%q,"providerConfigId":%q,"token":"00abff","expectedRegistrationId":%q,"expectedRegistrationVersion":2}`, uuid.New(), route, held.Source.RegistrationID)
	check(send(next, "PUT", target+suffix, confirm), 200, &reconfirmed)
	if reconfirmed.ID != held.Source.RegistrationID || reconfirmed.RegistrationVersion != 3 || !reconfirmed.Valid {
		t.Fatalf("source reconfirmation: %+v", reconfirmed)
	}
	freshClaim := fmt.Sprintf(`{"operationId":%q,"providerConfigId":%q,"token":"00abff","expectedRegistrationId":%q,"expectedRegistrationVersion":1,"expectedOwnershipVersion":1,"source":{"registrationId":%q,"registrationVersion":3,"ownershipVersion":1}}`, uuid.New(), route, claimed.ID, reconfirmed.ID)
	check(revokeDuring(client.app, guest.ID, func() *httptest.ResponseRecorder {
		return send(reinstall, "POST", newPath+suffix+"/claim", freshClaim)
	}), 403, "rejected")
	var invalid, lost, unchanged storage.TenantPushRegistration
	check(send(reinstall, "GET", newPath+suffix, ""), 200, &invalid)
	check(send(reinstall, "POST", newPath+suffix+"/claim", claim), 200, &lost)
	check(send(server, "GET", strings.Replace(target, "/mobile", "", 1)+suffix, ""), 200, &unchanged)
	if invalid.Valid || invalid.ID != claimed.ID || invalid.RegistrationVersion != 1 || lost != invalid || unchanged != reconfirmed {
		t.Fatalf("lost claim replay: %+v, source: %+v", lost, unchanged)
	}
	check(send(server, "DELETE", "/v1/devices/"+destination.ID.String()+"/mobile-credential", ""), 204, nil)
	check(send(reinstall, "POST", newPath+suffix+"/claim", freshClaim), 410, "installation_gone")
	check(send(server, "DELETE", "/v1/users/"+destination.UID.String(), ""), 204, nil)
	check(send(reinstall, "PUT", newPath, enroll), 410, "installation_gone")

	start := func(c caller, method, url, body string) <-chan *httptest.ResponseRecorder {
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- send(c, method, url, body) }()
		return done
	}
	finish := func(done <-chan *httptest.ResponseRecorder) *httptest.ResponseRecorder {
		t.Helper()
		select {
		case res := <-done:
			return res
		case <-time.After(5 * time.Second):
			t.Fatal("management request waited on unrelated enrollment")
			return nil
		}
	}
	unrelated := uuid.NewString()
	check(send(client, "PUT", "/v1/mobile/devices/"+unrelated, enroll), 201, nil)
	const beforeOwner = "LOCK TABLE users IN SHARE MODE"
	for _, barrier := range []string{beforeOwner, "LOCK TABLE devices IN SHARE MODE"} {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(ctx, barrier); err != nil {
			t.Fatal(err)
		}
		var pid int
		if err := tx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		id := uuid.NewString()
		install := "/v1/mobile/devices/" + id
		pending := start(client, "PUT", install, enroll)
		enrolling := waitBlocked(pid, 1, pending)
		second := start(phone(client.app), "PUT", "/v1/mobile/devices/"+uuid.NewString(), enroll)
		waitBlocked(pid, 2, second)
		check(finish(start(server, "PUT", settings, `{"enabled":false}`)), 200, nil)
		check(send(client, "GET", install, ""), 503, "retry")
		var issued struct{ ID, Key string }
		check(finish(start(server, "POST", "/v1/keys", `{"scopes":["keys:manage","devices:write"]}`)), 201, &issued)
		manager := server
		if barrier != beforeOwner {
			manager = caller{bearer: issued.Key}
		}
		revocation := start(manager, "DELETE", "/v1/devices/"+id+"/mobile-credential", "")
		waitBlocked(enrolling, 1, revocation)
		check(finish(start(server, "DELETE", "/v1/keys/"+issued.ID, "")), 204, nil)
		if barrier == beforeOwner {
			check(finish(start(server, "DELETE", "/v1/devices/"+unrelated+"/mobile-credential", "")), 204, nil)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		check(<-pending, 201, nil)
		check(<-second, 201, nil)
		check(send(server, "PUT", settings, enable), 200, nil)
		if barrier == beforeOwner {
			check(finish(revocation), 204, nil)
			check(send(client, "GET", "/v1/mobile/devices/"+unrelated, ""), 410, "installation_gone")
			check(send(client, "GET", install, ""), 410, "installation_gone")
		} else {
			check(finish(revocation), 401, nil)
			check(send(client, "GET", install, ""), 200, nil)
		}
	}
}
