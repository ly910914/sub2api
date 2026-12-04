package repository

import (
	"context"
	"encoding/json"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// A zero ID claims only quality-paused accounts due for a one-minute recovery.
// Business requests name the selected account and honor its configured interval.
// Manual checks share the same lease but can bypass either interval.
func (r *accountRepository) ClaimOpenAIQuality(ctx context.Context, id int64, requestedAt time.Time, manual bool) (*service.OpenAIQualityLease, error) {
	// Use the paused-only index for background polls and the primary key for
	// request-triggered checks, including when PostgreSQL uses a generic plan.
	target := "id=$1"
	if id == 0 {
		target = "openai_quality_paused AND $1::bigint=0"
	}
	rows, err := r.sql.QueryContext(ctx, `
		WITH candidate AS (
			SELECT id FROM accounts
			WHERE deleted_at IS NULL AND platform='openai' AND type IN ('oauth','setup-token','apikey')
			  AND parent_account_id IS NULL AND status='active' AND (schedulable OR openai_quality_paused)
			  AND extra->'openai_quality_enabled' = 'true'::jsonb
			  AND extra->'prism_enabled' IS DISTINCT FROM 'true'::jsonb
			  AND (openai_quality_lease_until IS NULL OR openai_quality_lease_until <= now())
			  AND (NOT auto_pause_on_expired OR expires_at IS NULL OR expires_at > now())
			  AND (rate_limit_reset_at IS NULL OR rate_limit_reset_at <= now())
			  AND (overload_until IS NULL OR overload_until <= now())
			  AND (temp_unschedulable_until IS NULL OR temp_unschedulable_until <= now())
			  AND `+target+`
			  AND ($1 = 0 OR openai_quality_changed_at IS NULL OR openai_quality_changed_at <= $2)
			  AND ($3 OR openai_quality_started_at IS NULL OR openai_quality_started_at <= $2::timestamptz
			      - CASE WHEN openai_quality_paused THEN interval '1 minute' ELSE
			        make_interval(mins => COALESCE((extra->>'openai_quality_interval_minutes')::integer, 1)) END)
			ORDER BY openai_quality_started_at NULLS FIRST, id
			LIMIT 1 FOR UPDATE SKIP LOCKED
		)
		UPDATE accounts a SET openai_quality_started_at=now(), openai_quality_lease_until=now()+interval '3 minutes', updated_at=now()
		FROM candidate WHERE a.id=candidate.id
		RETURNING a.id, a.openai_quality_started_at, a.openai_quality_lease_until, a.openai_quality_paused`, id, requestedAt, manual)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	var lease service.OpenAIQualityLease
	if err := rows.Scan(&lease.ID, &lease.StartedAt, &lease.Until, &lease.Paused); err != nil {
		return nil, err
	}
	return &lease, nil
}

func (r *accountRepository) ReleaseOpenAIQuality(ctx context.Context, id int64, lease time.Time) error {
	_, err := r.sql.ExecContext(ctx, `UPDATE accounts SET openai_quality_lease_until=NULL
		WHERE id=$1 AND openai_quality_lease_until=$2`, id, lease)
	return err
}

func (r *accountRepository) FinishOpenAIQuality(ctx context.Context, lease *service.OpenAIQualityLease, result *service.OpenAIQualityResult) (bool, error) {
	id := lease.ID
	payload, err := json.Marshal(result)
	if err != nil {
		return false, err
	}
	tx, err := r.client.Tx(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	client := tx.Client()
	// Keep only the compact last conclusive verdict. Older records can predate
	// last_valid, so recover their answer before replacing them with an error.
	rows, err := client.QueryContext(ctx, `
		UPDATE accounts SET openai_quality_lease_until=NULL, openai_quality_checked_at=now(), updated_at=now(),
		    extra=COALESCE(extra,'{}'::jsonb) || jsonb_build_object('openai_quality_result',
		        $4::jsonb || jsonb_build_object('checked_at',now(), 'last_valid', CASE
		            WHEN $3 IN ('passed','failed') THEN
		                jsonb_build_object('state',$3::text,'answer',$4::jsonb->>'answer','checked_at',now())
		            WHEN extra->'openai_quality_result'->>'state' IN ('passed','failed') THEN
		                jsonb_build_object('state',extra->'openai_quality_result'->>'state',
		                    'answer',extra->'openai_quality_result'->>'answer','checked_at',openai_quality_checked_at)
		            ELSE extra->'openai_quality_result'->'last_valid' END)),
		    schedulable=CASE $3 WHEN 'failed' THEN false WHEN 'passed' THEN true ELSE schedulable END,
		    openai_quality_paused=CASE $3 WHEN 'failed' THEN true WHEN 'passed' THEN false ELSE openai_quality_paused END
		WHERE id=$1 AND deleted_at IS NULL AND (schedulable OR openai_quality_paused) AND status='active'
		  AND openai_quality_lease_until=$2 AND openai_quality_lease_until > now()
		  AND extra->'openai_quality_enabled' = 'true'::jsonb
		  AND extra->'prism_enabled' IS DISTINCT FROM 'true'::jsonb
		RETURNING openai_quality_checked_at, extra->'openai_quality_result'->'last_valid'`, id, lease.Until, result.State, string(payload))
	if err != nil {
		return false, err
	}
	defer rows.Close()
	if !rows.Next() {
		return false, rows.Err()
	}
	var lastValid []byte
	if err := rows.Scan(&result.CheckedAt, &lastValid); err != nil {
		return false, err
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	if err := json.Unmarshal(lastValid, &result.LastValid); err != nil {
		return false, err
	}
	schedulingChanged := (result.State == "failed" && !lease.Paused) || (result.State == "passed" && lease.Paused)
	if schedulingChanged {
		if err := enqueueSchedulerOutbox(ctx, client, service.SchedulerOutboxEventAccountChanged, &id, nil, nil); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	if schedulingChanged {
		r.syncSchedulerAccountSnapshot(ctx, id)
	}
	return true, nil
}
