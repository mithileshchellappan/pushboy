package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mithileshchellappan/pushboy/internal/model"
)

type PushTarget struct {
	Slot        int
	identity    string
	reservation uuid.UUID
	TenantPushAttempt
	Attempts   int
	RetryLimit int
}

type PushReservation struct {
	ID        uuid.UUID
	Targets   []PushTarget
	ExpiresAt *time.Time
	Done      bool
}

type pushRange struct {
	window, reservation                                      uuid.NullUUID
	owner                                                    int64
	reserved, settled                                        string
	user, generation, cursorUser, cursorDevice, lower, upper uuid.NullUUID
	topic, os, provider                                      sql.NullString
	scanned, stopped, last                                   bool
	expires                                                  *time.Time
}

func validPushWindow(ctx context.Context, tx *sql.Tx, b model.PushBatch) (bool, error) {
	var valid bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (
    SELECT FROM push_windows w JOIN push_batches b USING (tenant_id,job_id,ordinal)
    WHERE b.tenant_id=$1 AND b.job_id=$2 AND b.ordinal=$3 AND w.id=b.window_id AND w.signature=b.window_signature
        AND jsonb_array_length(w.slots)=bit_length(b.reserved) FOR SHARE OF w)`, b.Job.TenantID, b.Job.ID, b.Ordinal).Scan(&valid)
	return valid, err
}

const lockPushRange = `
 SELECT b.window_id,b.reservation_id,coalesce(b.reservation_generation,0),b.reserved::text,b.settled::text,
        j.user_uid,j.topic_generation,b.cursor_uid,b.cursor_device,b.lower_uid,b.upper_uid,
        j.tenant_topic_id,j.payload->>'os',j.payload->>'provider',b.scanned,b.last_window,j.expires_at,
        b.page_failures>=3 OR j.payload='null'::jsonb OR j.status='FAILED' OR coalesce(j.expires_at<=clock_timestamp(),false)
 FROM push_batches b JOIN publish_jobs j ON j.id=b.job_id AND j.tenant_id=b.tenant_id
 WHERE b.tenant_id=$1 AND b.job_id=$2 AND b.ordinal=$3 AND b.generation=$4 AND NOT b.complete
 AND j.completed_at IS NULL AND b.lease_until>clock_timestamp() FOR NO KEY UPDATE OF b`

const insertPushPage = `
    WITH routes AS MATERIALIZED (
        SELECT p.id, p.credential_version,
            p.enabled AND NOT p.authorization_failed AND a.disabled_at IS NULL
                AND p.credential_version>=coalesce(($11::jsonb->>p.id::text)::bigint,0) AS eligible
        FROM provider_configs p JOIN tenants a ON a.id = p.tenant_id
        WHERE p.tenant_id = $1 AND ($13::text IS NULL OR p.provider = $13)
            AND ($12::text IS DISTINCT FROM 'android' OR p.provider = 'fcm')
    ), members AS MATERIALIZED (
        SELECT $3::uuid AS uid, NULL::uuid AS membership WHERE $3 IS NOT NULL
        UNION ALL
        (SELECT m.user_uid, m.normal_membership_id
            FROM user_topic_subscriptions m
            WHERE $3 IS NULL AND m.tenant_id = $1 AND m.topic_id = $4 AND m.normal_subscribed_at IS NOT NULL
                AND m.user_uid >= COALESCE($6::uuid, $9::uuid)
                AND m.user_uid <= COALESCE($10::uuid, 'ffffffff-ffff-ffff-ffff-ffffffffffff')
                AND m.user_uid IS DISTINCT FROM $10
                AND (m.user_uid IS DISTINCT FROM $6 OR $7::uuid IS NOT NULL)
                AND EXISTS (SELECT 1 FROM topics WHERE tenant_id = $1 AND id = $4 AND push_generation IS NOT DISTINCT FROM $5::uuid)
            ORDER BY m.user_uid LIMIT 501)
    ), member_page AS MATERIALIZED (
        SELECT uid, membership FROM members ORDER BY uid LIMIT 500
    ), devices_scanned AS MATERIALIZED (
        SELECT m.uid, m.membership, d.id AS device_id, d.ownership_version, d.os
        FROM (SELECT uid, membership FROM member_page ORDER BY uid) m
        CROSS JOIN LATERAL (
            SELECT id, ownership_version, os FROM devices
            WHERE tenant_id = $1 AND user_uid = m.uid AND retired_at IS NULL
                AND id >= COALESCE(CASE WHEN m.uid = $6 THEN $7 END, '00000000-0000-0000-0000-000000000000')
                AND (m.uid IS DISTINCT FROM $6 OR id <> $7)
            ORDER BY id LIMIT greatest(128, $8) + 1
        ) d
        ORDER BY m.uid, d.id LIMIT greatest(128, $8) + 1
    ), candidates AS (
        SELECT d.uid, d.membership, d.device_id, d.ownership_version, t.*,
            count(*) FILTER (WHERE t.provider_config_id = ANY(ARRAY(SELECT id FROM routes WHERE eligible)))
                OVER (ORDER BY d.uid, d.device_id ROWS UNBOUNDED PRECEDING) AS ready
        FROM devices_scanned d
        LEFT JOIN LATERAL (
            SELECT registration_id, registration_version, provider_config_id, token_fingerprint
            FROM tokens
            WHERE tenant_id = $1 AND device_id = d.device_id AND superseded_at IS NULL AND NOT is_deleted
                AND ($12 IS NULL OR lower(d.os) = $12)
            LIMIT 1
        ) t ON true
    ), page AS MATERIALIZED (
        SELECT * FROM candidates WHERE ready <= $8 ORDER BY uid, device_id LIMIT greatest(128, $8)
    ), candidates_with_keys AS MATERIALIZED (
        SELECT d.*, p.credential_version, p.eligible,
            uuid_send(d.device_id) AS device_key,
            uuid_send(p.id) || d.token_fingerprint AS endpoint_key
        FROM page d JOIN routes p ON p.id=d.provider_config_id
    ), wanted AS MATERIALIZED (
        SELECT unnest(ARRAY[device_key,endpoint_key]) AS key FROM candidates_with_keys
    ), possible AS MATERIALIZED (
        SELECT keys FROM push_windows
        WHERE (SELECT bool_or(key IN (SELECT key FROM wanted)) FROM unnest(keys) k(key)
                WHERE tenant_id=$1 AND job_id=$2)
            AND push_window_keys(job_id,keys) && ARRAY(SELECT uuid_send($2::text::uuid)||key FROM wanted)
    ), seen AS MATERIALIZED (
        SELECT key FROM possible CROSS JOIN LATERAL unnest(keys) k(key)
        WHERE key IN (SELECT key FROM wanted)
    ), selected AS MATERIALIZED (
        SELECT * FROM candidates_with_keys WHERE device_key NOT IN (SELECT key FROM seen)
            AND endpoint_key NOT IN (SELECT key FROM seen)
    ), boundary AS (
        SELECT (SELECT count(*) FROM page)<(SELECT count(*) FROM devices_scanned) more_devices,
               (SELECT count(*) FROM members)>500 more_members
    ), saved AS (
        INSERT INTO push_windows(job_id,tenant_id,ordinal,id,slots,keys)
        SELECT $2,$1,$14,$15,
            jsonb_agg(jsonb_build_object('id',gen_random_uuid(),'uid',uid,'membership',membership,'device_id',device_id,
                'ownership_version',ownership_version,'registration_id',registration_id,
                'registration_version',registration_version,'provider_config_id',provider_config_id,
                'credential_version',credential_version,'attempts',0,'retry_limit',$16::int)
                ORDER BY uid,device_id) FILTER (WHERE eligible),
            array_agg(device_key)||array_agg(endpoint_key)
        FROM selected HAVING count(*)>0
        RETURNING jsonb_array_length(slots) AS n
    )
    SELECT coalesce((SELECT n FROM saved),0), (SELECT count(*) FROM selected),
        CASE WHEN more_devices THEN (SELECT uid FROM page ORDER BY uid DESC,device_id DESC LIMIT 1)
            ELSE (SELECT uid FROM member_page ORDER BY uid DESC LIMIT 1) END,
        CASE WHEN more_devices THEN (SELECT device_id FROM page ORDER BY uid DESC,device_id DESC LIMIT 1) END,
        NOT more_devices AND NOT more_members
    FROM boundary`

func (s *PostgresStore) ReserveTenantPush(ctx context.Context, b model.PushBatch, id uuid.UUID, limit, group int) (PushReservation, error) {
	if b.Generation < 1 || id == uuid.Nil || limit < 1 || group < 1 {
		return PushReservation{}, ErrInvalidTenantResource
	}
	if err := s.scanSlots.acquire(ctx); err != nil {
		return PushReservation{}, err
	}
	defer s.scanSlots.release()
	if err := s.pushSlots.acquire(ctx); err != nil {
		return PushReservation{}, err
	}
	defer s.pushSlots.release()
	lock, err := s.pushRange.prepare(ctx, s.db, lockPushRange)
	if err != nil {
		return PushReservation{}, err
	}
	targets, err := s.pushTargets.prepare(ctx, s.db, readPushTargets)
	if err != nil {
		return PushReservation{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PushReservation{}, err
	}
	defer tx.Rollback()
	var r pushRange
	tenant, job := b.Job.TenantID, b.Job.ID
	err = tx.StmtContext(ctx, lock).QueryRowContext(ctx, tenant, job, b.Ordinal, b.Generation).Scan(
		&r.window, &r.reservation, &r.owner, &r.reserved, &r.settled, &r.user, &r.generation, &r.cursorUser, &r.cursorDevice,
		&r.lower, &r.upper, &r.topic, &r.os, &r.provider, &r.scanned, &r.last, &r.expires, &r.stopped)
	if errors.Is(err, sql.ErrNoRows) {
		return PushReservation{Done: true}, nil
	}
	if err != nil {
		return PushReservation{}, fmt.Errorf("lock push range: %w", err)
	}
	result := PushReservation{ID: id, ExpiresAt: r.expires}
	if !r.window.Valid && r.reservation.UUID == id {
		return result, nil
	}
	if r.window.Valid {
		valid, err := validPushWindow(ctx, tx, b)
		if err != nil {
			return PushReservation{}, err
		}
		if !valid {
			return PushReservation{Done: true}, stopPushRange(ctx, tx, b, false)
		}
	}
	if r.reserved != r.settled {
		if r.owner != b.Generation {
			var unknown []PushResult
			for i := range r.reserved {
				if r.reserved[i] != r.settled[i] {
					unknown = append(unknown, PushResult{Slot: i, Status: model.DeliveryStatusUnknown, Reason: model.TenantPushReasonDeliveryUnknown})
				}
			}
			return PushReservation{}, settlePushGroup(ctx, tx, b, r.window.UUID, r.reserved, r.settled, unknown)
		}
		if r.reservation.UUID != id {
			return PushReservation{Done: true}, nil
		}
	} else {
		if r.stopped {
			return PushReservation{Done: true}, stopPushRange(ctx, tx, b, r.scanned || r.last)
		}
		if !r.window.Valid {
			var n, total int
			var nextUser, nextDevice uuid.NullUUID
			if r.scanned {
				err = tx.QueryRowContext(ctx, `
                    INSERT INTO push_windows(job_id,tenant_id,ordinal,id,slots,keys)
                    SELECT $2,$1,$3,$4,jsonb_agg(target ORDER BY retry_at,id),'{}'
                    FROM (SELECT id,target,retry_at FROM push_exceptions WHERE tenant_id=$1 AND job_id=$2 AND ordinal=$3
                        AND retry_at<=statement_timestamp() ORDER BY retry_at,id LIMIT $5) due
                    HAVING count(*)>0 RETURNING jsonb_array_length(slots)`, tenant, job, b.Ordinal, id, min(500, group)).Scan(&n)
				if errors.Is(err, sql.ErrNoRows) {
					return PushReservation{Done: true}, finishPushRange(ctx, tx, b)
				}
				if err != nil {
					return PushReservation{}, err
				}
			} else {
				var active bool
				if err := tx.QueryRowContext(ctx, `
                    SELECT completed_at IS NULL AND payload<>'null'::jsonb AND status<>'FAILED'
                        AND (expires_at IS NULL OR expires_at>clock_timestamp())
                    FROM publish_jobs WHERE tenant_id=$1 AND id=$2 FOR NO KEY UPDATE`, tenant, job).Scan(&active); err != nil {
					return PushReservation{}, err
				}
				if !active {
					return PushReservation{Done: true}, stopPushRange(ctx, tx, b, false)
				}
				routes, err := json.Marshal(b.RouteVersions)
				if err != nil {
					return PushReservation{}, err
				}
				err = tx.QueryRowContext(ctx, insertPushPage, tenant, job, r.user, r.topic, r.generation, r.cursorUser, r.cursorDevice,
					min(500, limit), r.lower, r.upper, routes,
					r.os, r.provider, b.Ordinal, id, b.RetryLimit).Scan(&n, &total, &nextUser, &nextDevice, &r.last)
				if err != nil {
					return PushReservation{}, fmt.Errorf("select push window: %w", err)
				}
			}
			_, err = tx.ExecContext(ctx, `
                UPDATE push_batches SET window_id=CASE WHEN $5>0 THEN $4::uuid END, next_uid=$7, next_device=$8,
                    window_signature=(SELECT signature FROM push_windows WHERE tenant_id=$1 AND job_id=$2 AND ordinal=$3 AND id=$4),
                    last_window=$9, scanned=scanned OR ($5=0 AND $9),
                    reservation_id=$4,reservation_generation=NULL,
                    cursor_uid=CASE WHEN $5=0 THEN $7 ELSE cursor_uid END,
                    cursor_device=CASE WHEN $5=0 THEN $8 ELSE cursor_device END,
                    page_failures=0,total_count=total_count+$6,
                    skipped_count=skipped_count+CASE WHEN scanned THEN 0 ELSE $6-$5 END,
                    reserved=repeat('0',$5)::varbit,settled=repeat('0',$5)::varbit
                WHERE tenant_id=$1 AND job_id=$2 AND ordinal=$3`, tenant, job, b.Ordinal, id, n, total, nextUser, nextDevice, r.last)
			if err != nil {
				return PushReservation{}, err
			}
			if n == 0 {
				return result, tx.Commit()
			}
			r.reserved = strings.Repeat("0", n)
		}
		first := strings.IndexByte(r.reserved, '0')
		if first < 0 {
			return PushReservation{Done: true}, stopPushRange(ctx, tx, b, false)
		}
		count := min(group, len(r.reserved)-first)
		var owned bool
		err = tx.QueryRowContext(ctx, `
            UPDATE push_batches SET reserved=overlay(reserved placing repeat('1',$4)::varbit from $5),
                reservation_id=$6,reservation_generation=$7
            WHERE tenant_id=$1 AND job_id=$2 AND ordinal=$3
            RETURNING lease_until>clock_timestamp()`, tenant, job, b.Ordinal, count, first+1, id, b.Generation).Scan(&owned)
		if err != nil {
			return PushReservation{}, err
		}
		if !owned {
			return PushReservation{Done: true}, nil
		}
	}
	rows, err := tx.StmtContext(ctx, targets).QueryContext(ctx, tenant, job, b.Ordinal, id)
	if err != nil {
		return PushReservation{}, fmt.Errorf("load reserved targets: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		t := PushTarget{reservation: id}
		t.ProviderRef.TenantID = tenant
		if err := rows.Scan(&t.Slot, &t.identity, &t.ProviderRef.RouteID, &t.CredentialVersion, &t.Attempts, &t.RetryLimit, &t.Token, &t.Platform); err != nil {
			return PushReservation{}, err
		}
		result.Targets = append(result.Targets, t)
	}
	if err := rows.Err(); err != nil {
		return PushReservation{}, err
	}
	if len(result.Targets) == 0 {
		return PushReservation{}, errors.New("empty push reservation")
	}
	if err := tx.Commit(); err != nil {
		return PushReservation{}, err
	}
	return result, nil
}

const readPushTargets = `
    SELECT i,v::text,(v->>'provider_config_id')::uuid,(v->>'credential_version')::bigint,
           (v->>'attempts')::int,(v->>'retry_limit')::int,coalesce(t.token,''),coalesce(t.platform,'')
    FROM push_batches b JOIN push_windows w USING (job_id,tenant_id,ordinal)
    CROSS JOIN LATERAL jsonb_array_elements(w.slots) WITH ORDINALITY slot(v,ord)
    CROSS JOIN LATERAL (SELECT (ord-1)::int i) idx
    LEFT JOIN tokens t ON t.tenant_id=b.tenant_id AND t.device_id=(v->>'device_id')::uuid
        AND t.registration_id=(v->>'registration_id')::uuid AND t.provider_config_id=(v->>'provider_config_id')::uuid
        AND (v->>'registration_version')::bigint BETWEEN coalesce(t.registration_activation_version,t.registration_version) AND t.registration_version
        AND t.superseded_at IS NULL AND NOT t.is_deleted
    WHERE b.tenant_id=$1 AND b.job_id=$2 AND b.ordinal=$3 AND b.reservation_id=$4 AND b.window_id=w.id
        AND get_bit(b.reserved,i)=1 AND get_bit(b.settled,i)=0 ORDER BY i`

const tenantPushAdmissionSelect = `
    WITH recipient AS MATERIALIZED (
        SELECT $7::jsonb AS v,b.tenant_id,b.lease_until
        FROM push_batches b JOIN push_windows w USING (job_id,tenant_id,ordinal)
        WHERE b.tenant_id=$1 AND b.job_id=$2 AND b.ordinal=$3 AND b.generation=$4 AND b.reservation_generation=$4
            AND b.reservation_id=$5 AND b.window_id=w.id AND w.signature=b.window_signature AND NOT b.complete
            AND CASE WHEN $6 BETWEEN 0 AND bit_length(b.reserved)-1 THEN get_bit(b.reserved,$6)=1 AND get_bit(b.settled,$6)=0 ELSE false END
        FOR SHARE OF b
    ), installation AS MATERIALIZED (
        SELECT r.*,d.os FROM recipient r
        JOIN users u ON u.tenant_id=r.tenant_id AND u.uid=(v->>'uid')::uuid AND u.deleted_at IS NULL
        JOIN devices d ON d.tenant_id=r.tenant_id AND d.id=(v->>'device_id')::uuid AND d.user_uid=u.uid
            AND d.ownership_version=(v->>'ownership_version')::bigint AND d.retired_at IS NULL
        FOR SHARE OF u,d
    ), registration AS MATERIALIZED (
        SELECT i.*,t.token,t.platform,t.registration_version FROM installation i
        JOIN tokens t ON t.tenant_id=$1 AND t.device_id=(v->>'device_id')::uuid
            AND t.registration_id=(v->>'registration_id')::uuid AND t.provider_config_id=(v->>'provider_config_id')::uuid
            AND (v->>'registration_version')::bigint BETWEEN coalesce(t.registration_activation_version,t.registration_version) AND t.registration_version
            AND t.superseded_at IS NULL AND NOT t.is_deleted
        FOR SHARE OF t
    ), admitted AS MATERIALIZED (
        SELECT t.token,t.platform,p.id,p.credential_version,t.registration_version,t.lease_until,j.expires_at
        FROM registration t JOIN provider_configs p ON p.tenant_id=$1 AND p.id=(v->>'provider_config_id')::uuid
            AND p.provider=t.platform AND p.credential_version=(v->>'credential_version')::bigint AND p.enabled AND NOT p.authorization_failed
        JOIN tenants a ON a.id=p.tenant_id AND a.disabled_at IS NULL
        JOIN publish_jobs j ON j.tenant_id=t.tenant_id AND j.id=$2
        WHERE j.completed_at IS NULL AND j.payload<>'null'::jsonb AND j.status IN ('QUEUED','IN_PROGRESS','DISPATCHED')
            AND (j.payload->>'os' IS NULL OR lower(t.os)=j.payload->>'os')
            AND (j.tenant_topic_id IS NULL OR EXISTS (SELECT FROM user_topic_subscriptions m
                WHERE m.tenant_id=t.tenant_id AND m.topic_id=j.tenant_topic_id AND m.user_uid=(v->>'uid')::uuid
                    AND m.normal_membership_id=(v->>'membership')::uuid AND m.normal_subscribed_at IS NOT NULL FOR SHARE OF m))
        FOR SHARE OF p,a,j
    )
    SELECT token,platform,id,credential_version,registration_version,coalesce(expires_at<=clock_timestamp(),false)
    FROM admitted WHERE lease_until>clock_timestamp()`

func (s *PostgresStore) CheckTenantPushRecipient(ctx context.Context, b model.PushBatch, target PushTarget) (TenantPushAttempt, error) {
	if err := s.pushSlots.acquire(ctx); err != nil {
		return TenantPushAttempt{}, err
	}
	defer s.pushSlots.release()
	stmt, err := s.pushAdmission.prepare(ctx, s.db, tenantPushAdmissionSelect)
	if err != nil {
		return TenantPushAttempt{}, err
	}
	var a TenantPushAttempt
	var expired bool
	a.ProviderRef.TenantID = b.Job.TenantID
	err = stmt.QueryRowContext(ctx, b.Job.TenantID, b.Job.ID, b.Ordinal, b.Generation, target.reservation, target.Slot, target.identity).
		Scan(&a.Token, &a.Platform, &a.ProviderRef.RouteID, &a.CredentialVersion, &a.RegistrationVersion, &expired)
	if errors.Is(err, sql.ErrNoRows) {
		return TenantPushAttempt{}, ErrTenantPushRecipientStale
	}
	if err != nil {
		return TenantPushAttempt{}, err
	}
	if expired {
		return TenantPushAttempt{}, ErrTenantPushExpired
	}
	return a, nil
}
