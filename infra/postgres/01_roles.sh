#!/bin/sh
# ---------------------------------------------------------------------------
# Creates the least-privilege roles the app connects with.
# Runs once, on first initialisation of an empty data directory.
# The DB *owner* role (POSTGRES_USER) runs migrations; the app role never DDLs.
# ---------------------------------------------------------------------------
set -eu

APP_PW="${APP_DB_PASSWORD:-dev_app_pw}"
RO_PW="${RO_DB_PASSWORD:-dev_ro_pw}"
DB="${POSTGRES_DB:-tenderradar}"

psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname "$DB" <<-EOSQL
    -- Application role: read/write on data, no DDL, no superuser
    DO \$\$
    BEGIN
        IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'tenderradar_app') THEN
            CREATE ROLE tenderradar_app LOGIN PASSWORD '${APP_PW}';
        END IF;
        IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'tenderradar_readonly') THEN
            CREATE ROLE tenderradar_readonly LOGIN PASSWORD '${RO_PW}';
        END IF;
    END
    \$\$;

    ALTER ROLE tenderradar_app      SET statement_timeout = '30s';
    ALTER ROLE tenderradar_app      SET idle_in_transaction_session_timeout = '60s';
    ALTER ROLE tenderradar_readonly SET statement_timeout = '30s';

    GRANT CONNECT ON DATABASE ${DB} TO tenderradar_app, tenderradar_readonly;
    GRANT USAGE   ON SCHEMA public TO tenderradar_app, tenderradar_readonly;
    -- DML grants for tables created later come from 0001_init.sql's guarded block;
    -- re-grant here for any table that already exists.
    GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES    IN SCHEMA public TO tenderradar_app;
    GRANT USAGE,  SELECT                ON ALL SEQUENCES  IN SCHEMA public TO tenderradar_app;
    GRANT SELECT                        ON ALL TABLES     IN SCHEMA public TO tenderradar_readonly;

    -- Future objects created by the owner inherit these grants
    ALTER DEFAULT PRIVILEGES IN SCHEMA public
        GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO tenderradar_app;
    ALTER DEFAULT PRIVILEGES IN SCHEMA public
        GRANT USAGE, SELECT ON SEQUENCES TO tenderradar_app;
    ALTER DEFAULT PRIVILEGES IN SCHEMA public
        GRANT SELECT ON TABLES TO tenderradar_readonly;

    -- Public schema lockdown: nothing is world-readable
    REVOKE ALL ON SCHEMA public FROM PUBLIC;
    GRANT USAGE ON SCHEMA public TO tenderradar_app, tenderradar_readonly;
EOSQL

echo "[roles] tenderradar_app / tenderradar_readonly created"
