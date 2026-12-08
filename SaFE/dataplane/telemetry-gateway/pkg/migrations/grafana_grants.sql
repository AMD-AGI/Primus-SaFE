-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- See LICENSE for license information.
--
-- Read access for the Grafana data source role robust-grafana, renewed at every start so tables added
-- later are covered. Grafana may serve dashboards anonymously, so the role must not write, run
-- server-side programs or read credentials: it is not a superuser, its sessions default to read-only and
-- it reads every table but the ones revoked below. A new table holding credentials or password hashes has
-- to be added to that list. Nothing happens while the role does not exist.
DO $$
DECLARE
    secret TEXT;
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'robust-grafana') THEN
        RAISE NOTICE 'role robust-grafana not found, skipping Grafana grants';
        RETURN;
    END IF;
    -- Role attributes and session defaults need a superuser; the table grants below only need the
    -- tables' owner.
    IF (SELECT rolsuper FROM pg_roles WHERE rolname = current_user) THEN
        ALTER ROLE "robust-grafana" NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
        ALTER ROLE "robust-grafana" SET default_transaction_read_only = on;
        ALTER ROLE "robust-grafana" SET statement_timeout = '60s';
    ELSE
        RAISE NOTICE 'not a superuser: the attributes and session defaults of robust-grafana are left as they are';
    END IF;
    REVOKE ALL ON ALL TABLES IN SCHEMA public FROM "robust-grafana";
    GRANT USAGE ON SCHEMA public TO "robust-grafana";
    GRANT SELECT ON ALL TABLES IN SCHEMA public TO "robust-grafana";
    FOREACH secret IN ARRAY ARRAY['infra_token', 'ssh_credential', 'app_user'] LOOP
        IF to_regclass(secret) IS NOT NULL THEN
            EXECUTE format('REVOKE SELECT ON TABLE %I FROM "robust-grafana"', secret);
        END IF;
    END LOOP;
END
$$;
