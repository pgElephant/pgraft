# Keys longer than 255 bytes in a cluster: refused while a member has not said
# that it takes them, and otherwise the same on every node, over snapshots,
# restarts and crashes, with leases, watches and clients limited to a prefix.

use strict;
use warnings FATAL => 'all';

use EtcdClient qw(b64 unb64);
use PgraftCluster qw(wait_until);
use PostgreSQL::Test::Cluster;
use PostgreSQL::Test::Utils;
use Test::More;

my $limit = 65536;
my $refused = qr/a key is longer than 255 bytes, and not every member/;
my $app_prefix = '/app/' . 'p' x 300 . '/';

my $cluster = PgraftCluster->new(
	nodes => 3,
	conf => {
		'pgraft.snapshot_count' => 100,
		'pgraft.max_log_entries' => 10
	});

sub private_file
{
	my ($name, $content) = @_;
	my $path = PostgreSQL::Test::Utils::tempdir() . "/$name";
	append_to_file($path, $content);
	chmod 0600, $path or die "chmod: $!";
	return $path;
}
my $passwords = private_file('passwords', "admin:a\napp:p\n");
my $access = private_file('access', "app:full:$app_prefix\n");

my %port;
foreach my $n ($cluster->nodes)
{
	$port{$n} = PostgreSQL::Test::Cluster::get_free_port();
	$cluster->set_conf(
		$n,
		'pgraft.listen_client_urls' => "http://127.0.0.1:$port{$n}",
		'pgraft.client_api_password_file' => $passwords,
		'pgraft.client_api_access_file' => $access);
}

sub client
{
	my ($n, $user, $password) = @_;
	return EtcdClient->new(
		port => $port{$n},
		user => $user || 'admin',
		password => $password || 'a');
}

# Writes are refused until the leader has heard from every member.
sub ready
{
	my ($n) = @_;
	return wait_until("writes through node$n",
		sub { client($n)->can_write && (client($n)->call('/health'))[0] == 200 });
}

sub lengths
{
	my ($n, $prefix) = @_;
	return $cluster->sql($n,
		"SELECT string_agg(length(key) || '=' || value, ',' ORDER BY length(key)) "
		  . "FROM pgraft.kv_get_prefix('$prefix')");
}

# One node starts with a build from before long keys.  It is stopped before the
# writes, so that one of the other two leads.
my $older = 3;
my @others = (1, 2);
$cluster->use_build($older, 'oldest');
$cluster->start;
my $leader = $cluster->wait_leader;
ok(ready($leader), 'the cluster takes writes');
$cluster->stop_node($older);
$leader = $cluster->wait_leader(@others);
my ($follower) = grep { $_ != $leader } @others;
ok(ready($_), "node$_ takes writes from clients") foreach @others;

my $key = 'k' x 255;
is($cluster->put($leader, $key, 'short'), 't', 'a key of 255 bytes is stored');
ok(client($follower)->put($key, 'short'), 'and over the client port');
# Consistent: the leader may apply what came through the follower after it.
my $revision = $cluster->sql_ok($leader, 'SELECT pgraft.kv_revision(consistent => true)');
is($revision, 3, 'two writes, two revisions');

my ($result, $messages) = $cluster->put($leader, "${key}k", 'v');
is($result, 'f', 'one more byte is refused');
like($messages, $refused, 'the message says why');
my (undef, undef, $error) = $cluster->try_sql($leader,
	"SELECT pgraft.kv_put_if('${key}k', 'v', 0)");
like($error, $refused, 'in a conditional write');
(undef, undef, $error) = $cluster->try_sql($leader,
	"SELECT pgraft.kv_txn(jsonb_build_object('success', jsonb_build_array("
	  . "jsonb_build_object('op', 'delete', 'key', 'a', 'range_end', '${key}k'))))");
like($error, $refused, 'at the end of a range');
(undef, undef, $error) = $cluster->try_sql($leader,
	"SELECT pgraft.kv_delete_prefix('${key}k')");
like($error, $refused, 'and as a prefix');

foreach my $n (@others)
{
	my $who = $n == $leader ? 'the leader' : 'the follower';
	my %cases = (
		put => [ '/v3/kv/put', { key => b64("${key}k"), value => b64('v') } ],
		'put of bytes' => [ '/v3/kv/put', { key => b64("\xff" x 256), value => b64('v') } ],
		'end of a range' => [ '/v3/kv/deleterange', { key => b64('a'), range_end => b64("${key}k") } ],
		'nested put' => [ '/v3/kv/txn', { failure => [ { request_txn => {
							success => [ { request_put => { key => b64("${key}k") } } ] } } ] } ]);
	foreach my $what (sort keys %cases)
	{
		my ($status, $body) = client($n)->call(@{ $cases{$what} });
		is($status, 503, "$what through $who is refused");
		like($body->{message}, $refused, 'the answer says why');
	}
	my ($status) = client($n, 'app', 'p')->call('/v3/lease/grant', { TTL => 60 });
	is($status, 503, "a lease for a client with a long prefix is refused by $who");
}
is($cluster->sql_ok($leader, 'SELECT pgraft.kv_revision(consistent => true)'),
	$revision, 'nothing was written');

