# Client users and roles of the replicated store: each right and its loss while
# a client is connected, on every member; users of the store next to those of
# the files; what a snapshot, a restart and a crash leave of them; and that no
# password is anywhere in clear text.

use strict;
use warnings FATAL => 'all';

use EtcdClient qw(b64 unb64 prefix_end);
use JSON::PP ();
use Pgraft2xState ();
use PgraftCluster qw(wait_until);
use PostgreSQL::Test::Cluster;
use PostgreSQL::Test::Utils;
use Test::More;

my $cluster = PgraftCluster->new(
	nodes => 3,
	conf => {
		'pgraft.snapshot_count' => 100,
		'pgraft.max_log_entries' => 10
	});
my $dir = PostgreSQL::Test::Utils::tempdir();
my $denied = 'etcdserver: permission denied';
my $bad_token = 'etcdserver: invalid auth token';

sub private_file
{
	my ($name, $content) = @_;
	my $path = "$dir/$name";
	append_to_file($path, $content);
	chmod 0600, $path or die "chmod: $!";
	return $path;
}
my $passwords = private_file('passwords', "filed:file-secret\nviewer:file-secret\nboth:file-secret\n");
my $access = private_file('access', "viewer:read:app/\nboth:full\n");

my %port;

sub configure
{
	my ($n) = @_;
	$port{$n} = PostgreSQL::Test::Cluster::get_free_port();
	$cluster->set_conf(
		$n,
		'pgraft.listen_client_urls' => "http://127.0.0.1:$port{$n}",
		'pgraft.client_api_password_file' => $passwords,
		'pgraft.client_api_access_file' => $access);
	return;
}
configure($_) foreach $cluster->nodes;

sub client
{
	my ($n, $user, $password) = @_;
	return EtcdClient->new(port => $port{$n}, user => $user, password => $password);
}

# A client that sends a token, as etcd's clients do.
sub client_with_token
{
	my ($n, $user, $password) = @_;
	my $c = EtcdClient->new(port => $port{$n});
	my ($status, $body) = $c->call('/v3/auth/authenticate', { name => $user, password => $password });
	is($status, 200, "$user logs in on node$n");
	$c->{headers}{Authorization} = $body->{token};
	return $c;
}

sub prefix { my ($p) = @_; return (key => b64($p), range_end => b64(prefix_end($p))); }

# Make a request that has to succeed, and return the answer.
sub ok_call
{
	my ($c, $path, $message, $name) = @_;
	my ($status, $body) = $c->call($path, $message);
	is($status, 200, $name) or diag(explain($body));
	return $body;
}

# Make one that has to fail.
sub refused
{
	my ($c, $path, $message, $error, $name) = @_;
	my ($status, $body) = $c->call($path, $message);
	is($body->{error}, $error, $name) or diag("status $status");
	return;
}

