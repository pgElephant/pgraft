--
-- Snapshot files: what is written, what a check finds in it, and what is
-- refused.  Starting a cluster from one is in test/t/060_snapshot_file.pl.
--
SELECT current_setting('pgraft.data_dir') || '/regress.snapshot' AS file \gset
\setenv REGRESS_SNAPSHOT :file
\! rm -f "$REGRESS_SNAPSHOT"
-- Errors name the file, whose path is not always the same.
\set VERBOSITY sqlstate
DO $$
BEGIN
    FOR i IN 1..300 LOOP
        EXIT WHEN pgraft.is_leader();
        PERFORM pg_sleep(0.1);
    END LOOP;
    IF NOT pgraft.is_leader() THEN
        RAISE EXCEPTION 'the node did not become leader';
    END IF;
END
$$;
SELECT pgraft.kv_put('regress_snap', 'one') AS put;
SELECT pgraft.lease_grant(3600, 116) AS lease;
SELECT pgraft.kv_put('regress_snap_leased', 'two', 116) AS put;
SELECT revision AS exported, keys AS exported_keys, checksum AS sum,
       revision = pgraft.kv_revision() AS revision,
       keys >= 2 AS keys, leases >= 1 AS leases, length(checksum) AS checksum
  FROM pgraft.snapshot_export(:'file', consistent => true) \gset
\echo :revision :keys :leases :checksum
SELECT format_version, cluster_id = pgraft.get_cluster_id() AS cluster_id,
       revision = :exported AS revision, keys = :exported_keys AS keys,
       checksum = :'sum' AS checksum,
       created_at BETWEEN now() - interval '1 hour' AND now() + interval '1 hour' AS created_at,
       bytes = (pg_stat_file(:'file')).size AS bytes,
       applied_index > 0 AS applied_index,
       oldest_revision <= revision + 1 AS oldest_revision
  FROM pgraft.snapshot_verify(:'file');
-- A file is never replaced, and no part of another one is left behind.
SELECT pgraft.snapshot_export(:'file');
SELECT count(*) AS files
  FROM pg_ls_dir(current_setting('pgraft.data_dir')) AS f
 WHERE f LIKE 'regress.snapshot%';
-- Paths that will not do, and files that are none.
SELECT pgraft.snapshot_export('regress.snapshot');
SELECT pgraft.snapshot_verify('regress.snapshot');
SELECT pgraft.snapshot_export(:'file' || '.d/missing');
SELECT pgraft.snapshot_verify(:'file' || '.missing');
SELECT pgraft.snapshot_verify(current_setting('pgraft.data_dir'));
SELECT pgraft.snapshot_verify(current_setting('config_file'));
-- A grant of the functions is not enough to name files on the server.
CREATE ROLE regress_pgraft_backup;
GRANT EXECUTE ON FUNCTION pgraft.snapshot_export(text, boolean),
    pgraft.snapshot_verify(text) TO regress_pgraft_backup;
SET ROLE regress_pgraft_backup;
SELECT pgraft.snapshot_export('/nonexistent/snapshot');
SELECT pgraft.snapshot_verify('/nonexistent/snapshot');
RESET ROLE;
GRANT pg_read_server_files TO regress_pgraft_backup;
SET ROLE regress_pgraft_backup;
SELECT keys = :exported_keys AS keys FROM pgraft.snapshot_verify(:'file');
RESET ROLE;
DROP OWNED BY regress_pgraft_backup;
DROP ROLE regress_pgraft_backup;
\set VERBOSITY default
\! rm -f "$REGRESS_SNAPSHOT"
SELECT pgraft.lease_revoke(116) AS revoked;
SELECT pgraft.kv_delete('regress_snap') AS deleted;
