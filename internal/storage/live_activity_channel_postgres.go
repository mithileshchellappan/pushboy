package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
)

type TenantLAChannelState string

const (
	TenantLAChannelProvisioning TenantLAChannelState = "provisioning"
	TenantLAChannelAmbiguous    TenantLAChannelState = "ambiguous"
	TenantLAChannelActive       TenantLAChannelState = "active"
	TenantLAChannelDeleting     TenantLAChannelState = "deleting"
)

type TenantLAChannel struct {
	ActivityID       string               `json:"activityId"`
	TopicID          string               `json:"topicId"`
	ProviderConfigID uuid.UUID            `json:"providerConfigId"`
	ProvisioningID   uuid.UUID            `json:"provisioningId"`
	ChannelID        string               `json:"channelId,omitempty"`
	State            TenantLAChannelState `json:"state"`
	CreatedAt        time.Time            `json:"createdAt"`
	DeletionAttempt  int64                `json:"-"`
}

const tenantLAChannelColumns = `topic_id, provider_config_id, provisioning_id, COALESCE(channel_id, ''), state, created_at, deletion_attempt`
const selectTenantLAChannel = `SELECT ` + tenantLAChannelColumns + `
	FROM live_activity_channels WHERE tenant_id = $1 AND activity_id = $2`

func scanTenantLAChannel(row *sql.Row, activityID string) (TenantLAChannel, error) {
	ch := TenantLAChannel{ActivityID: activityID}
	err := row.Scan(&ch.TopicID, &ch.ProviderConfigID, &ch.ProvisioningID, &ch.ChannelID, &ch.State, &ch.CreatedAt, &ch.DeletionAttempt)
	if errors.Is(err, sql.ErrNoRows) {
		return TenantLAChannel{}, Errors.NotFound
	}
	ch.CreatedAt = ch.CreatedAt.UTC()
	return ch, err
}

func (s *PostgresStore) GetTenantLAChannel(ctx context.Context, tenantID uuid.UUID, activityID string) (TenantLAChannel, error) {
	return scanTenantLAChannel(s.db.QueryRowContext(ctx, selectTenantLAChannel, tenantID, activityID), activityID)
}

func (s *PostgresStore) MatchTenantLAChannel(ctx context.Context, tenantID uuid.UUID, requested TenantLAChannel) (TenantLAChannel, error) {
	if !validTenantResourceText(requested.ActivityID, 128) || !validTenantResourceText(requested.TopicID, 128) ||
		requested.ProviderConfigID == uuid.Nil || requested.ActivityID == "." || requested.ActivityID == ".." {
		return TenantLAChannel{}, ErrInvalidTenantResource
	}
	existing, err := s.GetTenantLAChannel(ctx, tenantID, requested.ActivityID)
	if err != nil {
		return TenantLAChannel{}, err
	}
	if existing.TopicID != requested.TopicID || existing.ProviderConfigID != requested.ProviderConfigID {
		return TenantLAChannel{}, Errors.Conflict
	}
	return existing, nil
}

