package server

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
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

func (ids sdkExchangeIDs) secret(installation string) string {
	digest := sha256.Sum256([]byte(ids.fill(installation)))
	return base64.RawURLEncoding.EncodeToString(digest[:])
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
	providers, err := storage.NewTenantProviderStore(store, "fixture", `{"fixture":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}`)
	if err != nil {
		t.Fatal(err)
	}
	router := New(store, nil, nil, providers).setupRouter()
	signingKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	encodedKey, err := x509.MarshalECPrivateKey(signingKey)
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := json.Marshal(storage.APNsCredentials{
		KeyID: "AAAAAAAAAA", TeamID: "BBBBBBBBBB",
		PrivateKey: string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: encodedKey})),
	})
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for _, folder := range []string{"exchanges", "exchanges/phone"} {
		recorded, err := filepath.Glob("sdk/ios/Tests/PushboyTests/Fixtures/" + folder + "/*.json")
		if err != nil || len(recorded) == 0 {
			t.Fatalf("find recorded SDK %s: %v", folder, err)
		}
		files = append(files, recorded...)
	}
	if folder := os.Getenv("PUSHBOY_RECORDINGS"); folder != "" {
		histories, err := filepath.Glob(filepath.Join(folder, "*.json"))
		if err != nil || len(histories) == 0 {
			t.Fatalf("find random SDK histories: %v", err)
		}
		files = append(files, histories...)
	}
	recordedID := regexp.MustCompile(`(?i)[\da-f]{8}(-[\da-f]{4}){3}-[\da-f]{12}`)
	for _, file := range files {
		name := strings.TrimSuffix(filepath.Base(file), ".json")
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			data = recordedID.ReplaceAllFunc(data, func(id []byte) []byte {
				return []byte("$" + strings.ToLower(strings.ReplaceAll(string(id), "-", "")))
			})
			var exchanges []struct {
				Method, Path, Previous string
				Body                   json.RawMessage
				Status                 int
				Reply                  any
				Delayed                bool
			}
			if err := json.Unmarshal(data, &exchanges); err != nil {
				t.Fatal(err)
			}
			var tenantID uuid.UUID
			var key string
			if err := store.BootstrapTenant(ctx, name, func(tenant storage.Tenant, issued string) error {
				tenantID, key = tenant.ID, issued
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			route, err := providers.Create(ctx, tenantID, storage.TenantProviderNamespace{
				Provider: "apns", Environment: "sandbox", ApplicationID: "com.example.sdk",
			}, true, credentials)
			if err != nil {
				t.Fatal(err)
			}
			ids := sdkExchangeIDs{"$route": route.ID.String(), "$app": tenantID.String()}
			for _, exchange := range exchanges {
				if exchange.Delayed {
					continue
				}
				req := httptest.NewRequestWithContext(ctx, exchange.Method, ids.fill(exchange.Path), strings.NewReader(ids.fill(string(exchange.Body))))
				req.Header.Set("Authorization", "Bearer "+key)
				if phone, ok := strings.CutPrefix(exchange.Path, "/v1/mobile/devices/"); ok {
					phone, _, _ = strings.Cut(phone, "/")
					req.Header.Set("X-Pushboy-App-Key", tenantID.String())
					req.Header.Set("Authorization", "Bearer "+ids.secret(phone))
					if exchange.Previous != "" {
						req.Header.Set("X-Pushboy-Source-Credential", ids.secret(exchange.Previous))
					}
				}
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
