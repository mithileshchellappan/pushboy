package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

func TestOperatorAdminOrigin(t *testing.T) {
	for _, origin := range []string{"https://admin.example.test", "https://admin.example.test:8443", "http://127.0.0.1:8080", "http://[::1]:8080", ""} {
		srv := New(&storage.PostgresStore{}, nil, nil, nil)
		if err := srv.EnableAdmin(origin); err != nil {
			t.Errorf("valid origin %q: %v", origin, err)
		}
	}
	for _, origin := range []string{"http://admin.example.test", "https://admin.example.test/", "https://admin.example.test:443", "https://admin.example.test:", "https://admin.example.test:0443", "https://admin.example.test:65536"} {
		srv := New(&storage.PostgresStore{}, nil, nil, nil)
		if err := srv.EnableAdmin(origin); err == nil {
			t.Errorf("invalid origin %q was accepted", origin)
		}
	}
}

func TestOperatorAdminHTTP(t *testing.T) {
	ctx := t.Context()
	dsn := tenantUserSendTestDSN(t, ctx)
	store := openServerTestStore(t, dsn)
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	providers, err := storage.NewTenantProviderStore(store, "", "")
	if err != nil {
		t.Fatal(err)
	}
	srv := New(store, nil, nil, providers)
	const origin = "https://admin.example.test"
	const loginPath = "/admin/v1/login"
	const logoutPath = "/admin/v1/logout"
	const tenantsPath = "/admin/v1/tenants"
	req := httptest.NewRequest(http.MethodPost, origin+loginPath, nil)
	res := httptest.NewRecorder()
	srv.setupRouter().ServeHTTP(res, req)
	if res.Code != http.StatusNotFound {
		t.Fatalf("admin routes enabled by default: %d", res.Code)
	}
	if err := srv.EnableAdmin(origin); err != nil {
		t.Fatal(err)
	}
	router := srv.setupRouter()

	var secrets []string
	bootstrapTenant := func(name string) (uuid.UUID, string) {
		t.Helper()
		var id uuid.UUID
		var bearer string
		if err := store.BootstrapTenant(ctx, name, func(tenant storage.Tenant, key string) error {
			id, bearer = tenant.ID, key
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		secrets = append(secrets, bearer, strings.SplitN(bearer, ".", 2)[1])
		return id, bearer
	}
	first, backendKey := bootstrapTenant("Alpha")
	second, _ := bootstrapTenant("Beta")
	third, _ := bootstrapTenant("Hidden")
	for id, app := range map[uuid.UUID]string{first: "com.example.alpha", second: "com.example.beta", third: "com.example.hidden"} {
		if _, err := db.ExecContext(ctx, `INSERT INTO provider_configs
			(tenant_id, id, provider, environment, application_id, enabled, credential_version, credential_key_id, credential_nonce, credential_ciphertext)
			VALUES ($1, $2, 'apns', 'production', $3, false, 1, 'secret-fixture-id', decode(repeat('00', 12), 'hex'), decode(repeat('11', 16), 'hex'))`, id, uuid.New(), app); err != nil {
			t.Fatal(err)
		}
	}
	secrets = append(secrets, "secret-fixture-id", "credentialCiphertext", "credentialNonce", "secret_hash")

	const name = "alice"
	var credential string
	handoff := func(value string) error {
		secrets = append(secrets, value)
		credential = value
		return nil
	}
	noHandoff := func(_ string) error {
		t.Error("existing operator unexpectedly received a login credential")
		return errors.New("unexpected credential handoff")
	}
	outputFailed := errors.New("write failed")
	if err := store.BootstrapAdminOperator(ctx, name, first, storage.AdminManagerRole, func(string) error { return outputFailed }); !errors.Is(err, outputFailed) {
		t.Fatalf("bootstrap failed handoff: %v", err)
	}
	if err := store.BootstrapAdminOperator(ctx, name, first, storage.AdminManagerRole, handoff); err != nil {
		t.Fatal(err)
	}
	if credential == "" {
		t.Fatal("operator did not receive a login credential")
	}
	if err := store.BootstrapAdminOperator(ctx, name, second, storage.AdminViewerRole, noHandoff); err != nil {
		t.Fatal(err)
	}

	request := func(method, path, requestOrigin, body, bearer string, cookie *http.Cookie, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, method, origin+path, strings.NewReader(body))
		if requestOrigin != "" {
			req.Header.Set("Origin", requestOrigin)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		if res.Code != want || res.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s returned %d and cache control %q, want %d no-store: %s", method, path, res.Code, res.Header().Get("Cache-Control"), want, res.Body)
		}
		for _, secret := range secrets {
			if strings.Contains(res.Body.String(), secret) || strings.Contains(res.Header().Get("Set-Cookie"), secret) {
				t.Fatalf("%s %s exposed existing credential data", method, path)
			}
		}
		return res
	}
	loginBody := func(secret string) string { return fmt.Sprintf(`{"name":%q,"credential":%q}`, name, secret) }
	login := func() *http.Cookie {
		t.Helper()
		cookies := request(http.MethodPost, loginPath, origin, loginBody(credential), "", nil, 204).Result().Cookies()
		if len(cookies) != 1 {
			t.Fatal("login did not set a session cookie")
		}
		cookie := cookies[0]
		if cookie.Name != "__Host-pushboy-admin" || cookie.Domain != "" || cookie.Path != "/" || cookie.Value == "" ||
			!cookie.Secure || !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode || cookie.MaxAge != 28800 {
			t.Fatal("login cookie has unexpected scope or security attributes")
		}
		return cookie
	}
	get := func(path string, cookie *http.Cookie, want int) string {
		t.Helper()
		return request(http.MethodGet, path, "", "", "", cookie, want).Body.String()
	}
	providerPath := func(id uuid.UUID) string { return tenantsPath + "/" + id.String() + "/providers" }
	keysPath := func(id uuid.UUID) string { return tenantsPath + "/" + id.String() + "/keys" }

	request(http.MethodGet, tenantsPath, "", "", backendKey, nil, 401)
	request(http.MethodPost, loginPath, "", loginBody(credential), "", nil, 403)
	request(http.MethodPost, loginPath, "https://evil.example.test", loginBody(credential), "", nil, 403)
	request(http.MethodPost, loginPath, origin, loginBody(backendKey), "", nil, 401)
	cookie := login()
	var tenants []storage.AdminTenant
	if err := json.Unmarshal([]byte(get(tenantsPath, cookie, 200)), &tenants); err != nil {
		t.Fatal(err)
	}
	if len(tenants) != 2 || tenants[0].ID != first || tenants[0].Role != "admin" || tenants[1].ID != second || tenants[1].Role != "viewer" {
		t.Fatalf("unexpected memberships: %+v", tenants)
	}
	for id, app := range map[uuid.UUID]string{first: "com.example.alpha", second: "com.example.beta"} {
		var routes []storage.TenantProvider
		if err := json.Unmarshal([]byte(get(providerPath(id), cookie, 200)), &routes); err != nil {
			t.Fatal(err)
		}
		if len(routes) != 1 || routes[0].ApplicationID != app || routes[0].Ready || routes[0].ReadinessReason != "disabled" {
			t.Fatalf("unexpected provider readiness: %+v", routes)
		}
	}
	var keys []storage.AdminServerKey
	if err := json.Unmarshal([]byte(get(keysPath(first), cookie, 200)), &keys); err != nil {
		t.Fatal(err)
	}
	if len(keys) != 1 || keys[0].ID.String() != strings.SplitN(backendKey, ".", 2)[0] || len(keys[0].Scopes) == 0 {
		t.Fatalf("unexpected server key metadata: %+v", keys)
	}
	get(providerPath(third), cookie, 404)
	get(keysPath(third), cookie, 404)
	get(keysPath(second), cookie, 403)
	if err := store.BootstrapAdminOperator(ctx, name, second, storage.AdminManagerRole, noHandoff); err != nil {
		t.Fatal(err)
	}
	get(keysPath(second), cookie, 200)
	if removed, err := store.RevokeAdminMembership(ctx, name, first); err != nil || !removed {
		t.Fatalf("revoke membership = %t, %v", removed, err)
	}
	if removed, err := store.RevokeAdminMembership(ctx, name, first); err != nil || removed {
		t.Fatalf("repeat revocation = %t, %v", removed, err)
	}
	get(providerPath(first), cookie, 404)
	get(providerPath(second), cookie, 200)

	request(http.MethodPost, logoutPath, "https://evil.example.test", "", "", cookie, 403)
	get(tenantsPath, cookie, 200)
	secondSession := login()
	get(tenantsPath, cookie, 401)
	request(http.MethodPost, logoutPath, origin, "", "", cookie, 204)
	get(tenantsPath, secondSession, 200)
	logout := request(http.MethodPost, logoutPath, origin, "", "", secondSession, 204).Result().Cookies()
	if len(logout) != 1 || logout[0].Name != adminCookieName || logout[0].MaxAge != -1 {
		t.Fatal("logout did not remove the session cookie")
	}
	get(tenantsPath, secondSession, 401)

	oldCredential := credential
	rotatedSession := login()
	if err := store.RotateAdminLogin(ctx, name, func(string) error { return outputFailed }); !errors.Is(err, outputFailed) {
		t.Fatalf("rotation failed handoff: %v", err)
	}
	get(tenantsPath, rotatedSession, 200)
	if err := store.RotateAdminLogin(ctx, name, handoff); err != nil || oldCredential == credential {
		t.Fatalf("operator did not receive a replacement login credential: %v", err)
	}
	get(tenantsPath, rotatedSession, 401)
	request(http.MethodPost, loginPath, origin, loginBody(oldCredential), "", nil, 401)
	newSession := login()
	if _, err := db.ExecContext(ctx, "UPDATE admin_operators SET session_expires_at = statement_timestamp() WHERE name = $1", name); err != nil {
		t.Fatal(err)
	}
	get(tenantsPath, newSession, 401)
}
