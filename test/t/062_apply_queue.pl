
# A restart that replays more raft entries than the apply queue has room for.
# Raft waits until there is room, which must not be reported as a loss.

use strict;
use warnings FATAL => 'all';

use PgraftCluster;
use PostgreSQL::Test::Utils;
use Test::More;

my $cluster = PgraftCluster->new(nodes => 1);
$cluster->start;
$cluster->wait_leader;

# The queue has room for 1000 entries.
is($cluster->fill(1, 'k', 1500), 1500, 'writes before the restart');

# The log has not been compacted, so raft reads all of it again to get at the
# members that it lists.
my $position = $cluster->log_position(1);
$cluster->restart_nodes(1);
$cluster->wait_leader;

# The worker reports about once a minute.
ok($cluster->wait_logged(1, qr/apply queue was full on \d+ attempts/, $position),
	'the log says that raft waited for the queue');
ok(!$cluster->logged(1, qr/(?:dropped|skipped) \d+ committed entries/, $position),
	'the log does not say that entries were dropped');
is( $cluster->sql_ok(1, q{
SELECT entries_enqueued > 1000, entries_enqueued - entries_dequeued,
       dropped_queue_full, dropped_too_large, dropped_no_worker
  FROM pgraft.apply_queue_status}),
	't|0|0|0|0',
	'every entry went through the queue and none is counted as dropped');
is($cluster->sql_ok(1, q{SELECT count(*) FROM pgraft.kv_get_prefix('k_')}),
	1500, 'every key is there');

$cluster->pg(1)->stop;
done_testing();
