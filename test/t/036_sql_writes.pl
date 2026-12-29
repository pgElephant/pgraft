
# A write over SQL must not wait for a round of the background worker's main
# loop, which has a nap of 100 ms.  How long a write takes depends on the
# machine, so writes over the client port, which take the same way through
# raft and never had to wait for the nap, are the measure.

use strict;
use warnings FATAL => 'all';

use EtcdClient;
use PgraftCluster qw(wait_until);
use PostgreSQL::Test::Cluster;
use Test::More;
use Time::HiRes qw(time);

my $writes = 100;
my $nap = 0.1;

my $cluster = PgraftCluster->new(nodes => 1);
my $port = PostgreSQL::Test::Cluster::get_free_port();
$cluster->set_conf(1, 'pgraft.listen_client_urls' => "http://127.0.0.1:$port");
$cluster->start;
$cluster->wait_leader;
my $client = EtcdClient->new(port => $port);
ok(wait_until('writes over the client port', sub { $client->can_write }),
	'the node takes writes');

# Seconds for a number of writes one after the other.
sub over_http
{
	my $began = time;
	foreach my $i (1 .. $writes)
	{
		my ($status, $body) = $client->call('/v3/kv/put',
			{ key => EtcdClient::b64("http$i"), value => EtcdClient::b64('v') });
		die "write $i over the client port: $status " . join(" ", explain($body)) if $status != 200;
	}
	return time - $began;
}

sub over_sql
{
	my ($sql) = @_;
	my $began = time;
	is($cluster->sql_ok(1, $sql), $writes, 'every write over SQL is confirmed');
	return time - $began;
}

my $puts = "SELECT count(*) FROM generate_series(1, $writes) i WHERE pgraft.kv_put('sql' || i, i::text)";

# The faster of two runs each, as something else may disturb one.
my ($http) = sort { $a <=> $b } map { over_http() } 1 .. 2;
my ($sql) = sort { $a <=> $b } map { over_sql($puts) } 1 .. 2;
note(sprintf('%d writes: %.2f s over the client port, %.2f s over SQL', $writes, $http, $sql));
cmp_ok($sql, '<', $http + $writes * $nap / 2, 'writes over SQL do not wait for the nap');

# Commands of one session keep their order, and writes of both kinds at once
# are all confirmed.
is( $cluster->sql_ok(1, "SELECT string_agg(value, ',' ORDER BY mod_revision) = "
		  . "string_agg(i::text, ',' ORDER BY i) FROM generate_series(1, $writes) i, "
		  . "pgraft.kv_get_entry('sql' || i)"),
	't', 'the writes are in the order in which they were made');

my @writers = map { $cluster->start_writer("w$_") } 1 .. 4;
over_http();
ok($_->wait_more(20), 'a writer goes on beside the client port') foreach @writers;
ok($_->stop, 'it stops') foreach @writers;
$cluster->check_writer($_) foreach @writers;

# The latch of the worker is a new one after a restart of the worker.
$cluster->sql_ok(1, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE backend_type LIKE 'pgraft%'");
ok(wait_until('writes after a restart of the worker', sub { $client->can_write }),
	'the worker has been restarted');
$cluster->wait_leader;
($sql) = sort { $a <=> $b } map { over_sql($puts) } 1 .. 2;
cmp_ok($sql, '<', $http + $writes * $nap / 2, 'nor after a restart of the worker');

done_testing();