func (s *PostgresStore) CheckTenantLAChannelTarget(ctx context.Context, tenantID uuid.UUID, ch TenantLAChannel) error {
	var found bool
	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM topics t JOIN provider_configs pc ON pc.tenant_id = t.tenant_id
			WHERE t.tenant_id = $1 AND t.id = $2 AND pc.id = $3 AND pc.provider = 'apns'
		)`, tenantID, ch.TopicID, ch.ProviderConfigID).Scan(&found)
	if err == nil && !found {
		return Errors.NotFound
	}
	return err
}

func (s *PostgresStore) ReserveTenantLAChannel(ctx context.Context, tenantID uuid.UUID, ch TenantLAChannel, credentialVersion int64) (TenantLAChannel, bool, error) {
	provisioningID, err := uuid.NewRandom()
	if err != nil {
		return TenantLAChannel{}, false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return TenantLAChannel{}, false, err
	}
	defer tx.Rollback()
	if err := lockTenantLAActivity(ctx, tx, tenantID, ch.ActivityID); err != nil {
		return TenantLAChannel{}, false, err
	}
	var privateJobExists bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM live_activity_jobs WHERE tenant_id = $1 AND activity_id = $2)`,
		tenantID, ch.ActivityID).Scan(&privateJobExists); err != nil {
		return TenantLAChannel{}, false, err
	}
	if privateJobExists {
		return TenantLAChannel{}, false, Errors.Conflict
	}
	reserved, err := scanTenantLAChannel(tx.QueryRowContext(ctx, `
		INSERT INTO live_activity_channels (tenant_id, activity_id, topic_id, provider_config_id, provisioning_id, state, created_at)
		SELECT $1, $2, topic.id, pc.id, $5, 'provisioning', clock_timestamp()
		FROM topics topic
		JOIN provider_configs pc ON pc.tenant_id = topic.tenant_id
		JOIN tenants t ON t.id = pc.tenant_id
		WHERE topic.tenant_id = $1 AND topic.id = $3 AND pc.id = $4 AND pc.provider = 'apns'
		  AND pc.credential_version = $6 AND pc.enabled AND NOT pc.authorization_failed AND t.disabled_at IS NULL
		FOR KEY SHARE OF topic
		ON CONFLICT (tenant_id, activity_id) DO NOTHING
		RETURNING `+tenantLAChannelColumns,
		tenantID, ch.ActivityID, ch.TopicID, ch.ProviderConfigID, provisioningID, credentialVersion,
	), ch.ActivityID)
	if err == nil {
		if err := tx.Commit(); err != nil {
			return TenantLAChannel{}, false, err
		}
		return reserved, true, nil
	}
	if !errors.Is(err, Errors.NotFound) {
		return TenantLAChannel{}, false, err
	}
	if err := tx.Rollback(); err != nil {
		return TenantLAChannel{}, false, err
	}
	existing, err := s.MatchTenantLAChannel(ctx, tenantID, ch)
	if !errors.Is(err, Errors.NotFound) {
		return existing, false, err
	}
	if err := s.CheckTenantLAChannelTarget(ctx, tenantID, ch); err != nil {
		return TenantLAChannel{}, false, err
	}
	return TenantLAChannel{}, false, ErrProviderRouteUnavailable
}

func (s *PostgresStore) RecordTenantLAChannel(ctx context.Context, tenantID uuid.UUID, ch TenantLAChannel, channelID string, state TenantLAChannelState) (TenantLAChannel, error) {
	return scanTenantLAChannel(s.db.QueryRowContext(ctx, `
		UPDATE live_activity_channels SET state = $5, channel_id = NULLIF($4, '')
		WHERE tenant_id = $1 AND activity_id = $2 AND provisioning_id = $3
		  AND (state = 'provisioning' OR (state = $5 AND channel_id IS NOT DISTINCT FROM NULLIF($4, '')))
		RETURNING `+tenantLAChannelColumns, tenantID, ch.ActivityID, ch.ProvisioningID, channelID, state,
	), ch.ActivityID)
}

func (s *PostgresStore) ReleaseTenantLAChannel(ctx context.Context, tenantID uuid.UUID, ch TenantLAChannel) error {
	_, err := s.removeTenantLAChannel(ctx, tenantID, ch, TenantLAChannelProvisioning, 0)
	return err
}

