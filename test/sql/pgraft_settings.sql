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
