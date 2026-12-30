
# More sessions write over SQL than the command queue has room for, which is
# 100.  They wait for their turn instead of failing.

use strict;
use warnings FATAL => 'all';

use PgraftCluster qw(wait_until);
use PostgreSQL::Test::Utils;
use Test::More;

my $sessions = 180;
my $writes = 5;

my $cluster = PgraftCluster->new(nodes => 1);
$cluster->set_conf(1, 'max_connections' => $sessions + 20);
$cluster->set_conf(1, 'pgraft.write_timeout' => '120s');
$cluster->start;
$cluster->wait_leader;
my $pg = $cluster->pg(1);

# A write that is not confirmed divides by zero, and the session then ends
# with an error.
my $script = $pg->basedir . '/write.sql';
append_to_file($script, <<'END');
\set i :i + 1
SELECT 1 / coalesce(pgraft.kv_put('s' || :client_id || '/' || :i, 'v')::int, 0);
END

sub pgbench
{
	my ($clients, $count) = @_;
	return ('pgbench', '-n', '-h', $pg->host, '-p', $pg->port, '-c', $clients,
		'-j', 4, '-t', $count, '-D', 'i=0', '-f', $script, 'postgres');
}

sub queued
{
	return $cluster->sql_ok(1,
		'SELECT command_queue_depth FROM pgraft.apply_queue_status');
}

command_ok([ pgbench($sessions, $writes) ],
	"$sessions sessions write at the same time");
is( $cluster->sql_ok(1, q{SELECT count(*) FROM pgraft.kv_get_prefix('s')}),
	$sessions * $writes, 'every write was made');
is( $cluster->sql_ok(1, qq{
SELECT count(*) FROM generate_series(0, $sessions - 1) c,
  LATERAL (SELECT array_agg(mod_revision ORDER BY i) AS made,
                  array_agg(mod_revision ORDER BY mod_revision) AS sorted
             FROM generate_series(1, $writes) i,
                  pgraft.kv_get_entry('s' || c || '/' || i)) r
 WHERE made = sorted}),
	$sessions, 'the writes of each session are in order');

# With the worker held up the queue stays full.
$cluster->sql_ok(1, q{SELECT pgraft.kv_delete_prefix('s')});
my $worker = $cluster->worker_pid(1);
kill 'STOP', $worker or die "could not stop the worker: $!";
my $bench = PgraftCluster::spawn(sub {
	PostgreSQL::Test::Utils::run_log([ pgbench(120, 1) ]) or die "pgbench failed\n";
});
my $full = wait_until('a full queue', sub { queued() == 100 });

my ($status, $out, $err) = $cluster->try_sql(1,
	q{SET pgraft.write_timeout = '500ms'; SELECT pgraft.kv_put('late', 'v')});
my ($transfer_status, undef, $transfer_err) = $cluster->try_sql(1,
	q{SET pgraft.write_timeout = '500ms'; SELECT pgraft.transfer_leadership()});
my ($cancel_status, undef, $cancel_err) = $cluster->try_sql(1,
	q{SET statement_timeout = '500ms'; SELECT pgraft.kv_put('cancelled', 'v')});
kill 'CONT', $worker;

ok($full, 'the queue is full');
isnt($status, 0, 'a write gives up after pgraft.write_timeout');
like($err, qr/ERROR:  pgraft: the command queue is full.*was not made/s,
	'the error says why, and that the write was not made');
isnt($transfer_status, 0, 'so does a transfer of the leadership');
like($transfer_err, qr/ERROR:  pgraft: the command queue is full/, 'with the same error');
isnt($cancel_status, 0, 'a write that waits for room can be cancelled');
like($cancel_err, qr/canceling statement due to statement timeout/, 'with the usual error');
unlike($cancel_err, qr/may still take effect/, 'which does not say that it may be made');

ok(PgraftCluster::reap($bench), 'the other sessions end');
is($cluster->sql_ok(1, q{SELECT count(*) FROM pgraft.kv_get_prefix('s')}),
	120, 'the writes that were queued or waited were made');
is($cluster->sql_ok(1, q{SELECT pgraft.kv_exists('late'), pgraft.kv_exists('cancelled')}),
	'f|f', 'those that gave up were not');
is(queued(), 0, 'the queue is empty');
ok($cluster->put(1, 'after', 'v'), 'and takes writes');

$pg->stop;
done_testing();
