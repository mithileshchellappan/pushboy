package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

func TestTenantServerKeyManagement(t *testing.T) {
	ctx := t.Context()
	store := openTenantUserSendTestStore(t, ctx)
	router := New(store, nil, nil, nil).setupRouter()
	var secrets []string
	bootstrap := func(name string) (string, string) {
		t.Helper()
		var key string
		if err := store.BootstrapTenant(ctx, name, func(_ storage.Tenant, bearer string) error {
			key = bearer
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		secrets = append(secrets, key)
		id, _, _ := strings.Cut(key, ".")
		return id, key
	}
	oldID, oldKey := bootstrap("key owner")
	_, otherKey := bootstrap("other tenant")
	const keys = "/v1/keys"
	const topics = "/v1/topics"
	const read = `{"scopes":["read"]}`
	request := func(tb *testing.T, method, path, key, body string, want int) string {
		tb.Helper()
		req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		req.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		response := res.Body.String()
		if res.Code != want {
			tb.Fatalf("%s %s returned %d, want %d", method, path, res.Code, want)
		}
		if res.Header().Get("Cache-Control") != "no-store" {
			tb.Fatalf("%s %s is missing Cache-Control: no-store", method, path)
		}
		headers := fmt.Sprint(res.Header())
		for _, secret := range secrets {
			_, fragment, _ := strings.Cut(secret, ".")
			if strings.Contains(response, fragment) || strings.Contains(headers, fragment) {
				tb.Fatalf("%s %s exposed an existing secret", method, path)
			}
		}
		if want >= 400 && strings.Contains(response, `"key"`) {
			tb.Fatalf("%s %s returned a key on error", method, path)
		}
		if want == http.StatusNoContent && response != "" {
			tb.Fatalf("%s %s returned a body with 204", method, path)
		}
		return response
	}
	issue := func(key, body string) (string, string) {
		t.Helper()
		response := request(t, http.MethodPost, keys, key, body, http.StatusCreated)
		var issued map[string]string
		if err := json.Unmarshal([]byte(response), &issued); err != nil || len(issued) != 2 {
			t.Fatal("issuance did not return exactly id and key")
		}
		id, err := uuid.Parse(issued["id"])
		newKey := issued["key"]
		if err != nil || id == uuid.Nil || !strings.HasPrefix(newKey, id.String()+".") || strings.Count(response, newKey) != 1 {
			t.Fatal("issuance returned an invalid ID or bearer")
		}
		secrets = append(secrets, newKey)
		return id.String(), newKey
	}

	request(t, http.MethodPost, keys, "", read, http.StatusUnauthorized)
	for _, invalid := range []struct{ name, body string }{
		{"missing scopes", `{}`},
		{"empty scopes", `{"scopes":[]}`},
		{"null scope", `{"scopes":["read",null]}`},
		{"unknown scope", `{"scopes":["unknown"]}`},
		{"repeated scope", `{"scopes":["read","read"]}`},
		{"duplicate field", `{"scopes":["read"],"scopes":["send"]}`},
		{"unknown field", fmt.Sprintf(`{"scopes":["read"],"key":%q}`, oldKey)},
		{"invalid expiry", `{"scopes":["read"],"expiresAt":"tomorrow"}`},
		{"past expiry", `{"scopes":["read"],"expiresAt":"2000-01-01T00:00:00Z"}`},
		{"trailing value", read + ` {}`},
	} {
		t.Run(invalid.name, func(t *testing.T) {
			request(t, http.MethodPost, keys, oldKey, invalid.body, http.StatusBadRequest)
		})
	}

	expires := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	withExpiry := func(scopes string, expiry time.Time) string {
		return fmt.Sprintf(`{"scopes":%s,"expiresAt":%q}`, scopes, expiry.Format(time.RFC3339))
	}
	_, manager := issue(oldKey, withExpiry(`["keys:manage","read"]`, expires))
	_, reader := issue(manager, withExpiry(`["read"]`, expires))
	_, unboundedReader := issue(oldKey, read)
	request(t, http.MethodGet, topics, oldKey, "", http.StatusOK)
	request(t, http.MethodGet, topics, manager, "", http.StatusOK)
	request(t, http.MethodGet, topics, reader, "", http.StatusOK)
	request(t, http.MethodGet, topics, unboundedReader, "", http.StatusOK)
	request(t, http.MethodPost, keys, manager, withExpiry(`["send"]`, expires), http.StatusForbidden)
	request(t, http.MethodPost, keys, manager, read, http.StatusForbidden)
	request(t, http.MethodPost, keys, manager, withExpiry(`["read"]`, expires.Add(time.Hour)), http.StatusForbidden)
	request(t, http.MethodPost, keys, reader, read, http.StatusForbidden)

	oldPath := keys + "/" + oldID
	request(t, http.MethodDelete, oldPath, reader, "", http.StatusForbidden)
	foreign := request(t, http.MethodDelete, oldPath, otherKey, "", http.StatusNotFound)
	missing := request(t, http.MethodDelete, keys+"/"+uuid.NewString(), otherKey, "", http.StatusNotFound)
	if foreign != missing {
		t.Fatal("foreign and missing keys returned distinguishable errors")
	}
	request(t, http.MethodGet, topics, oldKey, "", http.StatusOK)
	request(t, http.MethodDelete, oldPath, manager, "", http.StatusNoContent)
	request(t, http.MethodDelete, oldPath, manager, "", http.StatusNoContent)
	request(t, http.MethodPost, keys, oldKey, read, http.StatusUnauthorized)
	request(t, http.MethodGet, topics, oldKey, "", http.StatusUnauthorized)
	request(t, http.MethodGet, topics, reader, "", http.StatusOK)
	request(t, http.MethodGet, topics, manager, "", http.StatusOK)
	request(t, http.MethodGet, topics, otherKey, "", http.StatusOK)
}
