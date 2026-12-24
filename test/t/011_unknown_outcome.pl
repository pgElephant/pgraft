
# What a node that has lost its majority tells its clients.  It must stop
# calling itself the leader within an election timeout, and a write whose
# outcome it does not know must not be reported as failed, or the client
# repeats a write that then happens twice.

use strict;
use warnings FATAL => 'all';

use PgraftCluster qw(wait_until spawn);
use Test::More;

# The election timeout is one second; the rest is for a slow machine.
my $step_down = 5;

my $cluster = PgraftCluster->new(nodes => 3, proxy => 1);
my $net = $cluster->proxy;

$cluster->start;

my $leader = $cluster->wait_leader;
$net->isolate($leader);
ok( wait_until(
		"node$leader to step down",
		sub { !$cluster->is_leader($leader) }, $step_down),
	'an idle leader that is cut off stops reporting itself as leader');
$net->heal_all;

$leader = $cluster->wait_leader;
$net->isolate($leader);
my $writer = spawn(sub { $cluster->put($leader, 'pending', 'x') });
ok( wait_until(
		"node$leader to step down",
		sub { !$cluster->is_leader($leader) }, $step_down),
	'so does one with a write outstanding');
PgraftCluster::reap($writer);
$net->heal_all;
$cluster->wait_leader;
ok($cluster->wait_identical, 'all stores are the same after healing');

# With one node down and the leader cut off from the other, the write is only
# in the leader's log.  The other node then cannot win an election, so the
# write is committed after all once the two are connected again.
$leader = $cluster->wait_leader;
my ($down, $other) = $cluster->others($leader);
$cluster->stop_node($down);
$net->isolate($leader);
my $result = $cluster->put($leader, 'late', 'committed', 20000);
$net->heal_all;
$cluster->wait_leader($leader, $other);
ok($cluster->wait_value($leader, 'late', 'committed'),
	'a write that outlived the partition is applied');
ok($cluster->wait_value($other, 'late', 'committed'), 'on both nodes');
isnt($result, 't', 'it was not reported as applied before');
isnt($result, 'f', 'nor as failed, which it had not');

$cluster->start_node($down);
$cluster->wait_leader;
ok($cluster->wait_identical, 'the third node gets it too');

done_testing();
