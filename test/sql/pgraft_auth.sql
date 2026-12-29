--
-- The client users and roles of the store, managed from SQL.  What they mean
-- for a client is tested in test/t/045_etcd_auth.pl.
--
DO $$
BEGIN
    FOR i IN 1..300 LOOP
        EXIT WHEN pgraft.is_leader() AND pgraft.get_cluster_version() >= 3;
        PERFORM pg_sleep(0.1);
    END LOOP;
    IF NOT pgraft.is_leader() OR pgraft.get_cluster_version() < 3 THEN
        RAISE EXCEPTION 'the node is not ready for client users';
    END IF;
END
$$;

SELECT revision AS rev0 FROM pgraft.auth_status() \gset
SELECT pgraft.kv_revision() AS kv0 \gset
SELECT enabled, users, roles FROM pgraft.auth_status();

-- Without a user root that has the role root nobody could manage them.
SELECT pgraft.auth_enable();
SELECT pgraft.auth_user_add('root', 'regress_password') AS root;
SELECT pgraft.auth_enable();
SELECT pgraft.auth_user_grant('root', 'root') AS granted;

-- Users.
SELECT pgraft.auth_user_add('app') AS without_password;
SELECT pgraft.auth_user_add('app', 'x');
SELECT pgraft.auth_user_add('');
SELECT pgraft.auth_user_add(repeat('u', 256));
SELECT pgraft.auth_user_add('empty', '');
SELECT pgraft.auth_user_password('nobody', 'x');
SELECT pgraft.auth_user_grant('app', 'nothing');
SELECT * FROM pgraft.auth_user_list();

-- A password that is hashed already is taken as it is.
SELECT pgraft.auth_user_password('app',
    'pbkdf2-sha256$600000$' || repeat('0a', 16) || '$' || repeat('0b', 32)) AS hashed;

-- Roles and their permissions.
SELECT pgraft.auth_role_add('app') AS role;
SELECT pgraft.auth_role_add('app');
SELECT pgraft.auth_role_add('other') AS role;
SELECT pgraft.auth_role_grant('app', 'read', 'one') AS key;
SELECT pgraft.auth_role_grant('app', 'readwrite', 'app/', true) AS prefix;
SELECT pgraft.auth_role_grant('app', 'write', 'a', 'b') AS range;
SELECT pgraft.auth_role_grant('app', 'read', '', prefix => true) AS everything;
SELECT pgraft.auth_role_grant('app', 'append', 'one');
SELECT pgraft.auth_role_grant('app', 'read', 'b', 'a');
SELECT pgraft.auth_role_grant('app', 'read', '');
SELECT pgraft.auth_role_grant('nothing', 'read', 'one');
SELECT * FROM pgraft.auth_role_list();

-- A grant for the same keys replaces the one there is.
SELECT pgraft.auth_role_grant('app', 'readwrite', 'one') AS replaced;
SELECT pgraft.auth_role_revoke('app', 'app/');
SELECT pgraft.auth_role_revoke('app', 'app/', true) AS revoked,
       pgraft.auth_role_revoke('app', 'a', 'b') AS range,
       pgraft.auth_role_revoke('app', '', true) AS everything;
SELECT * FROM pgraft.auth_role_list();

-- Granting a role again changes nothing; a deleted one is taken from its users.
SELECT pgraft.auth_user_grant('app', 'other') AS other,
       pgraft.auth_user_grant('app', 'app') AS app,
       pgraft.auth_user_grant('app', 'app') AS again;
SELECT * FROM pgraft.auth_user_list();
SELECT pgraft.auth_role_delete('other') AS deleted;
SELECT pgraft.auth_user_revoke('app', 'other');
SELECT * FROM pgraft.auth_user_list();

-- While they are enabled root cannot be locked out.
SELECT pgraft.auth_enable() AS enabled, pgraft.auth_enable() AS again;
SELECT enabled, users, roles FROM pgraft.auth_status();
SELECT pgraft.auth_user_delete('root');
SELECT pgraft.auth_user_revoke('root', 'root');
SELECT pgraft.auth_role_delete('root');

-- They do not apply to SQL, and are neither keys nor a revision of the store.
SELECT pgraft.kv_put('regress_auth', 'v') AS put, pgraft.kv_delete('regress_auth') AS deleted;
SELECT pgraft.kv_revision() - :kv0 AS revision;

-- No view or function shows a password, hashed or not.
SELECT count(*) > 0 AS commands,
       count(*) FILTER (WHERE c::text ~ 'regress_password|pbkdf2') AS passwords
  FROM pgraft.get_command_status() AS c WHERE command_type = 'auth';

SELECT pgraft.auth_disable() AS disabled;
SELECT pgraft.auth_user_delete('root') AS root, pgraft.auth_user_delete('app') AS app,
       pgraft.auth_role_delete('app') AS role;
SELECT enabled, users, roles, revision - :rev0 AS changes FROM pgraft.auth_status();
