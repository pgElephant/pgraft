--
-- Who may change a setting, when, and within which range; and the settings
-- that were removed.
--
SELECT name, context, vartype, min_val, max_val, quote_literal(boot_val) AS boot_val
  FROM pg_settings
 WHERE name IN ('pgraft.client_cert_auth', 'pgraft.data_dir',
                'pgraft.election_timeout', 'pgraft.force_new_cluster',
                'pgraft.heartbeat_interval', 'pgraft.initial_cluster',
                'pgraft.initial_cluster_state', 'pgraft.initial_snapshot',
                'pgraft.max_log_entries',
                'pgraft.max_request_bytes', 'pgraft.name',
                'pgraft.peer_client_cert_auth', 'pgraft.quota_backend_bytes',
                'pgraft.snapshot_count')
 ORDER BY name;
-- A superuser cannot change these in a session either.
SET pgraft.name = 'other';
SET pgraft.data_dir = '/tmp/other';
SET pgraft.initial_cluster_token = 'other';
SET pgraft.force_new_cluster = on;
SET pgraft.listen_client_urls = 'http://127.0.0.1:2379';
SET pgraft.advertise_client_urls = 'http://127.0.0.1:2379';
SET pgraft.election_timeout = 2000;
SET pgraft.max_request_bytes = 4096;
SET pgraft.log_level = debug;
-- Values out of range never reach the configuration file.
ALTER SYSTEM SET pgraft.election_timeout = 99;
ALTER SYSTEM SET pgraft.election_timeout = 30001;
ALTER SYSTEM SET pgraft.heartbeat_interval = 9;
ALTER SYSTEM SET pgraft.heartbeat_interval = 10001;
ALTER SYSTEM SET pgraft.snapshot_count = 99;
ALTER SYSTEM SET pgraft.snapshot_count = 1000001;
ALTER SYSTEM SET pgraft.max_log_entries = -1;
ALTER SYSTEM SET pgraft.max_log_entries = 1000001;
ALTER SYSTEM SET pgraft.max_request_bytes = 1023;
ALTER SYSTEM SET pgraft.max_request_bytes = 67108865;
ALTER SYSTEM SET pgraft.quota_backend_bytes = 1048575;
ALTER SYSTEM SET pgraft.log_level = 'verbose';
SELECT count(*) AS written FROM pg_file_settings
 WHERE sourcefile LIKE '%postgresql.auto.conf' AND name LIKE 'pgraft.%';
-- pgraft.write_timeout takes a time, and the largest is what fits in 32 bits.
SET pgraft.write_timeout = '2min';
SHOW pgraft.write_timeout;
SET pgraft.write_timeout = 2147483647;
SHOW pgraft.write_timeout;
SET pgraft.write_timeout = 'soon';
DO $$
DECLARE
    bad text;
BEGIN
    FOREACH bad IN ARRAY ARRAY['-1', '2147483648', '1 parsec'] LOOP
        BEGIN
            PERFORM set_config('pgraft.write_timeout', bad, false);
        EXCEPTION
            WHEN invalid_parameter_value THEN
                CONTINUE;
        END;
        RAISE EXCEPTION 'pgraft.write_timeout accepted %', bad;
    END LOOP;
END
$$;
RESET pgraft.write_timeout;
-- An ordinary role may change only that one.
CREATE ROLE regress_pgraft_guc;
SET ROLE regress_pgraft_guc;
SET pgraft.write_timeout = '1s';
RESET pgraft.write_timeout;
SET pgraft.log_level = debug;
ALTER SYSTEM SET pgraft.log_level = debug;
ALTER SYSTEM SET pgraft.force_new_cluster = on;
RESET ROLE;
DROP ROLE regress_pgraft_guc;
-- A removed setting can be neither read nor set.
DO $$
DECLARE
    removed text;
BEGIN
    FOREACH removed IN ARRAY ARRAY[
        'pgraft.initial_advertise_peer_urls',
        'pgraft.listen_metrics_urls',
        'pgraft.metrics',
        'pgraft.log_outputs',
        'pgraft.log_package_levels',
        'pgraft.max_snapshots',
        'pgraft.max_wals',
        'pgraft.auto_compaction_mode',
        'pgraft.auto_compaction_retention',
        'pgraft.compaction_batch_limit',
        'pgraft.batch_size',
        'pgraft.max_batch_delay',
        'pgraft.peer_cert_allowed_cn',
        'pgraft.peer_cert_allowed_hostname',
        'pgraft.cipher_suites',
        'pgraft.cors',
        'pgraft.host_whitelist']
    LOOP
        IF current_setting(removed, true) IS NOT NULL THEN
            RAISE EXCEPTION '% can still be read', removed;
        END IF;
        BEGIN
            PERFORM set_config(removed, '1', false);
        EXCEPTION
            WHEN invalid_name THEN
                CONTINUE;
        END;
        RAISE EXCEPTION '% can still be set', removed;
    END LOOP;
END
$$;
