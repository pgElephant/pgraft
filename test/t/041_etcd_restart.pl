# The etcd API after a restart: a member serves no reads before it has caught
# up with the cluster, and a watch can start at the current revision although
# the history was dropped.

use strict;
use warnings FATAL => 'all';

use EtcdClient qw(b64 unb64);
use PgraftCluster qw(wait_until holds_for);
use PostgreSQL::Test::Cluster;
use PostgreSQL::Test::Utils;
use Test::More;

my $cluster = PgraftCluster->new(nodes => 3, proxy => 1);
my %client;

foreach my $n ($cluster->nodes)
{
	my $port = PostgreSQL::Test::Cluster::get_free_port();
	$cluster->set_conf($n, 'pgraft.listen_client_urls' => "http://127.0.0.1:$port");
	$client{$n} = EtcdClient->new(port => $port);
}

my %serializable = (serializable => JSON::PP::true);

sub answers
{
	my ($n) = @_;
	return ($client{$n}->call('/version'))[0] == 200;
}

sub healthy
{
	my ($n) = @_;
	return ($client{$n}->call('/health'))[0] == 200;
}

$cluster->start;
$cluster->wait_leader;
ok(wait_until("node$_ to be ready", sub { healthy($_) && $client{$_}->can_write }), "node$_ is ready")
  foreach $cluster->nodes;

# A member comes back with an old store and does not reach the others.
my $leader = $cluster->wait_leader;
my ($stale, $other) = $cluster->others($leader);
ok($client{$leader}->put('leader', 'old'), 'first value');
ok($cluster->wait_value($stale, 'leader', 'old'), 'it is on every node');
$cluster->stop_node($stale);
ok($client{$other}->put('leader', 'new'), 'second value, while one member is down');

$cluster->proxy->isolate($stale);
$cluster->start_node($stale);
ok(wait_until('the client port to open', sub { answers($stale) }), 'the member answers /version');
my ($status, $body);
ok( holds_for(
		3,
		sub {
			($status, $body) =
			  $client{$stale}->call('/v3/kv/range', { key => b64('leader'), %serializable });
			return $status == 503 && $body->{code} == 14 && !healthy($stale);
		}),
	'it refuses serializable reads and is not healthy');
diag("status $status: ", explain($body)) if $status != 503;
my $watch = $client{$stale}->watch({ key => b64('leader') });
is($watch->status, 503, 'it refuses a watch');
$watch->close;

$cluster->proxy->heal_all;
ok( wait_until(
		'the member to serve reads',
		sub {
			($status, $body) =
			  $client{$stale}->call('/v3/kv/range', { key => b64('leader'), %serializable });
			return $status == 200;
		}),
	'it catches up without a write');
is(unb64($body->{kvs}[0]{value}), 'new', 'and its first answer is the latest value');
ok(wait_until('the member to be healthy', sub { healthy($stale) }), 'it is healthy again');

# Once it has caught up it goes on without a leader, as etcd does.
$cluster->proxy->isolate($stale);
ok( holds_for(3, sub { ($client{$stale}->get('leader', %serializable) || '') eq 'new' }),
	'a member cut off later goes on serving serializable reads');
$cluster->proxy->heal_all;
$cluster->wait_leader;

# The whole cluster restarts, and nobody writes.
my $revision = $cluster->sql_ok($leader, 'SELECT pgraft.kv_revision()');
$cluster->restart_nodes($cluster->nodes);
$cluster->wait_leader;
foreach my $n ($cluster->nodes)
{
	ok(wait_until("node$n to serve reads", sub { ($client{$n}->get('leader', %serializable) || '') eq 'new' }),
		"node$n serves reads after a restart of all nodes");
}
is($cluster->sql_ok($leader, 'SELECT pgraft.kv_revision()'), $revision, 'no write was needed');

# Take the history out of a node's saved store, which leaves an image like
# those written before there was a history.
sub crc32c
{
	my ($data) = @_;
	my @table;
	foreach my $i (0 .. 255)
	{
		my $c = $i;
		$c = $c & 1 ? ($c >> 1) ^ 0x82F63B78 : $c >> 1 foreach 1 .. 8;
		push @table, $c;
	}
	my $crc = 0xFFFFFFFF;
	$crc = $table[ ($crc ^ $_) & 0xFF ] ^ ($crc >> 8) foreach unpack 'C*', $data;
	return $crc ^ 0xFFFFFFFF;
}

sub drop_history
{
	my ($n) = @_;
	my $path = $cluster->raft_dir($n) . '/kv_store.dat';
	my $image = slurp_file($path);

	# The header is four 32-bit and fifteen 64-bit numbers.  The checksum
	# follows the last section, which is the history.
	my @header = unpack 'L4 q15', $image;
	is(length($image),
		$header[2] + $header[5] + $header[13] + $header[15] + 4,
		'the saved store has the expected layout');
	substr($image, -4 - $header[15]) = '';
	@header[ 14 .. 16 ] = (0, 0, 0);
	substr($image, 0, $header[2]) = pack 'L4 q15', @header;
	open my $file, '>:raw', $path or die "could not open $path: $!";
	print $file $image . pack('L', crc32c($image));
	close $file or die "could not write $path: $!";
	return;
}

my $n = $stale;
$client{$n}->put('w/a', 1);
$client{$n}->put('w/b', 2);
$cluster->wait_identical;
$cluster->stop_node($n);
drop_history($n);
$cluster->start_node($n);
ok(wait_until("node$n to be ready", sub { healthy($n) }), "node$n runs without its history");
is($client{$n}->get('w/b'), 2, 'its store is complete');

# What Patroni does: read everything, and watch from the revision of the read.
($status, $body) =
  $client{$n}->call('/v3/kv/range', { key => b64('w/'), range_end => b64('w0'), %serializable });
$revision = $body->{header}{revision};
my %from = (key => b64('w/'), range_end => b64('w0'));
$watch = $client{$n}->watch({ %from, start_revision => $revision });
ok($watch->next->{result}{created}, 'a watch from the current revision is confirmed');
my $message = $watch->next;
ok(!$message->{result}{canceled}, 'and not canceled');
is(unb64($message->{result}{events}[0]{kv}{value} || ''), 2, 'it gets the put of that revision');
is(scalar @{ $message->{result}{events} || [] }, 1, 'and nothing older');

my $old = $client{$n}->watch({ %from, start_revision => $revision - 1 });
ok($old->next->{result}{created}, 'a watch from the revision before is confirmed');
$message = $old->next;
ok($message->{result}{canceled}, 'and canceled');
is($message->{result}{compact_revision}, $revision + 1, 'with the oldest revision there is');
$old->close;

ok($client{$other}->put('w/c', 3), 'a write on another member');
$message = $watch->next;
is(join(',', map { unb64($_->{kv}{value}) } @{ $message->{result}{events} || [] }),
	3, 'the watch gets it once');
ok(!defined $watch->next(1), 'and nothing else');
$watch->close;

done_testing();
