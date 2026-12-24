
# One node of three is left, first the leader and then a follower.  It may not
# acknowledge a write or lead, and the cluster goes on as soon as there are two
# nodes again.

use strict;
use warnings FATAL => 'all';

use PgraftCluster qw(wait_until holds_for);
use Test::More;

my $cluster = PgraftCluster->new(nodes => 3);

$cluster->start;
my $leader = $cluster->wait_leader;
my ($first, $second) = $cluster->others($leader);
is($cluster->put($leader, 'before', 'x'), 't', 'write with three nodes');
ok($cluster->wait_identical, 'all nodes have it');

$cluster->stop_node($_, 'immediate') foreach $first, $second;
my $limbo = $cluster->start_put($leader, 'limbo', 'x');
ok( wait_until(
		"node$leader to step down",
		sub { !$cluster->is_leader($leader) }, 30),
	'it steps down');
my ($result, $message) = $cluster->put($leader, 'refused', 'x');
is($result, 'error', 'it then refuses writes');
like($message, qr/only allowed on the leader/, 'and says why');
is($cluster->get($leader, 'before'), 'x', 'it still reads');
ok(holds_for(3, sub { !$cluster->is_leader($leader) }),
	'it does not become the leader again');
isnt($limbo->(), 't', 'it did not acknowledge the write either');

$cluster->start_node($first);
my $new = $cluster->wait_leader($leader, $first);
is($cluster->put($new, 'two', 'x'), 't', 'two nodes accept writes');
$cluster->start_node($second);
$cluster->wait_leader;

# "limbo" may have been committed or not, but all must agree on it.
ok($cluster->wait_identical, 'all nodes agree with the third one back');
foreach my $n ($cluster->nodes)
{
	is($cluster->get($n, 'two'), 'x', "node$n has the write of the two nodes");
	is($cluster->get($n, 'refused'), '', "node$n has no refused write");
}

$leader = $cluster->wait_leader;
($first, $second) = $cluster->others($leader);
$cluster->stop_node($_) foreach $leader, $first;
wait_until("node$second to step down, should it lead",
	sub { !$cluster->is_leader($second) });
ok(holds_for(3, sub { !$cluster->is_leader($second) }),
	'a follower that is left alone does not become the leader');
is(scalar $cluster->put($second, 'refused', 'x'), 'error',
	'and refuses writes');
$cluster->start_node($_) foreach $leader, $first;
$new = $cluster->wait_leader;
is($cluster->put($new, 'three', 'x'), 't', 'three nodes accept writes');
ok($cluster->wait_identical, 'all nodes have the same store');

done_testing();