# The others get the same users as node $n, which has to have the last change:
# it is the one that was asked for it.
sub same_users
{
	my ($n, @others) = @_;
	my $sql = q{SELECT (SELECT s FROM pgraft.auth_status() AS s)::text ||
		(SELECT coalesce(string_agg(u::text, ' '), '') FROM pgraft.auth_user_list() AS u) ||
		(SELECT coalesce(string_agg(r::text, ' '), '') FROM pgraft.auth_role_list() AS r)};
	my $want = $cluster->sql_ok($n, $sql);
	return wait_until("the users on nodes @others", sub {
		!grep { ($cluster->sql($_, $sql) // '') ne $want } @others });
}

$cluster->start;
my $leader = $cluster->wait_leader;
my ($follower, $third) = $cluster->others($leader);
ok($cluster->wait_version(3), 'every member supports users in the store');
foreach my $n ($cluster->nodes)
{
	ok(wait_until("node$n to be ready", sub { client($n, 'filed', 'file-secret')->can_write }), "node$n is ready");
}

# Until the users are enabled only the files count, and a client of the files
# without a limit manages the users, through any member.
my $filed = client($follower, 'filed', 'file-secret');
refused($filed, '/v3/auth/enable', {}, 'etcdserver: root user does not exist', 'enabling needs a user root');
ok_call($filed, '/v3/auth/user/add', { name => 'root', password => 'root-secret' }, 'add root');
refused($filed, '/v3/auth/enable', {}, 'etcdserver: root user does not have root role', 'and it needs its role');
ok_call($filed, '/v3/auth/user/grant', { user => 'root', role => 'root' }, 'grant root');
ok_call($filed, '/v3/auth/user/add', { name => 'app', password => 'app-secret' }, 'add app');
ok_call($filed, '/v3/auth/user/add', { name => 'both', password => 'store-secret' }, 'add a name the file has too');
ok_call($filed, '/v3/auth/role/add', { name => 'app' }, 'add a role');
refused(client($follower, 'viewer', 'file-secret'), '/v3/auth/role/add', { name => 'x' }, $denied,
	'a client with a limit manages nothing');
refused(client($follower, 'root', 'root-secret'), '/v3/kv/range', { key => b64('x') }, $bad_token,
	'the users have no effect yet');
ok_call($filed, '/v3/auth/enable', {}, 'enable');

ok(same_users($follower, $leader, $third), 'every member has the users');
foreach my $n ($cluster->nodes)
{
	ok_call(client($n, 'root', 'root-secret'), '/v3/kv/range', { key => b64('x') }, "node$n lets root in");
	refused(client($n, 'root', 'wrong'), '/v3/kv/range', { key => b64('x') }, $bad_token, 'but not with another password');
	refused(client($n, 'nobody', 'wrong'), '/v3/kv/range', { key => b64('x') }, $bad_token, 'and no unknown user');
	refused(EtcdClient->new(port => $port{$n}), '/v3/kv/range', { key => b64('x') }, $bad_token, 'or one without a name');
}

# The files next to the store.
ok(client($third, 'filed', 'file-secret')->put('x', 1), 'a user of the file keeps its access');
ok_call(client($third, 'viewer', 'file-secret'), '/v3/kv/range', { key => b64('app/a') }, 'another may read');
ok(!client($third, 'viewer', 'file-secret')->put('app/a', 1), 'and not write');
refused(client($third, 'both', 'file-secret'), '/v3/kv/range', { key => b64('x') }, $bad_token,
	'the store decides about a name that both have');
refused(client($third, 'both', 'store-secret'), '/v3/kv/range', { key => b64('x') }, $denied,
	'also what it may do');

# Each right, given and taken away with SQL on the leader, for a client that is
# connected to a follower.
my $root = client($third, 'root', 'root-secret');
my $app = client_with_token($follower, 'app', 'app-secret');
ok($root->put('app/a', 'v'), 'a key');

sub grant { my ($what) = @_; $cluster->sql_ok($leader, "SELECT pgraft.auth_role_grant('app', '$what', 'app/', true)"); return; }
sub revoke { $cluster->sql_ok($leader, "SELECT pgraft.auth_role_revoke('app', 'app/', true)"); return; }

# What the client may do now, once the follower has the last change.
sub rights
{
	ok(same_users($leader, $follower), 'the follower has the change');
	my @rights;
	push @rights, 'read' if ($app->call('/v3/kv/range', { prefix('app/') }))[0] == 200;
	push @rights, 'write' if $app->put('app/b', 'v');
	push @rights, 'delete' if ($app->call('/v3/kv/deleterange', { key => b64('app/b') }))[0] == 200;
	push @rights, 'lease' if ($app->call('/v3/lease/grant', { TTL => 60 }))[0] == 200;
	push @rights, 'outside' if ($app->call('/v3/kv/range', { key => b64('x') }))[0] == 200
		|| $app->put('app0', 1) || ($app->call('/v3/kv/range', { key => b64('app/'), range_end => b64("\0") }))[0] == 200;
	return join ' ', @rights;
}
is(rights(), '', 'without a role nothing is allowed');
$cluster->sql_ok($leader, "SELECT pgraft.auth_user_grant('app', 'app')");
is(rights(), '', 'nor with a role that has no permission');
grant('read');
is(rights(), 'read', 'read');
grant('write');
is(rights(), 'write delete lease', 'write');

# What a write replaced or deleted is for those who may read it.
ok($root->put('app/old', 'old'), 'a value');
my %old = (key => b64('app/old'), prev_kv => JSON::PP::true);
refused($app, '/v3/kv/put', { %old, value => b64('new') }, $denied, 'a put with prev_kv needs the right to read');
refused($app, '/v3/kv/deleterange', { prefix('app/'), prev_kv => JSON::PP::true }, $denied, 'and so does a delete');
refused($app, '/v3/kv/txn', { success => [ { request_put => { %old, value => b64('new') } } ] }, $denied,
	'and a transaction');
refused($app, '/v3/kv/txn', { failure => [ { request_txn => { success => [ { request_delete_range => {%old} } ] } } ] },
	$denied, 'and a nested one');
is($root->get('app/old'), 'old', 'nothing was written');
grant('readwrite');
is(rights(), 'read write delete lease', 'both');
is(unb64(ok_call($app, '/v3/kv/put', { %old, value => b64('new') }, 'a put with prev_kv')->{prev_kv}{value}),
	'old', 'with both it gets the value');
revoke();
is(rights(), '', 'neither');
grant('readwrite');
$cluster->sql_ok($leader, "SELECT pgraft.auth_user_revoke('app', 'app')");
is(rights(), '', 'the role taken from the user');
$cluster->sql_ok($leader, "SELECT pgraft.auth_user_grant('app', 'app')");
is(rights(), 'read write delete lease', 'and given back');

# A transaction needs every right it could make use of.
my $txn = { success => [ { request_range => { key => b64('app/a') } } ],
	failure => [ { request_put => { key => b64('x'), value => b64('v') } } ] };
refused($app, '/v3/kv/txn', $txn, $denied, 'a transaction that writes elsewhere in the branch not taken');

# Leases.
ok_call($root, '/v3/lease/grant', { ID => 7, TTL => 600 }, 'a lease');
ok($root->put('x', 1, lease => 7), 'with a key the client may not write');
refused($app, '/v3/lease/revoke', { ID => 7 }, $denied, 'it cannot revoke the lease');
refused($app, '/v3/kv/put', { key => b64('app/c'), value => b64('v'), lease => 7 }, $denied, 'or attach a key');
refused($app, '/v3/lease/timetolive', { ID => 7 }, $denied, 'or ask about it');
ok_call($app, '/v3/lease/grant', { ID => 8, TTL => 600 }, 'a lease of its own');
ok($app->put('app/leased', 1, lease => 8), 'with a key');
my $listed = ok_call($app, '/v3/lease/leases', {}, 'its leases');
is(join(' ', map { $_->{ID} } @{ $listed->{leases} || [] }), 8, 'it is told only of that one');

# Watches that are running.
my $watch = $app->watch({ prefix('app/') });
ok($watch->next->{result}{created}, 'a watch of the client');
$root->put('app/a', 'seen');
is(unb64($watch->next->{result}{events}[0]{kv}{value}), 'seen', 'it sees a change');
revoke();
my $end = $watch->next;
ok($end->{result}{canceled}, 'the watch is canceled when the permission is revoked');
like($end->{result}{cancel_reason}, qr/PermissionDenied/, 'and says why');
$root->put('app/a', 'unseen');
is($watch->next(3), undef, 'it gets nothing more');
$watch->close;
refused($app, '/v3/lease/keepalive', { ID => 8 }, $denied,
	'nor can the client keep its lease alive, as it may not write the key');

# A new password ends the token, and what was begun with it.
grant('readwrite');
ok(same_users($leader, $follower), 'the permission is back');
$watch = $app->watch({ prefix('app/') });
ok($watch->next->{result}{created}, 'another watch');
ok_call($root, '/v3/auth/user/changepw', { name => 'app', password => 'second-secret' }, 'change the password');
$end = $watch->next;
is($end->{error}{message}, $bad_token, 'the watch ends');
$watch->close;
ok(same_users($third, $follower), 'the follower has the password');
refused($app, '/v3/kv/range', { key => b64('app/a') }, $bad_token, 'the token is not accepted any more');
refused(client($follower, 'app', 'app-secret'), '/v3/kv/range', { key => b64('app/a') }, $bad_token, 'nor the old password');
$app = client_with_token($follower, 'app', 'second-secret');

# The same user added again is another one.
ok_call($root, '/v3/auth/user/delete', { name => 'app' }, 'delete the user');
ok_call($root, '/v3/auth/user/add', { name => 'app', password => 'second-secret' }, 'add it again');
ok(same_users($third, $follower), 'the follower has it');
refused($app, '/v3/kv/range', { key => b64('app/a') }, $bad_token, 'the token of the first is not accepted');
$app = client_with_token($follower, 'app', 'second-secret');
refused($app, '/v3/kv/range', { key => b64('app/a') }, $denied, 'and the new one has no role');
ok_call($root, '/v3/auth/user/grant', { user => 'app', role => 'app' }, 'grant it');

# What a user may ask about itself.
is(join(' ', @{ ok_call($app, '/v3/auth/user/get', { name => 'app' }, 'its roles')->{roles} || [] }), 'app', 'are shown');
is(ok_call($app, '/v3/auth/role/get', { role => 'app' }, 'their permissions')->{perm}[0]{permType}, 'READWRITE', 'are shown');
refused($app, '/v3/auth/user/list', {}, $denied, 'the others are not');
refused($root, '/v3/auth/user/delete', { name => 'root' }, 'etcdserver: invalid auth management', 'root cannot be deleted');

# A member that was down gets the users from a snapshot.
$cluster->stop_node($third);
$cluster->sql_ok($leader, "SELECT pgraft.auth_user_add('late', 'late-secret')");
is($cluster->fill($leader, 'fill', 300), 300, 'enough writes for a snapshot');
my $position = -s $cluster->pg($third)->logfile;
$cluster->start_node($third);
ok($cluster->wait_logged($third, qr/installed snapshot at index/, $position), 'the member installs a snapshot');
ok(same_users($leader, $third), 'it has the users');
refused(client($third, 'late', 'late-secret'), '/v3/kv/range', { key => b64('x') }, $denied, 'and knows the one added meanwhile');

# Restart, and crash.
$cluster->restart_nodes($cluster->nodes);
$leader = $cluster->wait_leader;
$cluster->stop_node($follower, 'immediate');
$cluster->start_node($follower);
$leader = $cluster->wait_leader;
foreach my $n ($cluster->nodes)
{
	ok(wait_until("node$n to serve", sub { client($n, 'root', 'root-secret')->can_write }), "node$n serves root after a restart");
	is(client($n, 'app', 'second-secret')->get('app/a'), 'unseen', 'the user has its rights');
	refused(client($n, 'app', 'second-secret'), '/v3/kv/range', { key => b64('x') }, $denied, 'and no more');
	refused(EtcdClient->new(port => $port{$n}), '/v3/kv/range', { key => b64('x') }, $bad_token, 'others are refused');
}
ok_call($app, '/v3/kv/range', { key => b64('app/a') }, 'the token is still accepted');

# Locked out: SQL on the leader always works.
my (undef, undef, $err) = $cluster->try_sql(($cluster->others($leader))[0], 'SELECT pgraft.auth_disable()');
like($err, qr/only on the leader/, 'a follower does not take changes');
$cluster->sql_ok($leader, "SELECT pgraft.auth_user_password('root', 'new-root-secret')");
ok(same_users($leader, $cluster->others($leader)), 'a new password for root');
ok_call(client($leader, 'root', 'new-root-secret'), '/v3/auth/disable', {}, 'root disables the users');
ok(same_users($leader, $cluster->others($leader)), 'on every member');
refused(client($follower, 'app', 'second-secret'), '/v3/kv/range', { key => b64('app/a') }, $bad_token, 'they have no effect any more');
ok(client($follower, 'both', 'file-secret')->put('x', 2), 'only the files count');

# No password in clear text in a log or in the raft files.  log_statement is
# off here; see the documentation.
foreach my $n ($cluster->nodes)
{
	my @files = ($cluster->pg($n)->logfile, grep { -f $_ } glob($cluster->raft_dir($n) . '/*'));
	my @with = grep { slurp_file($_) =~ /(?:root|app|store|second|late)-secret/ } @files;
	is("@with", '', "node$n has no password in clear text");
}

# A saved store whose users and roles are damaged is refused.  They are the last
# section, so what is cut off here belongs to them.
$cluster->stop_node($follower);
my $path = $cluster->raft_dir($follower) . '/kv_store.dat';
my $image = substr(slurp_file($path), 0, -4 - 3);
open my $file, '>:raw', $path or die "could not open $path: $!";
print $file $image . pack('L', Pgraft2xState::crc32c($image));
close $file or die "could not write $path: $!";
$position = $cluster->log_position($follower);
$cluster->start_node($follower);
ok($cluster->wait_logged($follower, qr/kv_store\.dat" is not consistent/, $position), 'a damaged section is refused');

done_testing();
