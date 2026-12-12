package dispatch

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"database/sql/driver"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/mithileshchellappan/pushboy/internal/config"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

func TestTenantPushUsesClaimedVersionAndRechecksAdmission(t *testing.T) {
	providers := &fakeTenantDispatchProviderStore{credential: testAPNsCredentials(t)}
	router := NewTenantChannelRouter(nil, &config.Config{APNSClientPool: 1, APNSEndpoint: "http://127.0.0.1:0"})
	router.providers = providers
	attempt := storage.TenantPushAttempt{
		ProviderRef: model.ProviderRef{TenantID: uuid.New(), RouteID: uuid.New()},
		Platform:    model.APNS, Token: "token",
	}
	var checked []int64
	admit := func(_ context.Context, ref model.ProviderRef, version int64) error {
		if ref != attempt.ProviderRef {
			t.Fatalf("wrong provider %v", ref)
		}
		checked = append(checked, version)
		return model.ErrProviderAdmission
	}
	for _, version := range []int64{7, 7, 8} {
		attempt.CredentialVersion = version
		err := router.SendPush(t.Context(), attempt, &model.NotificationPayload{}, admit)
		if !errors.Is(err, model.ErrProviderAdmission) {
			t.Fatalf("version %d admission refusal = %v", version, err)
		}
	}
	attempt.CredentialVersion = 7
	if err := router.SendPush(t.Context(), attempt, &model.NotificationPayload{}, admit); !errors.Is(err, model.ErrProviderRouteUnavailable) {
		t.Fatalf("outdated claim used after rotation: %v", err)
	}
	if providers.versionCalls != 0 || !slices.Equal(providers.credentialVersions, []int64{7, 7, 8}) ||
		!slices.Equal(checked, []int64{7, 7, 8}) {
		t.Fatalf("version reads %d, credential reads %v, admissions %v", providers.versionCalls, providers.credentialVersions, checked)
	}
}

type cachedFCMDispatcher struct {
	admittedDispatcher
	checkFirst bool
	result     error
}

func (d cachedFCMDispatcher) SendWithAdmission(ctx context.Context, _ string, _ *model.NotificationPayload, admit model.ProviderAdmission) error {
	if d.checkFirst {
		if err := admit(ctx); err != nil {
			return err
		}
	}
	return d.result
}

func TestTenantPushFCMRefreshBeforeAdmission(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		checkFirst              bool
		result, admission, want error
	}{
		{"rotated during OAuth", false, model.ErrProviderUnavailable, model.ErrProviderAdmission, model.ErrProviderAdmission},
		{"revoked old credentials", false, model.ErrProviderAuthorization, model.ErrProviderAdmission, model.ErrProviderAdmission},
		{"rejected current credentials", false, model.ErrProviderAuthorization, nil, model.ErrProviderAuthorization},
		{"inconclusive recheck", false, model.ErrProviderUnavailable, model.ErrProviderAdmissionCheck, model.ErrProviderUnavailable},
		{"rejected after admission", true, model.ErrProviderAuthorization, nil, model.ErrProviderAuthorization},
		{"refresh after initial send", true, model.ErrProviderUnavailable, nil, model.ErrProviderUnavailable},
		{"accepted", true, nil, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			providers := &fakeTenantDispatchProviderStore{}
			router := NewTenantChannelRouter(nil, &config.Config{})
			router.providers = providers
			ref := model.ProviderRef{TenantID: uuid.New(), RouteID: uuid.New()}
			attempt := storage.TenantPushAttempt{ProviderRef: ref, Platform: model.FCM, CredentialVersion: 7, Token: "token"}
			router.pushClients[ref] = tenantDeliveryClient{version: 7, dispatcher: cachedFCMDispatcher{checkFirst: tc.checkFirst, result: tc.result}}
			checks := 0
			err := router.SendPush(t.Context(), attempt, &model.NotificationPayload{}, func(_ context.Context, got model.ProviderRef, version int64) error {
				checks++
				if got != ref || version != 7 || providers.failedVersion != 0 {
					t.Fatal("admission must check the claimed route before recording authorization failure")
				}
				return tc.admission
			})
			if !errors.Is(err, tc.want) || checks != 1 || providers.versionCalls != 0 || len(providers.credentialVersions) != 0 {
				t.Fatalf("send result %v, checks %d, provider reads %+v", err, checks, providers)
			}
			if (providers.failedVersion == 7) != errors.Is(tc.result, model.ErrProviderAuthorization) {
				t.Fatalf("authorization failure recorded for version %d", providers.failedVersion)
			}
		})
	}
}

