
# New nodes join a cluster that has nothing to write.  The log no longer
# reaches back to the start, and the last snapshot of every node is older than
# the change that adds the new one, so the leader has to take a new snapshot
# although none is due.

use strict;
use warnings FATAL => 'all';

use PgraftCluster qw(wait_until);
use Test::More;

my $new_snapshot = qr/taking a new snapshot at index/;
my $not_a_member = qr/attempted to restore snapshot but it is not in the ConfState/;

my $cluster = PgraftCluster->new(
	nodes => 3,
	conf => {
		'pgraft.snapshot_count' => 100,
		'pgraft.max_log_entries' => 10
	});
$cluster->start_node($_) foreach 1 .. 3;
$cluster->add_node($_) foreach 4, 5;

# About 50 entries short of the next snapshot when it ends.
my $leader = $cluster->wait_leader(1 .. 3);
is($cluster->fill($leader, 'early', 250), 250, 'enough writes for a snapshot');
ok($cluster->wait_logged($_, qr/compacted log to/), "node$_ compacts its log")
  foreach 1 .. 3;
ok($cluster->wait_identical(1 .. 3), 'all nodes have the writes');

# A learner is added, and leadership moves before it is started.  The new
# leader took its last snapshot as a follower.
ok($cluster->add_learner(4), 'node4 is added as a learner');
ok($cluster->wait_members($_, '1=voter,2=voter,3=voter,4=learner'),
	"node$_ lists it")
  foreach 1 .. 3;
my ($next) = $cluster->others($leader, 4, 5);
ok( wait_until(
		"node$next to lead",
		sub {
			my $on = $cluster->claimed_leader(1 .. 3) or return;
			return 1 if $on == $next;
			$cluster->sql($on, "SELECT pgraft.transfer_leadership($next)");
			return;
		}),
	"leadership moves to node$next");
$leader = $cluster->wait_leader(1 .. 3);

my $position = $cluster->log_position($leader);
$cluster->start_node(4);
ok($cluster->wait_logged($leader, $new_snapshot, $position),
	'the leader takes a new snapshot for the learner');
ok($cluster->wait_logged(4, qr/installed snapshot at index/),
	'the learner starts from a snapshot');
ok($cluster->wait_caught_up(4, 1 .. 3), 'it catches up without a write');
is(join(' ', $cluster->missing(4, map { "early_$_" } 1 .. 250)),
	'', 'it has what was written before it came');

# The same for a voter.  The snapshot taken for the learner does not list it.
$leader = $cluster->wait_leader(1 .. 4);
$position = $cluster->log_position($leader);
$cluster->start_node(5);
ok($cluster->add_voter(5), 'node5 is added as a voter');
ok($cluster->wait_logged($leader, $new_snapshot, $position),
	'the leader takes a new snapshot for the voter');
ok($cluster->wait_logged(5, qr/installed snapshot at index/),
	'the voter starts from a snapshot');
ok($cluster->wait_caught_up(5, 1 .. 4), 'it catches up without a write');
is(join(' ', $cluster->missing(5, map { "early_$_" } 1 .. 250)),
	'', 'it has what was written before it came');

ok( $cluster->wait_members(
		$_, '1=voter,2=voter,3=voter,4=learner,5=voter'),
	"node$_ lists all members")
  foreach 1 .. 5;
ok(!$cluster->logged($_, $not_a_member),
	"node$_ was sent no snapshot that does not list it")
  foreach 4, 5;

$leader = $cluster->wait_leader;
is($cluster->fill($leader, 'late', 20), 20, 'writes succeed');
ok($cluster->wait_identical, 'all nodes have the same store');

done_testing();
