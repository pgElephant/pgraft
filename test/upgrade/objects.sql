SELECT pg_describe_object(classid, objid, objsubid) AS object,
       CASE classid
         WHEN 'pg_proc'::regclass THEN (SELECT format('%s|%s|%s|%s|%s', p.proisstrict, p.provolatile, p.prosecdef, pg_get_function_result(p.oid), p.proacl) FROM pg_proc p WHERE p.oid = objid)
         WHEN 'pg_class'::regclass THEN (SELECT format('%s|%s|%s', c.relkind, c.relacl, md5(coalesce(pg_get_viewdef(c.oid), ''))) FROM pg_class c WHERE c.oid = objid)
       END AS detail
FROM pg_depend
WHERE refclassid = 'pg_extension'::regclass
  AND refobjid = (SELECT oid FROM pg_extension WHERE extname = 'pgraft')
  AND deptype = 'e'
UNION ALL
SELECT 'extension', format('%s|%s|%s', extversion, extnamespace::regnamespace, extrelocatable) FROM pg_extension WHERE extname = 'pgraft'
UNION ALL
SELECT 'schema dep', refobjid::regnamespace::text FROM pg_depend WHERE classid = 'pg_extension'::regclass AND objid = (SELECT oid FROM pg_extension WHERE extname='pgraft') AND refclassid = 'pg_namespace'::regclass
ORDER BY 1;
