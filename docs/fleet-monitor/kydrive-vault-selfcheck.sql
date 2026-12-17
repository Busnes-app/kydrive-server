-- The KyDrive divergence self-check's four series for the fleet monitor's node collector
-- (ky-cells monitoring/node/collect.py), the same pattern as ky-cells monitoring/node/seats.sql.
-- Run once as a superuser on the Patroni leader, connected to the cell's KyDrive database:
--   psql -X -v ON_ERROR_STOP=1 -d <kydrive database> -f kydrive-vault-selfcheck.sql
-- fleet_kydrive can call one function that returns the self-check's four series: the three counts
-- of the last sweep that checked every vault, and when a sweep last completed (every fenced
-- vault's future epochs probed; 0 if never). It cannot read any table, and it has no password: only local peer auth
-- from the OS user fleet_kydrive, through a Patroni pg_hba line
-- `local <kydrive database> fleet_kydrive peer`.
-- Undo: DROP SCHEMA fleet_monitor CASCADE; DROP OWNED BY fleet_kydrive; DROP ROLE fleet_kydrive;
BEGIN;

CREATE ROLE fleet_kydrive LOGIN CONNECTION LIMIT 2;
ALTER ROLE fleet_kydrive SET default_transaction_read_only = on;

CREATE SCHEMA fleet_monitor;

-- One row once the job has recorded any pass, none before. A pass that times out, fails, is
-- incomplete or cannot poll the witness never moves sweep_completed_timestamp, which the
-- monitor's stale-sweep alert covers.
CREATE FUNCTION fleet_monitor.kydrive_vault_selfcheck(
  OUT divergent bigint, OUT restore_marked bigint, OUT check_errors bigint,
  OUT sweep_completed_timestamp bigint)
RETURNS SETOF record
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
  SELECT divergent, restore_marked, check_errors, completed_ms / 1000
  FROM public.drive_vault_selfcheck
  WHERE id = 1
$$;
REVOKE ALL ON FUNCTION fleet_monitor.kydrive_vault_selfcheck() FROM PUBLIC;

-- The function runs as the table's owner, never as a superuser.
DO $$
DECLARE
  owner name := (SELECT tableowner FROM pg_tables WHERE schemaname = 'public' AND tablename = 'drive_vault_selfcheck');
BEGIN
  EXECUTE format('ALTER SCHEMA fleet_monitor OWNER TO %I', owner);
  EXECUTE format('ALTER FUNCTION fleet_monitor.kydrive_vault_selfcheck() OWNER TO %I', owner);
  EXECUTE format('GRANT CONNECT ON DATABASE %I TO fleet_kydrive', current_database());
END
$$;
GRANT USAGE ON SCHEMA fleet_monitor TO fleet_kydrive;
GRANT EXECUTE ON FUNCTION fleet_monitor.kydrive_vault_selfcheck() TO fleet_kydrive;

COMMIT;
