
# What a node that has lost its majority tells its clients.  It must stop
# calling itself the leader within an election timeout.  A write may be
# reported as failed only when it cannot happen any more, or the client repeats
# a write that then happens twice; but then it is to be reported at once,
# because the other writes wait for it.

use strict;
use warnings FATAL => 'all';

use PgraftCluster qw(wait_until);
use Test::More;
use Time::HiRes qw(time);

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
my $pending = $cluster->start_put($leader, 'pending', 'x');
ok( wait_until(
		"node$leader to step down",
		sub { !$cluster->is_leader($leader) }, $step_down),
	'so does one with a write outstanding');
$net->heal_all;
$pending->();
$cluster->wait_leader;
ok($cluster->wait_identical, 'all stores are the same after healing');

# The other nodes elect a leader whose write takes the place of the one that is
# outstanding.  When the old leader learns of it, the outcome is known.  That
# has to be before the client gives up, after ten seconds, so start again if
# this machine was too slow, or the leader stepped down before the write.
my ($result, $took);
foreach my $try (1 .. 5)
{
	$leader = $cluster->wait_leader;
	$net->isolate($leader);
	my $start = time();
	my $replaced = $cluster->start_put($leader, 'replaced', "old_$try");
	my $new = $cluster->wait_leader($cluster->others($leader));
	is($cluster->put($new, 'replaced', "new_$try"),
		't', 'another leader accepts a write');
	$took = time() - $start;
	$net->heal_all;
	$result = $replaced->();
	$cluster->wait_leader;
	ok($cluster->wait_identical, 'all stores are the same after healing');
	is($cluster->get($leader, 'replaced'),
		"new_$try", 'and have the write of the new leader');
	last if $result ne 'error' && $took < 5;
}
is($result, 'f', 'a write that was replaced is reported as failed at once');

# With one node down and the leader cut off from the other, the write is only
# in the leader's log.  The other node then cannot win an election, so the
# write is committed after all once the two are connected again.
$leader = $cluster->wait_leader;
my ($down, $other) = $cluster->others($leader);
$cluster->stop_node($down);
$net->isolate($leader);
$result = $cluster->put($leader, 'late', 'committed');
$net->heal_all;
$cluster->wait_leader($leader, $other);
ok($cluster->wait_value($leader, 'late', 'committed'),
	'a write that outlived the partition is applied');
ok($cluster->wait_value($other, 'late', 'committed'), 'on both nodes');
is($result, 'null', 'it was reported as unknown before, and not as failed');

$cluster->start_node($down);
$cluster->wait_leader;
ok($cluster->wait_identical, 'the third node gets it too');

done_testing();
