
# What a learner may not do, and the recovery of a cluster that has lost its
# majority: refused while it could do harm, and then from a voter, with a
# learner among the members that are given up.

use strict;
use warnings FATAL => 'all';

use PgraftCluster;
use Test::More;

my $cluster = PgraftCluster->new(nodes => 3);
$cluster->add_node(4);
$cluster->start;
ok($cluster->add_learner(4), 'node4 is added as a learner');
my $leader = $cluster->wait_leader;
ok($cluster->wait_members($_, '1=voter,2=voter,3=voter,4=learner'),
	"node$_ lists it")
  foreach 1 .. 4;
is($cluster->fill($leader, 'key', 20), 20, 'writes before the disaster');
ok($cluster->wait_identical, 'all nodes have them');

my ($status, undef, $message) =
  $cluster->try_sql($leader, 'SELECT pgraft.transfer_leadership(4)');
isnt($status, 0, 'leadership is not transferred to a learner');
like($message, qr/node 4 is not a voting member/, 'and the error says why');
is($cluster->wait_leader, $leader, 'the leader stays');

# Restart a node with pgraft.force_new_cluster on, and wait for a message.
sub force
{
	my ($n, $regex) = @_;
	my $position = $cluster->log_position($n);
	$cluster->set_conf($n, 'pgraft.force_new_cluster' => 'on');
	$cluster->start_node($n);
	return $cluster->wait_logged($n, $regex, $position);
}

# The other members are alive.
my ($survivor) = grep { $_ != 4 } $cluster->others($leader);
$cluster->stop_node($survivor);
ok(force($survivor, qr/pgraft\.force_new_cluster refused: .* still answers/),
	'recovery is refused while another member answers');
ok(!$cluster->raft_running($survivor), 'raft does not run then');
is($cluster->sql($survivor, 'SELECT 1'), '1', 'PostgreSQL does');
$cluster->stop_node($survivor);
$cluster->set_conf($survivor, 'pgraft.force_new_cluster' => 'off');
$cluster->start_node($survivor);
$cluster->wait_leader;
ok($cluster->wait_members($survivor, '1=voter,2=voter,3=voter,4=learner'),
	'the refusal has changed nothing');

# Now all are gone, and the learner is tried first.
$cluster->stop_node($_, 'immediate') foreach $cluster->nodes;
ok(force(4, qr/pgraft\.force_new_cluster failed: this node, member 4, is not a voting member/),
	'recovery is refused on a learner');
ok(!$cluster->raft_running(4), 'raft does not run then');
$cluster->stop_node(4);
$cluster->set_conf(4, 'pgraft.force_new_cluster' => 'off');

my $removed = join ' ', $cluster->others($survivor);
ok( force($survivor,
		qr/is now the only member of the cluster; members \[$removed\] were removed/),
	'recovery on a voter gives up all others, the learner included');
$cluster->wait_leader($survivor);
is($cluster->members($survivor), "$survivor=voter", 'it is the only member');
is(join(' ', $cluster->missing($survivor, map { "key_$_" } 1 .. 20)),
	'', 'it has what was written before');
is($cluster->put($survivor, 'recovered', 'x'), 't', 'it accepts writes');

# A new member with the ID and the address of a lost one.
$cluster->reset_node(4);
$cluster->start_node(4);
ok($cluster->add_learner(4), 'node4 is added again');
ok($cluster->promote(4), 'and becomes a voter');
$cluster->wait_leader($survivor, 4);
ok($cluster->wait_identical($survivor, 4), 'both nodes have the same store');

# The setting is still on.
my $list = join ',', map { "$_=voter" } $survivor, 4;
my $position = $cluster->log_position($survivor);
$cluster->restart_nodes($survivor);
ok( $cluster->wait_logged(
		$survivor, qr/pgraft\.force_new_cluster is still on, but this node already/,
		$position),
	'the recovery is not repeated by a restart');
$leader = $cluster->wait_leader($survivor, 4);
ok($cluster->wait_members($survivor, $list), 'which keeps the new member');
is($cluster->put($leader, 'end', 'x'), 't', 'the new cluster accepts writes');
ok($cluster->wait_identical($survivor, 4), 'and both nodes have them');

done_testing();