# The third member is upgraded.
$cluster->use_build($older, 'current');
$cluster->start_node($older);
ok( wait_until(
		'a longer key to be accepted',
		sub {
			$leader = $cluster->claimed_leader or return;
			return $cluster->put($leader, "${key}k", 'v') eq 't';
		}),
	'once every member supports them longer keys are stored');
$leader = $cluster->wait_leader;
($follower) = $cluster->others($leader);
ok(ready($_), "node$_ is ready") foreach $cluster->nodes;

# The limit, through a follower, and one byte more.
my $longest = 'long/' . 'x' x ($limit - 5);
ok(client($follower)->put($longest, 'longest'), 'a key of 65536 bytes is stored');
is(client($_)->get($longest), 'longest', "node$_ has it") foreach $cluster->nodes;
my ($status, $body) = client($follower)->call('/v3/kv/put',
	{ key => b64("${longest}x"), value => b64('v') });
is($status, 400, 'one of 65537 bytes is refused');
like($body->{message}, qr/longer than 65536 bytes/, 'the answer says why');
ok(!defined client($follower)->get("${longest}x"), 'and a read does not find it');

# Bytes that are not text, a prefix and a watch over the client port.
my $binary = "\x00\xff" x 300;
ok(client($follower)->put("$binary$_", $_), "put of 601 bytes, $_") foreach 1, 2;
my $watch = client($follower)->watch(
	{ key => b64($binary), range_end => b64("${binary}3"), prev_kv => JSON::PP::true });
ok($watch->next->{result}{created}, 'a watch of the range is confirmed');
($status, $body) = client($leader)->call('/v3/kv/deleterange',
	{ key => b64($binary), range_end => b64("${binary}3") });
is($body->{deleted}, 2, 'the range is deleted');
my $message = $watch->next;
is(join(',', map { unb64($_->{kv}{key}) eq $binary . unb64($_->{prev_kv}{value}) ? 'ok' : 'wrong' }
		  @{ $message->{result}{events} }), 'ok,ok', 'the watch sees both keys');
$watch->close;

# A client limited to a long prefix, whose lease carries that prefix.
my $app = client($follower, 'app', 'p');
(undef, $body) = $app->call('/v3/lease/grant', { TTL => 3600 });
my $lease = $body->{ID};
like($lease, qr/^[1-9]\d*$/, 'it is granted a lease');
ok($app->put("${app_prefix}a", 'leased', lease => $lease), 'and attaches a key');
ok(!$app->put('/app/other', 'x'), 'it cannot write outside');

# A node that was away gets the keys in a snapshot, and their history with it.
$cluster->stop_node($follower);
$revision = $cluster->sql_ok($leader, 'SELECT pgraft.kv_revision()');
is($cluster->put($leader, 'long/' . 'y' x 995, 'missed'), 't', 'a key is written without it');
is($cluster->fill($leader, 'fill', 250), 250, 'enough writes for a snapshot');
my $position = $cluster->log_position($follower);
$cluster->start_node($follower);
ok($cluster->wait_logged($follower, qr/installed snapshot at index/, $position),
	'the node starts from a snapshot');
ok($cluster->wait_identical, 'all nodes have the same store');
is(lengths($follower, 'long/'), "1000=missed,$limit=longest", 'with the long keys');
is( $cluster->sql(
		$follower,
		"SELECT length(key) || '=' || value FROM pgraft.kv_watch_prefix('long/', $revision)"),
	'1000=missed',
	'a watch on it finds the write it missed');

# What was saved is read again, after a shutdown and after a crash.
foreach my $mode ('fast', 'immediate')
{
	$cluster->stop_node($_, $mode) foreach $cluster->nodes;
	$cluster->start_node($_) foreach $cluster->nodes;
	$leader = $cluster->wait_leader;
	ok(ready($_), "$mode: node$_ is ready") foreach $cluster->nodes;
	ok($cluster->wait_identical, "$mode: all nodes have the same store");
	foreach my $n ($cluster->nodes)
	{
		is(lengths($n, 'long/'), "1000=missed,$limit=longest", "$mode: node$n has the long keys");
		ok(!$cluster->logged($n, qr/kv_store\.dat" is not/), "$mode: node$n could read its file");
	}
}

($follower) = $cluster->others($leader);
$app = client($follower, 'app', 'p');
(undef, $body) = $app->call('/v3/lease/timetolive', { ID => $lease, keys => JSON::PP::true });
is(unb64($body->{keys}[0] || ''), "${app_prefix}a", 'the lease still has its key');
($status) = $app->call('/v3/lease/revoke', { ID => $lease });
is($status, 200, 'the client can revoke it');
ok(!defined $app->get("${app_prefix}a"), 'which deletes the key');

done_testing();
