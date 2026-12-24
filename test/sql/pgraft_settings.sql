--
-- pgraft.write_timeout bounds how long a function waits for its change to
-- be committed.  Any role may set it for its own session.
--
SHOW pgraft.write_timeout;

SELECT context, unit, min_val, boot_val
  FROM pg_settings
 WHERE name = 'pgraft.write_timeout';

CREATE ROLE regress_pgraft_waiter;
SET ROLE regress_pgraft_waiter;

SET pgraft.write_timeout = '250ms';
SHOW pgraft.write_timeout;

-- Zero waits without limit.
SET pgraft.write_timeout = 0;
SHOW pgraft.write_timeout;

RESET pgraft.write_timeout;
SHOW pgraft.write_timeout;

RESET ROLE;
DROP ROLE regress_pgraft_waiter;

--
-- pgraft.data_dir has no default, and the server under test keeps its raft
-- state at an absolute path outside the PostgreSQL data directory.
--
SELECT context, boot_val
  FROM pg_settings
 WHERE name = 'pgraft.data_dir';

SELECT d.setting LIKE '/%' AS absolute,
       d.setting = p.setting OR d.setting LIKE p.setting || '/%' AS inside_data_directory
  FROM pg_settings d, pg_settings p
 WHERE d.name = 'pgraft.data_dir' AND p.name = 'data_directory';

--
-- Settings that earlier versions accepted without acting on them are gone.
-- The pgraft prefix is reserved, so a removed or misspelled name is an
-- error and not a placeholder that looks like a setting.
--
SELECT name
  FROM pg_settings
 WHERE name IN (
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
                'pgraft.host_whitelist')
 ORDER BY name;

SET pgraft.metrics = 'basic';
SHOW pgraft.max_snapshots;
SET pgraft.no_such_setting = 1;

-- The ones that were kept now act.  With no client URL there is no client
-- port.
SELECT name || ': ' || vartype || ', ' || context || ', default '
       || quote_literal(boot_val) AS setting
  FROM pg_settings
 WHERE name IN ('pgraft.log_level', 'pgraft.max_log_entries',
                'pgraft.listen_client_urls', 'pgraft.advertise_client_urls')
 ORDER BY name;

SELECT enumvals FROM pg_settings WHERE name = 'pgraft.log_level';

SELECT min_val, max_val FROM pg_settings WHERE name = 'pgraft.max_log_entries';

SHOW pgraft.log_level;
SHOW pgraft.max_log_entries;

--
-- The length of a raft tick can be changed with a reload; the delay before
-- a failed background worker is restarted is fixed when the server starts.
--
SELECT name, context, unit, min_val, max_val, boot_val
  FROM pg_settings
 WHERE name IN ('pgraft.tick_interval', 'pgraft.worker_restart_delay')
 ORDER BY name;

--
-- The settings of the client port.  All need a restart.
--
SELECT name || ': ' || vartype || ', default ' || quote_literal(boot_val)
       || coalesce(', ' || min_val || ' to ' || max_val, '')
       || coalesce(' ' || unit, '') AS setting
  FROM pg_settings
 WHERE name LIKE 'pgraft.client\_api\_%' AND context = 'postmaster'
 ORDER BY name;

--
-- The history that watches read, and the database for notifications.
--
SELECT name, context, unit, min_val, max_val, quote_literal(boot_val) AS boot_val
  FROM pg_settings
 WHERE name IN ('pgraft.history_max_bytes', 'pgraft.history_revisions',
                'pgraft.notify_database')
 ORDER BY name;
