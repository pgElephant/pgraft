
# New nodes join a cluster that has nothing to write.  The log no longer
# reaches back to the start, and the last snapshot of every node is older than
# the change that adds the new one, so the leader has to take a new snapshot
# although none is due.

use strict;
use warnings FATAL => 'all';

use PgraftCluster;
use Test::More;

my $new_snapshot = qr/taking a new snapshot at index/;
my $not_a_member = qr/attempted to restore snapshot but it is not in the ConfState/;

my $cluster =
  PgraftCluster->new(nodes => 3, conf => { 'pgraft.snapshot_count' => 100 });
$cluster->prepare_log(1150, 'early', 100);
$cluster->add_node($_) foreach 4, 5;
$cluster->start_node($_) foreach 1 .. 3;
my $leader = $cluster->wait_leader(1 .. 3);
ok($cluster->wait_logged($_, qr/compacted log to/), "node$_ compacts its log")
  foreach 1 .. 3;
ok($cluster->wait_identical(1 .. 3), 'all nodes have the writes');

# What is expected of a node that has just been started and is a member.
sub joins
{
	my ($n, $position, @others) = @_;
	ok($cluster->wait_logged($leader, $new_snapshot, $position),
		"the leader takes a new snapshot for node$n");
	ok($cluster->wait_logged($n, qr/installed snapshot at index/),
		"node$n starts from a snapshot");
	ok($cluster->wait_caught_up($n, @others), "node$n catches up without a write");
	is(join(' ', $cluster->missing($n, map { "early_$_" } 1 .. 100)),
		'', "node$n has what was written before it came");
	return;
}

# The node runs when it is added, as the documentation says.
my $position = $cluster->log_position($leader);
$cluster->start_node(4);
ok($cluster->add_member(4), 'node4 is added');
joins(4, $position, 1 .. 3);

# The node is added first, and the leader goes down before the node is started.
# The new leader took its last snapshot as a follower.
ok($cluster->add_member(5), 'node5 is added');
ok($cluster->wait_members($_, '1,2,3,4,5'), "node$_ lists it") foreach 1 .. 4;
my $old = $cluster->wait_leader(1 .. 4);
my @running = grep { $_ != $old } 1 .. 4;
$cluster->stop_node($old);
$leader = $cluster->wait_leader(@running);
$position = $cluster->log_position($leader);
$cluster->start_node(5);
joins(5, $position, @running);

$cluster->start_node($old);
$leader = $cluster->wait_leader;
ok($cluster->wait_members($_, '1,2,3,4,5'), "node$_ lists all members")
  foreach 1 .. 5;
ok(!$cluster->logged($_, $not_a_member),
	"node$_ was sent no snapshot that does not list it")
  foreach 4, 5;
is($cluster->fill($leader, 'late', 5), 5, 'writes succeed');
ok($cluster->wait_identical, 'all nodes have the same store');

done_testing();
