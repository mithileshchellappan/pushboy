package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/apns"
	"github.com/mithileshchellappan/pushboy/internal/config"
	"github.com/mithileshchellappan/pushboy/internal/fcm"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

type tenantDispatchProviderStore interface {
	DispatchVersion(context.Context, model.ProviderRef, model.Platform) (int64, error)
	DispatchCredentials(context.Context, model.ProviderRef, model.Platform, int64) (storage.TenantProviderNamespace, []byte, error)
	MarkAuthorizationFailed(context.Context, model.ProviderRef, int64) error
}

type TenantChannelRouter struct {
	providers   tenantDispatchProviderStore
	config      *config.Config
	mu          sync.Mutex
	clients     map[model.ProviderRef]*TenantChannelClient
	pushClients map[model.ProviderRef]tenantDeliveryClient
	laClients   map[model.ProviderRef]tenantDeliveryClient
}

type TenantChannelClient struct {
	*apns.Client
	version int64
}

func NewTenantChannelRouter(providers *storage.TenantProviderStore, cfg *config.Config) *TenantChannelRouter {
	router := &TenantChannelRouter{
		config:      cfg,
		clients:     make(map[model.ProviderRef]*TenantChannelClient),
		pushClients: make(map[model.ProviderRef]tenantDeliveryClient),
		laClients:   make(map[model.ProviderRef]tenantDeliveryClient),
	}
	if providers != nil {
		router.providers = providers
	}
	return router
}