func (s *PostgresStore) AdmitTenantLAChannelOperation(ctx context.Context, tenantID uuid.UUID, ch TenantLAChannel, version int64) error {
	var admitted bool
	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM live_activity_channels ch
			JOIN provider_configs pc ON pc.tenant_id = ch.tenant_id AND pc.id = ch.provider_config_id
			JOIN tenants t ON t.id = pc.tenant_id
			WHERE ch.tenant_id = $1 AND ch.activity_id = $2 AND ch.provisioning_id = $3
			  AND ch.state = $5 AND ch.channel_id IS NOT DISTINCT FROM NULLIF($6, '')
			  AND pc.credential_version = $4 AND pc.enabled
			  AND NOT pc.authorization_failed AND t.disabled_at IS NULL
			  AND NOT EXISTS (
				SELECT 1 FROM live_activity_jobs j
				WHERE j.tenant_id = ch.tenant_id AND j.activity_id = ch.activity_id
			  )
		)`, tenantID, ch.ActivityID, ch.ProvisioningID, version, ch.State, ch.ChannelID).Scan(&admitted)
	if err == nil && !admitted {
		return ErrProviderRouteUnavailable
	}
	return err
}

func (s *PostgresStore) BeginTenantLAChannelDeletion(ctx context.Context, tenantID uuid.UUID, ch TenantLAChannel, version int64) (TenantLAChannel, error) {
	deleting, err := scanTenantLAChannel(s.db.QueryRowContext(ctx, `
		UPDATE live_activity_channels ch
		SET state = 'deleting', deletion_attempt = deletion_attempt + 1
		WHERE ch.tenant_id = $1 AND ch.activity_id = $2 AND ch.provisioning_id = $3 AND ch.channel_id = $4
		  AND ch.state = $5 AND ch.state IN ('active', 'ambiguous', 'deleting') AND ch.deletion_attempt = $6
		  AND EXISTS (
			SELECT 1 FROM provider_configs pc JOIN tenants t ON t.id = pc.tenant_id
			WHERE pc.tenant_id = ch.tenant_id AND pc.id = ch.provider_config_id AND pc.credential_version = $7
			  AND pc.enabled AND NOT pc.authorization_failed AND t.disabled_at IS NULL
		  )
		RETURNING `+tenantLAChannelColumns, tenantID, ch.ActivityID, ch.ProvisioningID, ch.ChannelID, ch.State, ch.DeletionAttempt, version,
	), ch.ActivityID)
	if !errors.Is(err, Errors.NotFound) {
		return deleting, err
	}
	current, err := s.GetTenantLAChannel(ctx, tenantID, ch.ActivityID)
	if err != nil {
		return TenantLAChannel{}, err
	}
	if current != ch {
		return TenantLAChannel{}, Errors.Conflict
	}
	return TenantLAChannel{}, ErrProviderRouteUnavailable
}

func (s *PostgresStore) RestoreTenantLAChannel(ctx context.Context, tenantID uuid.UUID, ch TenantLAChannel) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE live_activity_channels SET state = 'active'
		WHERE tenant_id = $1 AND activity_id = $2 AND provisioning_id = $3 AND channel_id = $4
		  AND state = 'deleting' AND deletion_attempt = $5`,
		tenantID, ch.ActivityID, ch.ProvisioningID, ch.ChannelID, ch.DeletionAttempt,
	)
	return err
}

func (s *PostgresStore) RemoveTenantLAChannel(ctx context.Context, tenantID uuid.UUID, ch TenantLAChannel) error {
	_, err := s.removeTenantLAChannel(ctx, tenantID, ch, TenantLAChannelDeleting, 0)
	return err
}

func (s *PostgresStore) RetireUnresolvedTenantLAChannel(ctx context.Context, tenantID uuid.UUID, ch TenantLAChannel, provisioningGrace time.Duration) error {
	if ch.ChannelID != "" || (ch.State != TenantLAChannelAmbiguous && ch.State != TenantLAChannelProvisioning) {
		return Errors.Conflict
	}
	if ch.State == TenantLAChannelAmbiguous {
		provisioningGrace = 0
	}
	result, err := s.removeTenantLAChannel(ctx, tenantID, ch, ch.State, provisioningGrace)
	if err != nil {
		return err
	}
	removed, err := result.RowsAffected()
	if err == nil && removed == 0 {
		return Errors.Conflict
	}
	return err
}

func (s *PostgresStore) removeTenantLAChannel(ctx context.Context, tenantID uuid.UUID, ch TenantLAChannel, state TenantLAChannelState, minAge time.Duration) (sql.Result, error) {
	return s.db.ExecContext(ctx, `
		DELETE FROM live_activity_channels
		WHERE tenant_id = $1 AND activity_id = $2 AND provisioning_id = $3 AND state = $4
		  AND channel_id IS NOT DISTINCT FROM NULLIF($5, '')
		  AND ($6::bigint = 0 OR created_at <= clock_timestamp() - $6::bigint * interval '1 microsecond')
	`, tenantID, ch.ActivityID, ch.ProvisioningID, state, ch.ChannelID, minAge.Microseconds())
}
