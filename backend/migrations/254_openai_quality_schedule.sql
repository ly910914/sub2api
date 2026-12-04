ALTER TABLE accounts
    ADD COLUMN openai_quality_started_at timestamptz,
    ADD COLUMN openai_quality_paused boolean NOT NULL DEFAULT false;

-- Only explicitly opted-in accounts are scanned by the background workers.
CREATE INDEX idx_accounts_openai_quality_schedule ON accounts (openai_quality_started_at NULLS FIRST, id)
    WHERE deleted_at IS NULL AND platform='openai' AND parent_account_id IS NULL
      AND status='active' AND openai_quality_paused AND extra->'openai_quality_enabled' = 'true'::jsonb;

-- Expose server-owned scheduling state in the account DTO's extra map. A stale
-- account edit or import must never grant permission to resume a manual pause.
CREATE FUNCTION sync_openai_quality_schedule() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND (
        NEW.platform IS DISTINCT FROM OLD.platform OR NEW.type IS DISTINCT FROM OLD.type
        OR NEW.credentials IS DISTINCT FROM OLD.credentials OR NEW.proxy_id IS DISTINCT FROM OLD.proxy_id
        OR NEW.parent_account_id IS DISTINCT FROM OLD.parent_account_id
    ) THEN
        NEW.openai_quality_paused := false;
        NEW.openai_quality_started_at := NULL;
    END IF;
    IF TG_OP = 'UPDATE' AND NEW.extra->'openai_quality_enabled' IS DISTINCT FROM OLD.extra->'openai_quality_enabled' THEN
        NEW.openai_quality_started_at := NULL;
    END IF;
    IF NEW.schedulable OR NEW.status <> 'active' THEN
        NEW.openai_quality_paused := false;
    END IF;
    IF NEW.openai_quality_paused THEN
        NEW.extra := COALESCE(NEW.extra,'{}'::jsonb) || '{"openai_quality_paused":true}'::jsonb;
    ELSIF NEW.extra ? 'openai_quality_paused' THEN
        NEW.extra := NEW.extra - 'openai_quality_paused';
    END IF;
    IF NEW.openai_quality_started_at IS NOT NULL THEN
        NEW.extra := COALESCE(NEW.extra,'{}'::jsonb) || jsonb_build_object('openai_quality_started_at', NEW.openai_quality_started_at);
    ELSIF NEW.extra ? 'openai_quality_started_at' THEN
        NEW.extra := NEW.extra - 'openai_quality_started_at';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER openai_quality_schedule_guard
BEFORE INSERT OR UPDATE OF extra, credentials, proxy_id, platform, type, parent_account_id, status, schedulable,
    openai_quality_paused, openai_quality_started_at
ON accounts FOR EACH ROW EXECUTE FUNCTION sync_openai_quality_schedule();

-- Older versions wrote checked_at and updated_at in the same transaction when
-- a wrong answer paused an account. Do not infer ownership after a later edit.
UPDATE accounts SET openai_quality_paused=true
WHERE deleted_at IS NULL AND platform='openai' AND parent_account_id IS NULL
  AND status='active' AND NOT schedulable
  AND openai_quality_checked_at=updated_at AND extra #>> '{openai_quality_result,state}'='failed';
