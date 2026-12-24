
# The cluster token is changed one node at a time while a client writes, the way
# the operations guide describes under "Changing the Cluster Token".  Keep the
# two in step.

use strict;
use warnings FATAL => 'all';

use PgraftCluster qw(wait_until holds_for);
use Test::More;

my $cluster = PgraftCluster->new(nodes => 3);
$cluster->start;

my $writer = $cluster->start_writer('token');
ok($writer->wait_more(10), 'writes arrive');

# Followers first and the leader last.
my $leader = $cluster->wait_leader;
my ($first, $second) = $cluster->others($leader);

sub change_token
{
	my ($n) = @_;
	my $identity = $cluster->raft_dir($n) . '/pgraft_identity.json';

	$cluster->stop_node($n);
	$cluster->set_conf($n, 'pgraft.initial_cluster_token' => 'the-new-token');
	is(unlink($identity), 1, "node$n: its identity file is removed");
	$cluster->start_node($n);
	ok( wait_until(
			"raft to run on node$n", sub { $cluster->raft_running($n) }),
		"node$n: raft runs with the new token");
	ok(-e $identity, "node$n: the identity is recorded again");
	return;
}

change_token($first);
my $position = $cluster->log_position($leader);
change_token($second);

# The new token has the majority.  The node with the old one is on its own now,
# whether or not it was the leader until then.
my $new = $cluster->wait_leader($first, $second);
ok($writer->wait_more(10), 'two nodes with the new token accept writes');
ok( wait_until(
		"node$leader to step down", sub { !$cluster->is_leader($leader) }),
	'the node with the old token does not lead');
ok( $cluster->wait_logged(
		$leader,
		qr/rejecting peer connection|cannot authenticate with node/, $position),
	'it and the others do not accept each other');
is($cluster->put($new, 'new_token', 'x'), 't', 'a write with the new token');
ok( holds_for(
		2,
		sub {
			my $value = $cluster->get($leader, 'new_token');
			return defined $value && $value eq '';
		}),
	'the node with the old token does not get it');

change_token($leader);
$new = $cluster->wait_leader;
ok($cluster->wait_value($leader, 'new_token', 'x'),
	'the last node gets it once it has the new token');
ok($writer->wait_more(10), 'writes go on');
ok($writer->stop, 'the writer ends');
$cluster->wait_leader;
$cluster->check_writer($writer);

done_testing();
