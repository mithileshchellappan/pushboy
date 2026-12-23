package service

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/apns"
	"github.com/mithileshchellappan/pushboy/internal/dispatch"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

var ErrLAChannelProviderFailed = errors.New("live activity channel provider failed")

type TenantLAChannels struct {
	store  *storage.PostgresStore
	routes *dispatch.TenantChannelRouter
}

const (
	tenantLAChannelRequestTimeout     = 30 * time.Second
	tenantLAChannelSaveTimeout        = 2 * time.Second
	tenantLAChannelActivationAttempts = 2
	tenantLAChannelProvisioningGrace  = tenantLAChannelRequestTimeout + (tenantLAChannelActivationAttempts+1)*tenantLAChannelSaveTimeout
)

func NewTenantLAChannels(store *storage.PostgresStore, routes *dispatch.TenantChannelRouter) *TenantLAChannels {
	return &TenantLAChannels{store: store, routes: routes}
}

func (s *TenantLAChannels) Provision(ctx context.Context, tenantID uuid.UUID, requested storage.TenantLAChannel, public bool) (storage.TenantLAChannel, bool, error) {
	if !public {
		return storage.TenantLAChannel{}, false, storage.ErrInvalidTenantResource
	}
	existing, err := s.store.MatchTenantLAChannel(ctx, tenantID, requested)
	if !errors.Is(err, storage.Errors.NotFound) {
		return existing, false, err
	}
	ref := model.ProviderRef{TenantID: tenantID, RouteID: requested.ProviderConfigID}
	client, err := s.routes.Resolve(ctx, ref)
	if err != nil {
		if targetErr := s.store.CheckTenantLAChannelTarget(ctx, tenantID, requested); targetErr != nil {
			return storage.TenantLAChannel{}, false, targetErr
		}
		return storage.TenantLAChannel{}, false, err
	}
	createDeadline := time.Now().Add(tenantLAChannelRequestTimeout)
	channel, reserved, err := s.store.ReserveTenantLAChannel(ctx, tenantID, requested, client.CredentialVersion())
	if err != nil || !reserved {
		return channel, false, err
	}

	createCtx, cancel := context.WithDeadline(context.WithoutCancel(ctx), createDeadline)
	defer cancel()
	err = s.store.AdmitTenantLAChannelOperation(createCtx, tenantID, channel, client.CredentialVersion())
	if !time.Now().Before(createDeadline) {
		err = storage.ErrProviderRouteUnavailable
	}
	if err != nil {
		return s.releaseProvision(ctx, tenantID, channel, err)
	}
	channelID, err := client.CreateLiveActivityChannel(createCtx)

	if errors.Is(err, apns.ErrChannelRequestRejected) {
		providerErr := s.routes.ObserveResult(createCtx, ref, client.CredentialVersion(), err)
		return s.releaseProvision(ctx, tenantID, channel, tenantLAChannelProviderError(providerErr))
	}

	if err != nil {
		return s.uncertainProvision(ctx, tenantID, channel, channelID)
	}

	for range tenantLAChannelActivationAttempts {
		saveCtx, saveCancel := context.WithTimeout(context.WithoutCancel(ctx), tenantLAChannelSaveTimeout)
		active, err := s.store.RecordTenantLAChannel(saveCtx, tenantID, channel, channelID, storage.TenantLAChannelActive)
		saveCancel()
		if err == nil {
			return active, true, nil
		}
	}
	return s.uncertainProvision(ctx, tenantID, channel, channelID)
}

func (s *TenantLAChannels) releaseProvision(ctx context.Context, tenantID uuid.UUID, channel storage.TenantLAChannel, result error) (storage.TenantLAChannel, bool, error) {
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tenantLAChannelSaveTimeout)
	defer cancel()
	if err := s.store.ReleaseTenantLAChannel(saveCtx, tenantID, channel); err != nil {
		return s.uncertainProvision(ctx, tenantID, channel, "")
	}
	return storage.TenantLAChannel{}, false, result
}

