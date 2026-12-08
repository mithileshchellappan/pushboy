package server

import (
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/mithileshchellappan/pushboy/internal/storage"
	"gopkg.in/yaml.v3"
)

func TestOpenAPIRoutesMatchRouter(t *testing.T) {
	data, err := os.ReadFile("../../docs/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Paths map[string]map[string]yaml.Node `yaml:"paths"`
	}
	if err := yaml.Unmarshal(data, &spec); err != nil {
		t.Fatal(err)
	}
	if len(spec.Paths) == 0 {
		t.Fatal("OpenAPI spec has no paths")
	}

	documented := make(map[string]bool)
	for path, item := range spec.Paths {
		for method := range item {
			switch method {
			case "get", "put", "post", "delete", "options", "head", "patch", "trace":
				documented[strings.ToUpper(method)+" "+path] = true
			}
		}
	}

	// Use production storage capabilities and enable the optional admin routes.
	srv := New(&storage.PostgresStore{}, nil, nil, nil)
	if err := srv.EnableAdmin("https://admin.example.test"); err != nil {
		t.Fatal(err)
	}
	router := srv.setupRouter()
	mounted := make(map[string]bool)
	err = chi.Walk(router, func(method, path string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		// Nested Chi group roots may be exposed both with and without a trailing slash.
		if bare := strings.TrimSuffix(path, "/"); bare != "" && bare != path {
			ctx := chi.NewRouteContext()
			if router.Match(ctx, method, bare) && ctx.RoutePattern() == bare {
				path = bare
			}
		}
		mounted[method+" "+path] = true
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, route := range slices.Sorted(maps.Keys(mounted)) {
		if !documented[route] {
			t.Errorf("mounted route missing from OpenAPI: %s", route)
		}
	}
	for _, route := range slices.Sorted(maps.Keys(documented)) {
		if !mounted[route] {
			t.Errorf("OpenAPI operation has no mounted route: %s", route)
		}
	}
}
