
# Membership changes whose session stops waiting while the background worker
# is busy.  The worker must not make them when it gets to them later.

use strict;
use warnings FATAL => 'all';

use PgraftCluster qw(wait_until);
use PostgreSQL::Test::Cluster;
use PostgreSQL::Test::Utils;
use Test::More;

my $cluster = PgraftCluster->new(nodes => 1);
$cluster->start;
$cluster->wait_leader;
my $port = PostgreSQL::Test::Cluster::get_free_port();

# A learner that never runs, to be removed or promoted.
ok($cluster->sql_ok(1, "SELECT pgraft.add_learner(2, '127.0.0.1', $port)") eq 't', 'a learner is added');
is($cluster->members(1), '1=voter,2=learner', 'the members at the start');

my $position = $cluster->log_position(1);
my $worker = $cluster->worker_pid(1);
kill 'STOP', $worker or die "could not stop the worker: $!";

my %result;
foreach my $call ("pgraft.add_learner(3, '127.0.0.1', $port)",
	'pgraft.promote_learner(2)', 'pgraft.remove_node(2)', 'pgraft.transfer_leadership()')
{
	$result{$call} =
	  [ $cluster->try_sql(1, "SET statement_timeout = '300ms'; SELECT $call") ];
}
my ($timeout_status, $timeout_out, $timeout_err) = $cluster->try_sql(1,
	q{SET pgraft.write_timeout = '300ms'; SELECT pgraft.remove_node(2)});

# A session that is terminated does not get to handle an error.
my $file = $PostgreSQL::Test::Utils::tmp_check . '/terminated';
my $session = PgraftCluster::spawn(sub {
	append_to_file($file,
		($cluster->try_sql(1, "SELECT pgraft.add_learner(4, '127.0.0.1', $port)"))[2]);
});
my $ended = wait_until(
	'a session to terminate',
	sub {
		($cluster->sql(1, q{
SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity
 WHERE query LIKE 'SELECT pgraft.%' AND pid <> pg_backend_pid()}) || 0) > 0;
	});
PgraftCluster::reap($session);
my $queued = $cluster->sql(1,
	'SELECT command_queue_depth FROM pgraft.apply_queue_status');
kill 'CONT', $worker;

foreach my $call (sort keys %result)
{
	my ($status, undef, $err) = @{ $result{$call} };
	isnt($status, 0, "$call is cancelled");
	like($err, qr/canceling statement due to statement timeout/, 'with the usual error');
	like($err, qr/it takes effect only if it has been begun/, 'that says what becomes of it')
	  unless $call =~ /transfer/;
}
is("$timeout_status|$timeout_out", '0|f', 'a change that times out in the queue is reported as failed');
like($timeout_err, qr/WARNING:  pgraft: the command was withdrawn/, 'with the reason');
ok($ended, 'a session is terminated');
like(slurp_file($file), qr/terminating connection due to administrator command/,
	'while it waited');
is($queued, 6, 'all of the commands were in the queue');

ok( wait_until(
		'the worker to take the commands',
		sub {
			($cluster->sql(1,
				'SELECT command_queue_depth FROM pgraft.apply_queue_status') || 0) eq '0';
		}),
	'the worker takes them');
is($cluster->sql_ok(1, q{
SELECT count(*) FROM pgraft.command_status
 WHERE status = 'failed' AND error_message LIKE 'the command was withdrawn%'}),
	6, 'and they are shown as withdrawn');
ok($cluster->logged(1, qr/pgraft: skipped command \d+ for node 4/, $position),
	'the server log says so too');
is($cluster->members(1), '1=voter,2=learner', 'the members are the same');
ok(!$cluster->logged(1, qr/applying configuration change/, $position),
	'and have been all the time');
is($cluster->sql_ok(1, "SELECT pgraft.remove_node(2)"),
	't', 'a change that is waited for is made');
is(scalar $cluster->put(1, 'after', 'v'), 't', 'and the node takes writes');

$cluster->pg(1)->stop;
done_testing();
