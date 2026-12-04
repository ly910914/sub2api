ALTER TABLE accounts
    ADD COLUMN openai_quality_lease_until TIMESTAMPTZ,
    ADD COLUMN openai_quality_changed_at TIMESTAMPTZ,
    ADD COLUMN openai_quality_checked_at TIMESTAMPTZ;

-- A probe may finish after an operator changed the credential, switch or schedule.
-- Clear its lease on those edits. Only the probe writer advances checked_at, so
-- an account import or an edit with an old copy of extra cannot replace its result.
CREATE FUNCTION guard_openai_account_quality() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.extra ? 'openai_quality_enabled' AND jsonb_typeof(NEW.extra->'openai_quality_enabled') <> 'boolean' THEN
        RAISE EXCEPTION 'Quality check switch must be a boolean' USING ERRCODE = '23514';
    END IF;
    IF NEW.extra ? 'openai_quality_interval_minutes' AND
       (jsonb_typeof(NEW.extra->'openai_quality_interval_minutes') <> 'number' OR
        NOT (NEW.extra->>'openai_quality_interval_minutes' ~ '^[1-9][0-9]{0,3}$') OR
        (NEW.extra->'openai_quality_interval_minutes') > '1440'::jsonb) THEN
        RAISE EXCEPTION 'Quality check interval must be an integer between 1 and 1440 minutes' USING ERRCODE = '23514';
    END IF;
    IF TG_OP = 'INSERT' THEN
        NEW.extra := NEW.extra - 'openai_quality_result';
        RETURN NEW;
    END IF;
    -- Reject notifications queued before a rebind or an operator's change,
    -- including toggling a setting away and back during the same probe.
    IF NEW.credentials IS DISTINCT FROM OLD.credentials
       OR NEW.proxy_id IS DISTINCT FROM OLD.proxy_id
       OR NEW.platform IS DISTINCT FROM OLD.platform OR NEW.type IS DISTINCT FROM OLD.type
       OR NEW.parent_account_id IS DISTINCT FROM OLD.parent_account_id THEN
        NEW.openai_quality_checked_at := NULL;
        NEW.openai_quality_changed_at := clock_timestamp();
        NEW.openai_quality_lease_until := NULL;
        NEW.extra := NEW.extra - 'openai_quality_result';
        RETURN NEW;
    END IF;
    IF NEW.schedulable IS DISTINCT FROM OLD.schedulable OR NEW.status IS DISTINCT FROM OLD.status
       OR NEW.extra->'openai_quality_enabled' IS DISTINCT FROM OLD.extra->'openai_quality_enabled'
       OR NEW.extra->'openai_quality_interval_minutes' IS DISTINCT FROM OLD.extra->'openai_quality_interval_minutes' THEN
        NEW.openai_quality_changed_at := clock_timestamp();
        NEW.openai_quality_lease_until := NULL;
    END IF;
    IF NEW.openai_quality_checked_at IS NOT DISTINCT FROM OLD.openai_quality_checked_at
       AND NEW.extra->'openai_quality_result' IS DISTINCT FROM OLD.extra->'openai_quality_result' THEN
        NEW.extra := COALESCE(NEW.extra, '{}'::jsonb) - 'openai_quality_result';
        IF OLD.extra ? 'openai_quality_result' THEN
            NEW.extra := NEW.extra || jsonb_build_object('openai_quality_result', OLD.extra->'openai_quality_result');
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER openai_account_quality_guard
BEFORE INSERT OR UPDATE OF credentials, proxy_id, platform, type, parent_account_id, schedulable, status, extra
ON accounts FOR EACH ROW EXECUTE FUNCTION guard_openai_account_quality();