func (r *TenantChannelRouter) Resolve(ctx context.Context, ref model.ProviderRef) (*TenantChannelClient, error) {
	if r == nil || r.providers == nil || r.config == nil || ref.TenantID == uuid.Nil || ref.RouteID == uuid.Nil {
		return nil, storage.ErrProviderRouteUnavailable
	}
	version, err := r.providers.DispatchVersion(ctx, ref, model.APNS)
	if err != nil {
		return nil, storage.ErrProviderRouteUnavailable
	}
	r.mu.Lock()
	cached := r.clients[ref]
	r.mu.Unlock()
	if cached != nil && cached.version == version {
		return cached, nil
	}

	namespace, credential, err := r.providers.DispatchCredentials(ctx, ref, model.APNS, version)
	if err != nil {
		return nil, storage.ErrProviderRouteUnavailable
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if cached := r.clients[ref]; cached != nil {
		switch {
		case cached.version == version:
			return cached, nil
		case cached.version > version:
			return nil, storage.ErrProviderRouteUnavailable
		}
	}
	cfg := r.config
	client, err := r.newAPNsClient(namespace, credential, cfg.LAAPNSClientPool, cfg.LAAPNSMaxConcurrent)
	if err != nil {
		return nil, err
	}
	resolved := &TenantChannelClient{Client: client, version: version}
	r.clients[ref] = resolved
	return resolved, nil
}

func (c *TenantChannelClient) CredentialVersion() int64 {
	return c.version
}

func (r *TenantChannelRouter) ObserveResult(ctx context.Context, ref model.ProviderRef, version int64, err error) error {
	if errors.Is(err, model.ErrProviderAuthorization) {
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		if saveErr := r.providers.MarkAuthorizationFailed(saveCtx, ref, version); saveErr != nil {
			return fmt.Errorf("%w: could not record route readiness", model.ErrProviderAuthorization)
		}
	}
	return err
}

type TenantAdmission func(context.Context, model.ProviderRef, int64) error

type admittedDispatcher interface {
	SendWithAdmission(context.Context, string, *model.NotificationPayload, model.ProviderAdmission) error
	SendLiveActivityWithAdmission(context.Context, string, *model.LiveActivityRequest, model.ProviderAdmission) error
}

type tenantDeliveryClient struct {
	dispatcher admittedDispatcher
	version    int64
}

func (r *TenantChannelRouter) SendPush(ctx context.Context, attempt storage.TenantPushAttempt, payload *model.NotificationPayload, admit TenantAdmission) error {
	if admit == nil {
		return model.ErrProviderAdmissionCheck
	}
	ref := attempt.ProviderRef
	client, err := r.resolveDelivery(ctx, ref, attempt.Platform, attempt.CredentialVersion, false)
	if err != nil {
		return err
	}
	checked := false
	err = client.dispatcher.SendWithAdmission(ctx, attempt.Token, payload, func(ctx context.Context) error {
		checked = true
		return admit(ctx, ref, client.version)
	})
	// OAuth can fail before admission. Check eligibility before marking this route unready.
	var admissionErr error
	if !checked && attempt.Platform == model.FCM && (errors.Is(err, model.ErrProviderAuthorization) || errors.Is(err, model.ErrProviderUnavailable)) {
		admissionErr = admit(ctx, ref, client.version)
	}
	err = r.ObserveResult(ctx, ref, client.version, err)
	if errors.Is(admissionErr, model.ErrProviderAdmission) {
		return model.ErrProviderAdmission
	}
	return err
}

func (r *TenantChannelRouter) SendPrivateLiveActivity(ctx context.Context, ref model.ProviderRef, platform model.Platform, token string, request *model.LiveActivityRequest, admit TenantAdmission) error {
	if admit == nil {
		return model.ErrProviderAdmissionCheck
	}
	if request == nil || request.InputPushChannel != "" || !request.Private.Valid() {
		return model.ErrProviderFailed
	}
	client, err := r.resolveDelivery(ctx, ref, platform, 0, true)
	if err != nil {
		return err
	}
	err = client.dispatcher.SendLiveActivityWithAdmission(ctx, token, request, func(ctx context.Context) error {
		return admit(ctx, ref, client.version)
	})
	return r.ObserveResult(ctx, ref, client.version, err)
}

func (r *TenantChannelRouter) SendPublicLiveActivityBroadcast(ctx context.Context, ref model.ProviderRef, channelID string, request *model.LiveActivityRequest, admit TenantAdmission) error {
	if admit == nil {
		return model.ErrProviderAdmissionCheck
	}
	if channelID == "" || request == nil || request.Private != nil ||
		(request.Action != model.LiveActivityActionUpdate && request.Action != model.LiveActivityActionEnd) {
		return model.ErrProviderFailed
	}
	client, err := r.Resolve(ctx, ref)
	if err != nil {
		return err
	}
	version := client.CredentialVersion()
	err = client.SendLiveActivityBroadcastWithAdmission(ctx, channelID, request, func(ctx context.Context) error {
		return admit(ctx, ref, version)
	})
	return r.ObserveResult(ctx, ref, version, err)
}

func (r *TenantChannelRouter) resolveDelivery(ctx context.Context, ref model.ProviderRef, platform model.Platform, version int64, liveActivity bool) (tenantDeliveryClient, error) {
	if r == nil || r.providers == nil || r.config == nil || ref.TenantID == uuid.Nil || ref.RouteID == uuid.Nil ||
		(platform != model.APNS && platform != model.FCM) {
		return tenantDeliveryClient{}, storage.ErrProviderRouteUnavailable
	}
	cache := r.pushClients
	if liveActivity {
		cache = r.laClients
		err := storage.RetryTenantPushDB(ctx, func(ctx context.Context) error {
			var err error
			version, err = r.providers.DispatchVersion(ctx, ref, platform)
			return err
		})
		if err != nil {
			return tenantDeliveryClient{}, pushRouteError(err)
		}
	}
	if version < 1 {
		return tenantDeliveryClient{}, storage.ErrProviderRouteUnavailable
	}
	r.mu.Lock()
	cached := cache[ref]
	r.mu.Unlock()
	if cached.version == version && cached.dispatcher != nil {
		return cached, nil
	}
	if cached.version > version {
		return tenantDeliveryClient{}, storage.ErrProviderRouteUnavailable
	}

	var namespace storage.TenantProviderNamespace
	var credential []byte
	err := storage.RetryTenantPushDB(ctx, func(ctx context.Context) error {
		var err error
		namespace, credential, err = r.providers.DispatchCredentials(ctx, ref, platform, version)
		return err
	})
	if err != nil {
		return tenantDeliveryClient{}, pushRouteError(err)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if cached := cache[ref]; cached.dispatcher != nil {
		switch {
		case cached.version == version:
			return cached, nil
		case cached.version > version:
			return tenantDeliveryClient{}, storage.ErrProviderRouteUnavailable
		}
	}
	cfg := r.config
	var client admittedDispatcher
	switch platform {
	case model.APNS:
		pool, maxConcurrent := cfg.APNSClientPool, cfg.APNSMaxConcurrent
		if liveActivity {
			pool, maxConcurrent = cfg.LAAPNSClientPool, cfg.LAAPNSMaxConcurrent
		}
		client, err = r.newAPNsClient(namespace, credential, pool, maxConcurrent)
	case model.FCM:
		pool, maxConcurrent := cfg.FCMClientPool, cfg.FCMMaxConcurrent
		if liveActivity {
			pool, maxConcurrent = cfg.LAFCMClientPool, cfg.LAFCMMaxConcurrent
		}
		client, err = fcm.NewClientForProject(ctx, credential, namespace.ApplicationID, pool, maxConcurrent, cfg.MaxRetryNotification)
	}
	if err != nil {
		return tenantDeliveryClient{}, storage.ErrProviderRouteUnavailable
	}
	resolved := tenantDeliveryClient{dispatcher: client, version: version}
	cache[ref] = resolved
	return resolved, nil
}

func pushRouteError(err error) error {
	if errors.Is(err, storage.ErrProviderRouteUnavailable) {
		return storage.ErrProviderRouteUnavailable
	}
	return model.ErrProviderAdmissionCheck
}

func (r *TenantChannelRouter) newAPNsClient(namespace storage.TenantProviderNamespace, credential []byte, poolSize, maxConcurrent int) (*apns.Client, error) {
	var creds storage.APNsCredentials
	if err := json.Unmarshal(credential, &creds); err != nil {
		return nil, storage.ErrProviderRouteUnavailable
	}
	cfg := r.config
	return apns.NewClient([]byte(creds.PrivateKey), creds.KeyID, creds.TeamID, namespace.ApplicationID,
		namespace.Environment == "sandbox", cfg.APNSEndpoint, poolSize, maxConcurrent, cfg.MaxRetryNotification), nil
}
