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
	for _, test := range []struct {
		name         string
		version      int64
		versionCalls int
		unavailable  bool
	}{
		{"claimed route", 1, 0, false},
		{"claimed route changed during retry", 1, 0, true},
		{"version lookup", 0, 3, false},
		{"version lookup changed during retry", 0, 3, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			providers := &fakeTenantDispatchProviderStore{unavailable: test.unavailable}
			router := NewTenantChannelRouter(nil, &config.Config{APNSClientPool: 1, LAAPNSClientPool: 1})
			router.providers = providers
			ref := model.ProviderRef{TenantID: uuid.New(), RouteID: uuid.New()}
			client, err := router.resolveDelivery(ctx, ref, model.APNS, test.version == 0, test.version)
			if test.unavailable {
				if !errors.Is(err, model.ErrProviderRouteUnavailable) || client.dispatcher != nil {
					t.Fatalf("resolved unavailable route: %v", err)
				}
			} else if err != nil || client.dispatcher == nil || client.version != 1 {
				t.Fatalf("did not resolve route after retry: %v", err)
			}
			if !test.unavailable && test.version > 0 {
				cached, err := router.resolveDelivery(ctx, ref, model.APNS, false, 1)
				if err != nil || cached.dispatcher != client.dispatcher {
					t.Fatalf("planned route cache hit: %v", err)
				}
			}
			if providers.versionCalls != test.versionCalls || providers.credentialCalls != 2 {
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

type rejectedPush struct {
	admittedDispatcher
	beforeAdmission bool
	err             error
}

func (d rejectedPush) SendWithAdmission(ctx context.Context, _ string, _ *model.NotificationPayload, admit model.ProviderAdmission) error {
	if !d.beforeAdmission {
		if err := admit.Check(ctx); err != nil {
			return err
		}
	}
	return d.err
}

func TestPushCredentialFailureAfterRotation(t *testing.T) {
	providers := &fakeTenantDispatchProviderStore{}
	router := NewTenantChannelRouter(nil, &config.Config{})
	router.providers = providers
	ref := model.ProviderRef{TenantID: uuid.New(), RouteID: uuid.New()}
	router.pushClients[ref] = tenantDeliveryClient{dispatcher: rejectedPush{beforeAdmission: true, err: model.ErrProviderAuthorization}, version: 3}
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

func TestFCMRecipientFailuresKeepRouteReady(t *testing.T) {
	router := NewTenantChannelRouter(nil, &config.Config{})
	router.providers = &fakeTenantDispatchProviderStore{}
	ref := model.ProviderRef{TenantID: uuid.New(), RouteID: uuid.New()}
	for _, rejection := range []error{model.ErrProviderRegistrationMismatch, model.ErrProviderThirdPartyAuth} {
		router.pushClients[ref] = tenantDeliveryClient{dispatcher: rejectedPush{err: rejection}, version: 1}
		err := router.SendPush(t.Context(), ref, model.FCM, 1, "token", &model.NotificationPayload{}, func(context.Context, model.ProviderRef, int64) error {
			return nil
		})
		if !errors.Is(err, rejection) {
			t.Fatalf("FCM route returned %v for %v", err, rejection)
		}
	}
}