func (s *TenantLAChannels) uncertainProvision(ctx context.Context, tenantID uuid.UUID, channel storage.TenantLAChannel, channelID string) (storage.TenantLAChannel, bool, error) {
	saveCtx, saveCancel := context.WithTimeout(context.WithoutCancel(ctx), tenantLAChannelSaveTimeout)
	recorded, err := s.store.RecordTenantLAChannel(saveCtx, tenantID, channel, channelID, storage.TenantLAChannelAmbiguous)
	saveCancel()
	if err == nil {
		return recorded, false, nil
	}

	readCtx, readCancel := context.WithTimeout(context.WithoutCancel(ctx), tenantLAChannelSaveTimeout)
	defer readCancel()
	current, err := s.store.GetTenantLAChannel(readCtx, tenantID, channel.ActivityID)
	if err == nil && current.ProvisioningID == channel.ProvisioningID && current.ChannelID == channelID {
		return current, current.State == storage.TenantLAChannelActive, nil
	}
	if channelID != "" {
		log.Printf("Could not record public APNs channel %q for tenant %s, route %s, activity %q, provisioning %s",
			channelID, tenantID, channel.ProviderConfigID, channel.ActivityID, channel.ProvisioningID)
	}
	if errors.Is(err, storage.Errors.NotFound) || (err == nil && current.ProvisioningID != channel.ProvisioningID) {
		return storage.TenantLAChannel{}, false, storage.Errors.Conflict
	}
	if err == nil {
		return current, false, nil
	}
	return storage.TenantLAChannel{}, false, err
}

func (s *TenantLAChannels) Get(ctx context.Context, tenantID uuid.UUID, activityID string) (storage.TenantLAChannel, error) {
	return s.store.GetTenantLAChannel(ctx, tenantID, activityID)
}

func (s *TenantLAChannels) Broadcast(ctx context.Context, tenantID uuid.UUID, activityID string, action model.LiveActivityAction, payload, options json.RawMessage) (storage.TenantLAChannel, error) {
	if action != model.LiveActivityActionUpdate && action != model.LiveActivityActionEnd {
		return storage.TenantLAChannel{}, storage.ErrInvalidTenantResource
	}
	trimmedPayload := strings.TrimSpace(string(payload))
	var payloadObj map[string]json.RawMessage
	if trimmedPayload == "" || trimmedPayload == "null" || json.Unmarshal([]byte(trimmedPayload), &payloadObj) != nil || payloadObj == nil {
		return storage.TenantLAChannel{}, storage.ErrInvalidTenantResource
	}
	parsedOptions, err := model.ParseLiveActivityOptions(options)
	if err != nil || parsedOptions.TTL != 0 {
		return storage.TenantLAChannel{}, storage.ErrInvalidTenantResource
	}
	switch parsedOptions.Expiration {
	case nil, float64(0), "0":
	default:
		return storage.TenantLAChannel{}, storage.ErrInvalidTenantResource
	}

	for _, value := range []any{parsedOptions.Timestamp, parsedOptions.StaleDate, parsedOptions.DismissalDate} {
		if _, _, err := model.ParseLiveActivityTime(value); err != nil {
			return storage.TenantLAChannel{}, storage.ErrInvalidTenantResource
		}
	}

	channel, err := s.store.GetTenantLAChannel(ctx, tenantID, activityID)
	if err != nil {
		return storage.TenantLAChannel{}, err
	}
	if channel.State != storage.TenantLAChannelActive || channel.ChannelID == "" {
		return storage.TenantLAChannel{}, storage.Errors.Conflict
	}

	ref := model.ProviderRef{TenantID: tenantID, RouteID: channel.ProviderConfigID}
	request := &model.LiveActivityRequest{
		Action:     action,
		ActivityID: channel.ActivityID,
		Payload:    payload,
		Options:    options,
		CreatedAt:  time.Now().UTC(),
	}
	sendCtx, cancel := context.WithTimeout(ctx, tenantLAChannelRequestTimeout)
	defer cancel()
	err = s.routes.SendPublicLiveActivityBroadcast(sendCtx, ref, channel.ChannelID, request, func(admitCtx context.Context, _ model.ProviderRef, version int64) error {
		admitErr := s.store.AdmitTenantLAChannelOperation(admitCtx, tenantID, channel, version)
		if errors.Is(admitErr, storage.ErrProviderRouteUnavailable) {
			return model.ErrProviderAdmission
		}
		if admitErr != nil {
			return model.ErrProviderAdmissionCheck
		}
		return nil
	})
	if err == nil {
		return channel, nil
	}
	switch {
	case errors.Is(err, model.ErrProviderPayloadTooLarge):
		return storage.TenantLAChannel{}, err
	case errors.Is(err, model.ErrProviderAdmission):
		current, readErr := s.store.GetTenantLAChannel(ctx, tenantID, activityID)
		if errors.Is(readErr, storage.Errors.NotFound) {
			return storage.TenantLAChannel{}, storage.Errors.NotFound
		}
		if readErr == nil && (current.State != storage.TenantLAChannelActive || current.ChannelID != channel.ChannelID || current.ProvisioningID != channel.ProvisioningID) {
			return storage.TenantLAChannel{}, storage.Errors.Conflict
		}
		return storage.TenantLAChannel{}, storage.ErrProviderRouteUnavailable
	case errors.Is(err, storage.ErrProviderRouteUnavailable), errors.Is(err, model.ErrProviderUnavailable),
		errors.Is(err, model.ErrProviderTransientRefusal), errors.Is(err, model.ErrProviderAdmissionCheck):
		return storage.TenantLAChannel{}, storage.ErrProviderRouteUnavailable
	default:
		return storage.TenantLAChannel{}, tenantLAChannelProviderError(err)
	}
}

