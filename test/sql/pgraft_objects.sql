--
-- Install pgraft and check what it creates.
--
CREATE EXTENSION pgraft;

SELECT extversion, extnamespace::regnamespace AS schema, extrelocatable
  FROM pg_extension WHERE extname = 'pgraft';

-- Every member of the extension, with its kind.  From PostgreSQL 17 on the
-- row types of the views are members of their own, so types are left out.
SELECT object
  FROM (SELECT pg_describe_object(classid, objid, objsubid) AS object
          FROM pg_depend
         WHERE refclassid = 'pg_extension'::regclass
           AND refobjid = (SELECT oid FROM pg_extension WHERE extname = 'pgraft')
           AND deptype = 'e'
           AND classid <> 'pg_type'::regclass) AS members
 ORDER BY object COLLATE "C";

-- Nothing may be created outside the pgraft schema.
SELECT p.oid::regprocedure::text AS outside
  FROM pg_depend d JOIN pg_proc p ON p.oid = d.objid
 WHERE d.classid = 'pg_proc'::regclass AND d.deptype = 'e'
   AND d.refobjid = (SELECT oid FROM pg_extension WHERE extname = 'pgraft')
   AND p.pronamespace <> 'pgraft'::regnamespace
UNION ALL
SELECT c.oid::regclass::text
  FROM pg_depend d JOIN pg_class c ON c.oid = d.objid
 WHERE d.classid = 'pg_class'::regclass AND d.deptype = 'e'
   AND d.refobjid = (SELECT oid FROM pg_extension WHERE extname = 'pgraft')
   AND c.relnamespace <> 'pgraft'::regnamespace;

-- pgraft creates no tables.
SELECT count(*) AS tables
  FROM pg_class
 WHERE relnamespace = 'pgraft'::regnamespace AND relkind = 'r';

SELECT pgraft.get_version();

-- Raft runs only in the background worker; init() reports, never starts it.
-- Whether it adds a NOTICE depends on how far the worker has got.
SET client_min_messages = warning;
SELECT pg_typeof(pgraft.init());
RESET client_min_messages;
