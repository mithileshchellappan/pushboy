package dispatch

import (
	"context"
	"database/sql/driver"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/mithileshchellappan/pushboy/internal/config"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

func TestTenantPushRouteRetriesDatabaseReads(t *testing.T) {
	for _, unavailable := range []bool{false, true} {
		name := "recovers"
		if unavailable {
			name = "route changed during retry"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			providers := &fakeTenantDispatchProviderStore{unavailable: unavailable}
			router := NewTenantChannelRouter(nil, &config.Config{APNSClientPool: 1})
			router.providers = providers
			ref := model.ProviderRef{TenantID: uuid.New(), RouteID: uuid.New()}
			client, err := router.resolveDelivery(ctx, ref, model.APNS, false, 0)
			if unavailable {
				if !errors.Is(err, model.ErrProviderRouteUnavailable) || client.dispatcher != nil {
					t.Fatalf("resolved unavailable route: %v", err)
				}
			} else if err != nil || client.dispatcher == nil || client.version != 1 {
				t.Fatalf("did not resolve route after retry: %v", err)
			}
			if !unavailable {
				cached, err := router.resolveDelivery(ctx, ref, model.APNS, false, 1)
				if err != nil || cached.dispatcher != client.dispatcher {
					t.Fatalf("planned route cache hit: %v", err)
				}
			}
			if providers.versionCalls != 3 || providers.credentialCalls != 2 {
				t.Fatalf("database reads: %d version, %d credentials", providers.versionCalls, providers.credentialCalls)
			}
		})
	}
}

type fakeTenantDispatchProviderStore struct {
	versionCalls, credentialCalls int
	unavailable                   bool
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

func (s *fakeTenantDispatchProviderStore) DispatchCredentials(context.Context, model.ProviderRef, model.Platform, int64) (storage.TenantProviderNamespace, []byte, error) {
	s.credentialCalls++
	if s.credentialCalls == 1 {
		return storage.TenantProviderNamespace{}, nil, driver.ErrBadConn
	}
	if s.unavailable {
		return storage.TenantProviderNamespace{}, nil, storage.ErrProviderRouteUnavailable
	}
	return storage.TenantProviderNamespace{ApplicationID: "test.app"}, []byte(`{}`), nil
}

func (s *fakeTenantDispatchProviderStore) MarkAuthorizationFailed(context.Context, model.ProviderRef, int64) error {
	panic("unexpected authorization failure")
}

type rejectedCredentials struct{ admittedDispatcher }

func (rejectedCredentials) SendWithAdmission(context.Context, string, *model.NotificationPayload, model.ProviderAdmission) error {
	return model.ErrProviderAuthorization
}

func TestPushCredentialFailureAfterRotation(t *testing.T) {
	providers := &fakeTenantDispatchProviderStore{}
	router := NewTenantChannelRouter(nil, &config.Config{})
	router.providers = providers
	ref := model.ProviderRef{TenantID: uuid.New(), RouteID: uuid.New()}
	router.pushClients[ref] = tenantDeliveryClient{dispatcher: rejectedCredentials{}, version: 3}
	for range 20 {
		err := router.SendPush(t.Context(), ref, model.FCM, 3, "token", &model.NotificationPayload{}, func(_ context.Context, route model.ProviderRef, version int64) error {
			if route != ref || version != 3 {
				t.Fatal("wrong route checked after pre-admission failure")
			}
			return model.ErrProviderAdmission
		})
		if !errors.Is(err, model.ErrProviderAdmission) {
			t.Fatalf("stale authorization failure: %v", err)
		}
	}
	if providers.versionCalls != 0 || providers.credentialCalls != 0 {
		t.Fatal("cached clients fetched configuration per token")
	}
}
