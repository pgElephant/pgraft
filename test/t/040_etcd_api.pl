# The etcd API of the client port on three nodes: every request through every
# member, watches, leases, clients with limits, a change of leader, and no
# majority.

use strict;
use warnings FATAL => 'all';

use EtcdClient qw(b64 unb64 prefix_end);
use PgraftCluster qw(wait_until);
use PostgreSQL::Test::Cluster;
use PostgreSQL::Test::Utils;
use Test::More;
use Time::HiRes qw(sleep time);

my $request_timeout = 5;    # seconds

my $cluster = PgraftCluster->new(nodes => 3);
my $dir = PostgreSQL::Test::Utils::tempdir();

sub private_file
{
	my ($name, $content) = @_;
	my $path = "$dir/$name";
	append_to_file($path, $content);
	chmod 0600, $path or die "chmod: $!";
	return $path;
}
my $passwords =
  private_file('passwords', "admin:a\nreader:r\napp:p\n");
my $access = private_file('access', "reader:read\napp:full:app/\n");

my %port;
foreach my $n ($cluster->nodes)
{
	$port{$n} = PostgreSQL::Test::Cluster::get_free_port();
	$cluster->set_conf(
		$n,
		'pgraft.listen_client_urls' => "http://127.0.0.1:$port{$n}",
		'pgraft.client_api_password_file' => $passwords,
		'pgraft.client_api_access_file' => $access,
		'pgraft.client_api_request_timeout' => $request_timeout * 1000);
}

sub client
{
	my ($n, $user, $password) = @_;
	return EtcdClient->new(
		port => $port{$n},
		user => $user || 'admin',
		password => $password || 'a');
}

sub ready
{
	my ($n) = @_;
	return wait_until("node$n to be healthy",
		sub {
			# Writes are refused until the leader has heard from every member.
			return (client($n)->call('/health'))[0] == 200
			  && client($n)->can_write;
		});
}

$cluster->start;
my $leader = $cluster->wait_leader;
my ($follower, $third) = $cluster->others($leader);
ok(ready($_), "node$_ is healthy") foreach $cluster->nodes;

# Everything through every member.  What one has acknowledged all of them see.
foreach my $n ($cluster->nodes)
{
	my $c = client($n);
	my $who = $n == $leader ? 'the leader' : "follower node$n";
	my ($status, $body);

	ok($c->put("k$n/a", "from $n"), "put through $who");
	ok($c->put("k$n/\x00\xff", "\x00\xfe"), "put of bytes through $who");
	foreach my $other ($cluster->nodes)
	{
		is(client($other)->get("k$n/a"), "from $n",
			"node$other sees it at once");
		is(client($other)->get("k$n/\x00\xff"),
			"\x00\xfe", "node$other sees the bytes");
	}

	($status, $body) = $c->call('/v3/kv/range',
		{ key => b64("k$n/"), range_end => b64(prefix_end("k$n/")) });
	is($status, 200, "range through $who");
	is($body->{count}, 2, 'it counts the keys with the prefix');
	is(join(',', map { unb64($_->{key}) } @{ $body->{kvs} }),
		"k$n/\x00\xff,k$n/a", 'in byte order');
	like($body->{header}{revision}, qr/^\d+$/, 'the header has a revision');
	is($body->{header}{member_id}, $n, 'and the member that answered');

	($status, $body) = $c->call(
		'/v3/kv/txn',
		{
			compare => [ { key => b64("k$n/a"), target => 'VALUE', value => b64('x') } ],
			success => [],
			failure => [ {
					request_txn => {
						compare => [ { key => b64("k$n/b"), target => 'CREATE', create_revision => '0' } ],
						success => [
							{ request_put => { key => b64("k$n/b"), value => b64('nested') } },
							{ request_range => { key => b64("k$n/b") } }
						]
					} } ]
		});
	is($status, 200, "nested transaction through $who");
	ok(!$body->{succeeded}, 'the outer compare fails');
	my $nested = $body->{responses}[0]{response_txn};
	ok($nested->{succeeded}, 'the nested one holds');
	is(unb64($nested->{responses}[1]{response_range}{kvs}[0]{value}),
		'nested', 'it sees its own put');

	($status, $body) = $c->call('/v3/kv/deleterange',
		{ key => b64("k$n/"), range_end => b64(prefix_end("k$n/")), prev_kv => JSON::PP::true });
	is($body->{deleted}, 3, "delete of a prefix through $who");
	is(scalar @{ $body->{prev_kvs} || [] }, 3, 'with what was deleted');

	($status, $body) = $c->call('/v3beta/cluster/member/list', {});
	is(join(',', sort map { $_->{name} } @{ $body->{members} }),
		'node1,node2,node3', "$who lists the members");
	ok( wait_until(
			"$who to know the client URLs",
			sub {
				($status, $body) = $c->call('/v3/cluster/member/list', {});
				my @urls = sort map { @{ $_->{clientURLs} || [] } } @{ $body->{members} };
				return "@urls" eq
				  join(' ', sort map { "http://127.0.0.1:$_" } values %port);
			}),
		"$who has the client URLs of all members");

	($status, $body) = $c->call('/v3/maintenance/status', {});
	is($body->{leader}, $leader, "$who names the leader");
}
my %cluster_ids;
foreach my $n ($cluster->nodes)
{
	my (undef, $body) = client($n)->call('/v3/kv/range', { key => b64('x') });
	$cluster_ids{ $body->{header}{cluster_id} || 'none' } = 1;
}
is(scalar keys %cluster_ids, 1, 'all members have the same cluster ID');
is((keys %cluster_ids)[0], $cluster->sql_ok($leader, 'SELECT pgraft.get_cluster_id()'),
	'which is the one SQL shows');

