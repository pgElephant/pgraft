
# Little dynamic shared memory, as in a container with the default /dev/shm:
# writes that need more are refused, reads and deletes work, and the node comes
# back after a restart.  See PgraftSmallShm for what this needs.

use strict;
use warnings FATAL => 'all';

use EtcdClient qw(b64);
use PgraftCluster qw(wait_until);
use PgraftSmallShm qw(confine take give_back);
use PostgreSQL::Test::Cluster;
use PostgreSQL::Test::Utils;
use Test::More;

my $refused = qr/not enough dynamic shared memory/;

my $port = PostgreSQL::Test::Cluster::get_free_port();
my $cluster = PgraftCluster->new(
	nodes => 1,
	conf => {
		'pgraft.listen_client_urls' => "http://127.0.0.1:$port",
		'pgraft.advertise_client_urls' => "http://127.0.0.1:$port",
		'pgraft.write_timeout' => 10000 });
confine($cluster, 1);
$cluster->start;
$cluster->wait_leader;
my $client = EtcdClient->new(port => $port);
ok(wait_until('the client port to take writes', sub { $client->can_write }),
	'the client port takes writes');

# Keys until there is no more room.
sub fill_up
{
	my ($prefix) = @_;
	my $n = 0;
	while ($n < 100)
	{
		my ($status, $out, $err) = $cluster->try_sql(1,
			"SELECT pgraft.kv_put('$prefix$n', repeat('x', 1000000))");
		return ($n, $err) if $status != 0 || $out ne 't';
		$n++;
	}
	return ($n, '');
}

my $keys = q{SELECT count(*) FROM pgraft.kv_get_prefix('')};
my $retrying = 'SELECT retry_index IS NOT NULL FROM pgraft.apply_queue_status';

my ($count, $why) = fill_up('big');
cmp_ok($count, '>=', 20, "the store took $count values of 1 MB");
like($why, $refused, 'a write is refused when shared memory has run out');
is($client->put('client', 'x' x 1000000), '', 'and so is one of a client');
my ($status, $body) = $client->call('/v3/kv/put',
	{ key => b64('client'), value => b64('x' x 1000000) });
is($body->{code}, 8, 'as when the store is full');
is($cluster->sql_ok(1, $retrying), 'f', 'no committed entry waits for memory');
is($cluster->sql_ok(1, $keys), $count, 'reads work');

# Small ones, down to the last bit.
my $small_keys = $cluster->sql(1, q{
DO $$
BEGIN
  FOR i IN 1 .. 3000 LOOP
    PERFORM pgraft.kv_put('small' || i, repeat('y', 20000));
  END LOOP;
EXCEPTION WHEN out_of_memory THEN NULL;
END $$;
SELECT count(*) FROM pgraft.kv_get_prefix('small')});
cmp_ok($small_keys, '<', 3000, "small values are refused in the end, after $small_keys");
is($cluster->sql_ok(1, $retrying), 'f', 'still no committed entry waits');
$count += $small_keys;

# A transaction whose answer does not fit.
is( $cluster->sql_ok(1, q{
SELECT r->'succeeded', r->'responses'->1->'count'
  FROM pgraft.kv_txn('{"success": [{"op": "delete", "key": "big0"},
	{"op": "range", "key": "", "from_key": true, "count_only": true}]}') AS r}),
	'true|' . ($count - 1),
	'a transaction that only deletes and reads works');
$count--;
($status, my $out, my $err) = $cluster->try_sql(1, q{
SELECT pgraft.kv_txn('{"success": [{"op": "delete", "key": "big1"},
	{"op": "range", "key": "", "from_key": true}]}') IS NULL});
like($err, qr/the transaction was applied, but its result is too large/,
	'a transaction whose answer does not fit is reported as applied');
is($out, 't', 'without a result');
$count--;
is($cluster->sql_ok(1, q{SELECT succeeded FROM pgraft.kv_delete_if('big2',
	(SELECT mod_revision FROM pgraft.kv_get_entry('big2')))}),
	't', 'kv_delete_if() reports its outcome');
$count--;

# The node comes back with what it had.
$cluster->stop_node(1);
my $position = $cluster->log_position(1);
$cluster->start_node(1);
$cluster->wait_leader;
is($cluster->sql_ok(1, $keys), $count, 'every key is there after a restart');
ok( !$cluster->logged(1, qr/background worker "pgraft" .* exited/, $position),
	'the worker did not have to start twice');

# Deletes free memory, once the history has been compacted, which happens
# without being asked.
ok($cluster->sql_ok(1, "SELECT pgraft.kv_delete('big$_')"), "big$_ is deleted")
  foreach 3 .. 6;
($status, $body) = $client->call('/v3/kv/deleterange',
	{ key => b64("\0"), range_end => b64("\0") });
is($status, 200, 'a client deletes everything');
ok( wait_until(
		'writes to work again',
		sub { ($cluster->try_sql(1, "SELECT pgraft.kv_put('again', repeat('z', 1000000))"))[1] eq 't' }),
	'there is room again');
is($cluster->sql_ok(1, $keys), 1, 'only the new key is there');

# Far more changes than there is memory for: the history makes room.
is( $cluster->sql_ok(1, q{
SELECT count(*) FROM generate_series(1, 300) AS i
 WHERE pgraft.kv_put('again', repeat(chr(97 + i % 26), 400000))}),
	300, 'one key can be written again and again');
is($cluster->sql_ok(1, $retrying), 'f', 'no entry waits');

# A history that no longer fits when the node starts.
$cluster->sql_ok(1, q{SELECT count(pgraft.kv_put('kept' || i, repeat('k', 1000000)))
  FROM generate_series(1, 8) AS i});
$cluster->sql_ok(1, q{SELECT count(pgraft.kv_put('again', repeat('a', 500000)))
  FROM generate_series(1, 30) AS i});
my $before = $cluster->digest(1);
$cluster->stop_node(1);
take(42);
$position = $cluster->log_position(1);
$cluster->start_node(1);
$cluster->wait_leader;
is($cluster->digest(1), $before, 'the node starts with all keys');
ok($cluster->logged(1, qr/could not restore the history/, $position),
	'and without its history');
ok( !$cluster->logged(1, qr/background worker "pgraft" .* exited/, $position),
	'the worker did not have to start twice');

# Not even the keys fit.  The node starts as soon as they do.
$cluster->stop_node(1);
take(58);
$position = $cluster->log_position(1);
$cluster->start_node(1);
ok( $cluster->wait_logged(1, qr/out of shared memory reading the key\/value store.*out of shared memory reading/s, $position),
	'the node says why it cannot start');
give_back();
ok(wait_until('the worker to start', sub { $cluster->is_leader(1) }),
	'it starts when there is memory');
is($cluster->digest(1), $before, 'with all keys');
$cluster->pg(1)->stop;

done_testing();
