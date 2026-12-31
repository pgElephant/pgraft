
# A start that replays more raft entries than the apply queue has room for.
# Raft waits until there is room, which must not be reported as a loss.

use strict;
use warnings FATAL => 'all';

use PgraftCluster qw(wait_until);
use Test::More;

my $cluster = PgraftCluster->new(nodes => 1);

# The queue has room for 1000 entries.
$cluster->prepare_log(3000, 'key', 100);
$cluster->start;
$cluster->wait_leader;

# The worker reports about once a minute.
ok($cluster->wait_logged(1, qr/apply queue was full on \d+ attempts/),
	'the log says that raft waited for the queue');
ok(!$cluster->logged(1, qr/(?:dropped|skipped) \d+ committed entries/),
	'the log does not say that entries were dropped');
ok( wait_until(
		'the queue to be empty',
		sub {
			$cluster->sql(1,
				'SELECT queue_depth FROM pgraft.apply_queue_status') eq '0';
		}),
	'the queue is empty');
is( $cluster->sql_ok(1, q{
SELECT entries_enqueued >= 3000, entries_enqueued - entries_dequeued,
       dropped_queue_full, dropped_too_large
  FROM pgraft.apply_queue_status}),
	't|0|0|0',
	'every entry went through the queue and none is counted as dropped');
like($cluster->digest(1), qr/^100:/, 'every key is there');

$cluster->pg(1)->stop;
done_testing();
