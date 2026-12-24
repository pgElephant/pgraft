
# A membership change is in the raft log only until the next snapshot is taken.
# A restart before that has to take it from there, and not go back to the
# members of the snapshot.

use strict;
use warnings FATAL => 'all';

use PgraftCluster;
use Test::More;

my $cluster =
  PgraftCluster->new(nodes => 3, conf => { 'pgraft.snapshot_count' => 100 });
$cluster->prepare_log(120, 'key');
$cluster->add_node(4);
$cluster->start_node($_) foreach 1 .. 3;
$cluster->wait_leader(1 .. 3);
ok($cluster->wait_logged($_, qr/snapshotted at index/), "node$_ takes a snapshot")
  foreach 1 .. 3;

# Restart all nodes, and check that each has these members and that the cluster
# works.
sub restart_keeps
{
	my ($what, $list, @nodes) = @_;

	ok($cluster->wait_members($_, $list), "$what: node$_ lists $list")
	  foreach @nodes;
	$cluster->restart_nodes(@nodes);
	$cluster->wait_leader(@nodes);
	ok($cluster->wait_members($_, $list), "$what: node$_ still does after a restart")
	  foreach @nodes;

	(my $key = $what) =~ tr/ /_/;
	is($cluster->put($cluster->wait_leader(@nodes), $key, 'x'),
		't', "$what: a write succeeds");
	ok($cluster->wait_identical(@nodes), "$what: all nodes have the same store");
	return;
}

$cluster->start_node(4);
ok($cluster->add_member(4), 'node4 is added');
restart_keeps('new member', '1,2,3,4', 1 .. 4);

my ($old) = grep { $_ != 4 } $cluster->others($cluster->wait_leader);
my @left = $cluster->others($old);
ok($cluster->remove($old), "node$old is removed");
$cluster->stop_node($old);
restart_keeps('removed member', join(',', @left), @left);

done_testing();
