
# The cluster version of a new cluster: it goes up only once every member has
# been there, a member without an answer can be removed instead, and one that
# is added later does not take it back.

use strict;
use warnings FATAL => 'all';

use PgraftCluster qw(holds_for wait_until);
use Test::More;

my $cluster = PgraftCluster->new(nodes => 3);
$cluster->start_node($_) foreach 1, 2;
my $leader = $cluster->wait_leader(1, 2);
is($cluster->put($leader, 'key', 'x'), 't', 'two nodes of three take writes');
ok( holds_for(
		3, sub { !grep { my $v = $cluster->version($_); defined $v && $v != 1 } 1, 2 }),
	'they stay at the oldest version');
$leader = $cluster->wait_leader(1, 2);
is( $cluster->sql_ok($leader,
		'SELECT latest_version IS NULL FROM pgraft.peer_stats WHERE node_id = 3'),
	't', 'the leader shows that it knows nothing of the third');

ok( wait_until(
		'the third member to be removed',
		sub {
			$leader = $cluster->claimed_leader(1, 2) or return;
			my $out = $cluster->sql($leader, 'SELECT pgraft.remove_node(3)');
			return defined $out && $out eq 't';
		}),
	'the third is removed');
ok($cluster->wait_version(2, 1, 2), 'and the version goes up without it');
my $version = $cluster->version($leader);

# The node has started from nothing, so it can come as a new member.
$cluster->reset_node(3);
$leader = $cluster->wait_leader(1, 2);
is( $cluster->sql_ok($leader,
		"SELECT pgraft.add_learner(3, '127.0.0.1', " . $cluster->peer_port(3) . ')'),
	't', 'it is added again');
is($cluster->version($leader), $version, 'which does not lower the version');
$cluster->start_node(3);
ok($cluster->wait_version($version), 'it learns the version when it comes');
ok($cluster->wait_identical, 'all nodes have the same store');

done_testing();