func testAPNsCredentials(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	credential, err := json.Marshal(storage.APNsCredentials{
		PrivateKey: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
	})
	if err != nil {
		t.Fatal(err)
	}
	return credential
}

func TestPrivateLiveActivityRouteRetriesDatabaseReads(t *testing.T) {
	for _, unavailable := range []bool{false, true} {
		name := "recovers"
		if unavailable {
			name = "route changed during retry"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			providers := &fakeTenantDispatchProviderStore{unavailable: unavailable, credential: testAPNsCredentials(t)}
			router := NewTenantChannelRouter(nil, &config.Config{LAAPNSClientPool: 1, APNSEndpoint: "http://127.0.0.1:0"})
			router.providers = providers
			ref := model.ProviderRef{TenantID: uuid.New(), RouteID: uuid.New()}
			request := &model.LiveActivityRequest{
				Action: model.LiveActivityActionUpdate,
				Private: &model.PrivateLiveActivityIdentity{
					InstanceID: uuid.New(), InstallationID: uuid.New(), OwnershipVersion: 1, DispatchVersion: 1,
				},
			}
			err := router.SendPrivateLiveActivity(ctx, ref, model.APNS, "token", request, func(_ context.Context, route model.ProviderRef, version int64) error {
				if route != ref || version != 1 {
					t.Fatalf("unexpected route %v version %d", route, version)
				}
				return model.ErrProviderAdmission
			})
			want := model.ErrProviderAdmission
			if unavailable {
				want = model.ErrProviderRouteUnavailable
			}
			if !errors.Is(err, want) {
				t.Fatalf("dispatch = %v, want %v", err, want)
			}
			if providers.versionCalls != 3 || !slices.Equal(providers.credentialVersions, []int64{1, 1}) {
				t.Fatalf("database reads: %d version, %v credentials", providers.versionCalls, providers.credentialVersions)
			}
		})
	}
}

type fakeTenantDispatchProviderStore struct {
	failedVersion      int64
	versionCalls       int
	credentialVersions []int64
	credential         []byte
	unavailable        bool
}

func (s *fakeTenantDispatchProviderStore) DispatchVersion(context.Context, model.ProviderRef, model.Platform) (int64, error) {
	s.versionCalls++
	switch s.versionCalls {
	case 1:
		return 0, &pq.Error{Code: "53300"}
	case 2:
		return 0, &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "server misbehaving", IsTemporary: true}}
	}
	return 1, nil
}

func (s *fakeTenantDispatchProviderStore) DispatchCredentials(_ context.Context, _ model.ProviderRef, _ model.Platform, version int64) (storage.TenantProviderNamespace, []byte, error) {
	s.credentialVersions = append(s.credentialVersions, version)
	if len(s.credentialVersions) == 1 {
		return storage.TenantProviderNamespace{}, nil, driver.ErrBadConn
	}
	if s.unavailable {
		return storage.TenantProviderNamespace{}, nil, storage.ErrProviderRouteUnavailable
	}
	return storage.TenantProviderNamespace{ApplicationID: "test.app"}, s.credential, nil
}

func (s *fakeTenantDispatchProviderStore) MarkAuthorizationFailed(_ context.Context, _ model.ProviderRef, version int64) error {
	s.failedVersion = version
	return nil
}