# Characters that JSON in HTML would escape take no more room than others: this
# value is a third of pgraft.max_request_bytes.
my $markup = '<a>&</a>' x 60_000;
ok(client($follower)->put('markup', $markup), 'put of a large value of markup');
ok((client($third)->get('markup') // '') eq $markup, 'another member has it');

# An answer of more than 128 MB is refused, by the member that was asked alone,
# and the error says whether the request took effect.
ok(client($third)->put('large', 'x' x 1_100_000), 'a large value');
my @reads = ({ request_range => { key => b64('large') } }) x 127;
my ($too_large, $said) = client($follower)->call('/v3/kv/txn',
	{ success => [ { request_put => { key => b64('marker'), value => b64('1') } }, @reads ] });
is("$too_large $said->{code}", '429 8', 'a transaction that returns too much');
like($said->{message}, qr/^pgraft: the request was carried out as revision \d+, but its result is larger than 128 MB$/,
	'the error says that it was carried out');
is(client($_)->get('marker'), 1, "node$_ has applied it") foreach $cluster->nodes;
($too_large, $said) = client($follower)->call('/v3/kv/txn', { success => [ @reads, $reads[0] ] });
is($said->{message}, 'pgraft: the request changed nothing, and its result is larger than 128 MB',
	'or that it changed nothing');
($too_large) = client($follower)->call('/v3/kv/txn', { success => [ @reads[0 .. 9] ] });
is($too_large, 200, 'a smaller one is answered');

# Watches: on a follower, of changes made on another one.
my $watch = client($follower)->watch(
	{ key => b64('w/'), range_end => b64(prefix_end('w/')), prev_kv => JSON::PP::true });
ok($watch->next->{result}{created}, 'a watch is confirmed');
ok(client($third)->put('w/a', $_), "put of $_") foreach 1, 2;
client($leader)->call('/v3/kv/deleterange', { key => b64('w/a') });
my @seen;
while (@seen < 3)
{
	my $message = $watch->next or last;
	push @seen, @{ $message->{result}{events} || [] };
}
is(join(' ', map { ($_->{type} || 'PUT') . ':' . unb64($_->{kv}{value} || '') } @seen),
	'PUT:1 PUT:2 DELETE:', 'the watch gets every change in order');
is(unb64($seen[2]{prev_kv}{value}), 2, 'and what was deleted');
$watch->close;

$watch = client($third)->watch(
	{ key => b64('w/a'), start_revision => $seen[1]{kv}{mod_revision}, filters => ['NOPUT'] });
ok($watch->next->{result}{created}, 'a watch from the past is confirmed');
my $message = $watch->next;
is(scalar @{ $message->{result}{events} }, 1, 'it gets what its filter lets through');
is($message->{result}{events}[0]{type}, 'DELETE', 'which is the delete');
$watch->close;

# Leases.
my (undef, $granted) = client($follower)->call('/v3/lease/grant', { TTL => 4 });
my $lease = $granted->{ID};
like($lease, qr/^[1-9]\d*$/, 'a lease granted through a follower has an ID');
ok(client($third)->put('l/a', 'x', lease => $lease), 'a key is attached to it');
my $kept_until = time() + 8;
my $kept = 1;
while (time() < $kept_until)
{
	my (undef, $body) = client($third)->call('/v3/lease/keepalive', { ID => $lease });
	$kept &&= ($body->{result}{TTL} || 0) == 4;
	sleep 0.5;
}
ok($kept, 'keepalives through a follower renew it');
is(client($leader)->get('l/a'), 'x', 'and it outlives its time to live');
my (undef, $left) = client($follower)->call('/v3/lease/timetolive',
	{ ID => $lease, keys => JSON::PP::true });
is(unb64($left->{keys}[0] || ''), 'l/a', 'the lease shows its key');
ok(wait_until('the lease to expire', sub { !defined client($follower)->get('l/a') }, 30),
	'without keepalives the key goes away');
my ($status, $body) = client($third)->call('/v3/lease/keepalive', { ID => $lease });
is($status, 200, 'a keepalive of a lease that is gone is answered');
ok(!exists $body->{result}{TTL}, 'without a time to live');
($status, $body) = client($third)->call('/v3/kv/put',
	{ key => b64('l/b'), value => b64('x'), lease => $lease });
is($body->{error}, 'etcdserver: requested lease not found', 'a put with it is refused');
is($body->{code}, 5, 'with code 5');

# What a client with a limit may not do, by whichever way it tries.
client($leader)->put('app/a', 1);
client($leader)->put('secret', 1);
(undef, $granted) = client($leader)->call('/v3/lease/grant', { TTL => 600 });
my $foreign = $granted->{ID};
client($leader)->put('secret/leased', 1, lease => $foreign);
my %nested_put = (
	failure => [ { request_txn => { failure => [ { request_put => { key => b64('secret'), value => b64('2') } } ] } } ]);
foreach my $n ($leader, $follower)
{
	my $reader = client($n, 'reader', 'r');
	my $app = client($n, 'app', 'p');

	is($reader->get('secret'), 1, "node$n: the reader reads");
	ok($app->put('app/b', $n), "node$n: the app writes below its prefix");
	my @denied = (
		[ 'put of a reader', $reader, '/v3/kv/put', { key => b64('app/a') } ],
		[ 'delete by a reader', $reader, '/v3/kv/deleterange', { key => b64('app/a') } ],
		[ 'nested put of a reader', $reader, '/v3/kv/txn', {%nested_put} ],
		[ 'grant to a reader', $reader, '/v3/lease/grant', { TTL => 5 } ],
		[ 'read outside', $app, '/v3/kv/range', { key => b64('secret') } ],
		[ 'range across the end', $app, '/v3/kv/range', { key => b64('app/'), range_end => b64("\0") } ],
		[ 'put outside', $app, '/v3/kv/put', { key => b64('secret'), value => b64('2'), prev_kv => JSON::PP::true } ],
		[ 'delete outside', $app, '/v3/kv/deleterange', { key => b64('a'), range_end => b64('z') } ],
		[ 'compare outside', $app, '/v3/kv/txn', { compare => [ { key => b64('secret'), target => 'VERSION', version => 1 } ] } ],
		[ 'nested put outside', $app, '/v3/kv/txn', {%nested_put} ],
		[ 'keys of a lease outside', $app, '/v3/lease/timetolive', { ID => $foreign, keys => JSON::PP::true } ],
		[ 'keepalive outside', $app, '/v3/lease/keepalive', { ID => $foreign } ],
		[ 'revoke outside', $app, '/v3/lease/revoke', { ID => $foreign } ]);
	foreach my $case (@denied)
	{
		my ($what, $client, $path, $request) = @$case;
		($status, $body) = $client->call($path, $request);
		is("$status " . ($body->{message} || $body->{error}{message} || ''),
			'403 etcdserver: permission denied', "node$n: $what is refused");
	}
	$watch = $app->watch({ key => b64('secret') });
	$message = $watch->next;
	ok($message->{result}{canceled}, "node$n: watch outside is refused");
	$watch->close;
	($status) = client($n, 'app', 'wrong')->call('/v3/kv/range', { key => b64('app/a') });
	is($status, 401, "node$n: a wrong password is refused");
}
is(client($leader)->get('secret'), 1, 'nothing was changed');
is(client($leader)->get('secret/leased'), 1, 'nor was the lease revoked');

# The leader goes away.  The others go on, and a watch on one of them too.
$watch = client($follower)->watch({ key => b64('f') });
$watch->next;
$cluster->stop_node($leader, 'immediate');
ok(wait_until('a write through the new leader', sub { client($follower)->put('f', 'after') }),
	'writes go on after the leader is gone');
$message = $watch->next;
is(unb64($message->{result}{events}[0]{kv}{value} || ''), 'after', 'and so does the watch');
$watch->close;
is(client($third)->get('f'), 'after', 'the other member sees the write');

# And another one: no majority.
$cluster->stop_node($third, 'immediate');
ok( wait_until(
		'the last node to notice',
		sub {
			my $start = time();
			($status, $body) = client($follower)->call('/v3/kv/put', { key => b64('q'), value => b64('1') });
			cmp_ok(time() - $start, '<', $request_timeout + 5,
				'a write without a majority is answered in time');
			return $status == 503 && $body->{message} eq 'etcdserver: no leader';
		}),
	'the answer is that there is no leader');
is($body->{code}, 14, 'which is code 14');
($status, $body) = client($follower)->call('/v3/kv/range', { key => b64('f') });
is($status, 503, 'a linearizable read is refused as well');
is(client($follower)->get('f', serializable => JSON::PP::true), 'after', 'a serializable one is not');

done_testing();
