package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

func TestRouterRequiresTenantKeyForEveryDataRoute(t *testing.T) {
	router := New(nil, nil, nil, nil).setupRouter()
	parameter := regexp.MustCompile(`\{[^}]+\}`)
	routes := 0
	if err := chi.Walk(router, func(method, pattern string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if !strings.HasPrefix(pattern, "/v1/") {
			return fmt.Errorf("unexpected route: %s %s", method, pattern)
		}
		if method == http.MethodGet && pattern == "/v1/ping" {
			return nil
		}
		routes++
		path := parameter.ReplaceAllString(pattern, "32a9bc2e-22fa-4a69-9a67-a3a198984ccb")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(method, path, nil))
		if response.Code != http.StatusUnauthorized || response.Header().Get("WWW-Authenticate") != "Bearer" {
			return fmt.Errorf("%s %s without a key = %d, want 401 with Bearer challenge", method, path, response.Code)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if routes == 0 {
		t.Fatal("no tenant data routes are mounted")
	}

	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/ping", nil))
	if response.Code != http.StatusOK || response.Body.String() != "pong" {
		t.Fatalf("GET /v1/ping = %d %q, want 200 pong", response.Code, response.Body.String())
	}
}