func (s *TenantLAChannels) Delete(ctx context.Context, tenantID uuid.UUID, activityID string) error {
	deleteCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tenantLAChannelRequestTimeout)
	defer cancel()

	channel, err := s.store.GetTenantLAChannel(deleteCtx, tenantID, activityID)
	if err != nil {
		return err
	}
	if channel.ChannelID == "" {
		return s.store.RetireUnresolvedTenantLAChannel(deleteCtx, tenantID, channel, tenantLAChannelProvisioningGrace)
	}
	ref := model.ProviderRef{TenantID: tenantID, RouteID: channel.ProviderConfigID}
	client, err := s.routes.Resolve(deleteCtx, ref)
	if err != nil {
		return err
	}
	deleting, err := s.store.BeginTenantLAChannelDeletion(deleteCtx, tenantID, channel, client.CredentialVersion())
	if err != nil {
		return err
	}
	providerErr := client.DeleteLiveActivityChannel(deleteCtx, deleting.ChannelID)
	rejected := errors.Is(providerErr, apns.ErrChannelRequestRejected)
	providerErr = s.routes.ObserveResult(deleteCtx, ref, client.CredentialVersion(), providerErr)
	saveCtx, saveCancel := context.WithTimeout(context.WithoutCancel(deleteCtx), tenantLAChannelSaveTimeout)
	defer saveCancel()
	if providerErr == nil {
		return s.store.RemoveTenantLAChannel(saveCtx, tenantID, deleting)
	}
	if channel.State == storage.TenantLAChannelActive && rejected {
		if err := s.store.RestoreTenantLAChannel(saveCtx, tenantID, deleting); err != nil {
			return err
		}
	}
	return tenantLAChannelProviderError(providerErr)
}

func tenantLAChannelProviderError(err error) error {
	if errors.Is(err, model.ErrProviderAuthorization) {
		return errors.Join(ErrLAChannelProviderFailed, err)
	}
	return ErrLAChannelProviderFailed
}
