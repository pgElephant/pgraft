
# What the status functions report on a cluster of several nodes, and right
# after a restart.

use strict;
use warnings FATAL => 'all';

use PgraftCluster qw(wait_until);
use Test::More;

my $cluster = PgraftCluster->new(nodes => 3);
$cluster->start_node($_) foreach 1 .. 3;
my $leader = $cluster->wait_leader;

# The counters of get_cluster_status().
ok( wait_until(
		'the counters to move',
		sub {
			my $out = $cluster->sql($leader,
				    'SELECT messages_processed > heartbeats_sent, heartbeats_sent > 0, '
				  . 'elections_triggered > 0 FROM pgraft.get_cluster_status()');
			return defined $out && $out eq 't|t|t';
		}),
	'the leader counts messages, heartbeats and its election');
foreach my $n ($cluster->others($leader))
{
	ok( wait_until(
			"messages on node$n",
			sub {
				my $out = $cluster->sql($n,
					'SELECT messages_processed > 0 FROM pgraft.get_cluster_status()');
				return defined $out && $out eq 't';
			}),
		"node$n counts messages");
}

# The applied index is known before anything is applied again.
is($cluster->put($leader, 'key', 'value'), 't', 'a write succeeds');
ok($cluster->wait_identical(1 .. 3), 'all nodes have it');
$cluster->restart_nodes(1 .. 3);
$cluster->wait_leader;
foreach my $n (1 .. 3)
{
	is( $cluster->sql_ok(
			$n,
			'SELECT pgraft.get_applied_index() > 0, '
			  . 'pgraft.get_applied_index() = last_applied_index FROM pgraft.kv_get_stats()'),
		't|t',
		"node$n knows its applied index after a restart");
}

# More than 16 members.
$leader = $cluster->wait_leader;
foreach my $id (101 .. 114)
{
	ok( wait_until(
			"learner $id to be added",
			sub {
				my $on = $cluster->claimed_leader or return;
				my $out = $cluster->sql($on,
					"SELECT pgraft.add_learner($id, '127.0.0.1', 1024)");
				return defined $out && $out eq 't';
			}),
		"learner $id is added");
}
my $all = join ',', '1=voter,2=voter,3=voter', map { "$_=learner" } 101 .. 114;
ok($cluster->wait_members($_, $all), "node$_ lists all 17 members")
  foreach 1 .. 3;

# The queue shows what is waiting.  Its 100 slots have held log entries before,
# which must not show in the key/value command that comes next.
$leader = $cluster->wait_leader;
is( $cluster->sql_ok(
		$leader,
		"SELECT count(*) FROM generate_series(1, 100) AS i "
		  . "WHERE pgraft.log_append(i, 'old')"),
	'100',
	'100 log entries are appended');
is($cluster->sql_ok($leader, 'SELECT count(*) FROM pgraft.get_queue_status()'),
	'0', 'no processed command is in the queue');

my $worker = $cluster->worker_pid($leader);
kill 'STOP', $worker or die "could not stop the worker: $!";
my ($status, $queue) = $cluster->try_sql(
	$leader, q{
SET client_min_messages = error;
SET pgraft.write_timeout = 200;
SELECT pgraft.kv_put('waiting', 'v') IS NULL;
SELECT pgraft.log_append(1, 'new') IS NULL;
SELECT cmd_position, command_type, log_data FROM pgraft.get_queue_status();
});
kill 'CONT', $worker;
is($status, 0, 'the queue can be read while the worker is stopped');
is($queue, "t\nt\n0|8|\n1|4|new", 'both commands wait, in order, with their own data');

done_testing();
