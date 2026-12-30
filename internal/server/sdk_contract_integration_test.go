package server

import (
	"encoding/json"
	"maps"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

type sdkExchangeIDs map[string]string

func (ids sdkExchangeIDs) fill(text string) string {
	return regexp.MustCompile(`\$\w+`).ReplaceAllStringFunc(text, func(name string) string {
		if ids[name] == "" {
			ids[name] = uuid.NewString()
		}
		return ids[name]
	})
}

func (ids sdkExchangeIDs) match(t *testing.T, want, got any) {
	t.Helper()
	if fields, ok := want.(map[string]any); ok {
		reply, _ := got.(map[string]any)
		for name, value := range fields {
			ids.match(t, value, reply[name])
		}
		return
	}
	name, isText := want.(string)
	if isText && strings.HasPrefix(name, "$") && ids[name] == "" {
		value, _ := got.(string)
		if id, err := uuid.Parse(value); err != nil || id == uuid.Nil || slices.Contains(slices.Collect(maps.Values(ids)), value) {
			t.Fatalf("got %v for %s, want a new ID", got, name)
		}
		ids[name] = value
		return
	}
	if isText {
		want = ids.fill(name)
	}
	if got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestIOSInstallationContract(t *testing.T) {
	ctx := t.Context()
	store := openTenantUserSendTestStore(t, ctx)
	router := New(store, nil, nil, nil).setupRouter()
	files, err := filepath.Glob("sdk/ios/Tests/PushboyTests/Fixtures/exchanges/*.json")
	if err != nil || len(files) == 0 {
		t.Fatalf("find recorded SDK exchanges: %v", err)
	}
	for _, file := range files {
		name := strings.TrimSuffix(filepath.Base(file), ".json")
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			var exchanges []struct {
				Method, Path string
				Body         json.RawMessage
				Status       int
				Reply        any
				Delayed      bool
			}
			if err := json.Unmarshal(data, &exchanges); err != nil {
				t.Fatal(err)
			}
			var key string
			if err := store.BootstrapTenant(ctx, name, func(_ storage.Tenant, issued string) error {
				key = issued
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			ids := sdkExchangeIDs{}
			for _, exchange := range exchanges {
				if exchange.Delayed {
					continue
				}
				req := httptest.NewRequestWithContext(ctx, exchange.Method, ids.fill(exchange.Path), strings.NewReader(ids.fill(string(exchange.Body))))
				req.Header.Set("Authorization", "Bearer "+key)
				res := httptest.NewRecorder()
				router.ServeHTTP(res, req)
				var reply any
				isJSON := json.Unmarshal(res.Body.Bytes(), &reply) == nil
				if res.Code != exchange.Status || isJSON != (exchange.Reply != nil) {
					t.Fatalf("%s %s returned %d %s, want %d", exchange.Method, exchange.Path, res.Code, res.Body, exchange.Status)
				}
				if isJSON {
					ids.match(t, exchange.Reply, reply)
				}
			}
		})
	}
}
