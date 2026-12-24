
# A network that is cut, one way or both, or slow, between three nodes that
# keep running.

use strict;
use warnings FATAL => 'all';

use PgraftCluster qw(wait_until holds_for);
use Test::More;
use Time::HiRes qw(time);

# How long to watch for something that must not happen: several election
# timeouts, and long enough for the members to have redialed.
my $watch = 4;

# A leader with a write outstanding steps down later than an idle one.
my $step_down = 30;

my $cluster = PgraftCluster->new(nodes => 3, proxy => 1);
my $net = $cluster->proxy;
my ($leader, $new, $term);

$cluster->start;
$leader = $cluster->wait_leader;
is($cluster->put($leader, 'start', 'x'), 't', 'write in a healthy cluster');

# Wait until all nodes agree again, on the leader and on the store.
sub healed
{
	my ($what) = @_;
	$net->heal_all;
	my $found = $cluster->wait_leader;
	ok($cluster->wait_identical, "$what: all stores are the same after healing");
	return $found;
}

# The leader is alone.
$net->isolate($leader);
isnt($cluster->put($leader, 'contested', 'old'),
	't', 'isolated leader: a write is not acknowledged');
$new = $cluster->wait_leader($cluster->others($leader));
is($cluster->put($new, 'contested', 'new'),
	't', 'isolated leader: the majority accepts writes');
is($cluster->put($new, 'majority', 'x'), 't', 'isolated leader: and more');
ok( wait_until(
		"node$leader to step down",
		sub { !$cluster->is_leader($leader) }, $step_down),
	'isolated leader: it steps down');
my ($result, $message) = $cluster->put($leader, 'refused', 'x');
is($result, 'error', 'isolated leader: it then refuses writes');
like($message, qr/only allowed on the leader/, 'isolated leader: and says why');
is($cluster->get($leader, 'start'), 'x', 'isolated leader: it still reads');
is($cluster->get($leader, 'majority'),
	'', 'isolated leader: it does not see the new writes');
my $consistent =
  "SET pgraft.write_timeout = 2000; SELECT pgraft.kv_get('contested', true)";
my ($status) = $cluster->try_sql($leader, $consistent);
isnt($status, 0, 'isolated leader: a consistent read fails');
is($cluster->sql($new, $consistent),
	'new', 'isolated leader: but not on the majority side');
$term = $cluster->term($new);
is(healed('isolated leader'), $new, 'isolated leader: its return changes nothing');
is($cluster->term($new), $term, 'isolated leader: nor does it raise the term');
foreach my $n ($cluster->nodes)
{
	is($cluster->get($n, 'contested'),
		'new', "isolated leader: node$n has the majority's write");
	is($cluster->get($n, 'refused'),
		'', "isolated leader: node$n does not have the refused one");
}

# A follower is alone.  It must not raise the term while it is, or it would
# depose the leader when it returns.
$leader = $cluster->wait_leader;
$term = $cluster->term($leader);
my ($follower) = $cluster->others($leader);
$net->isolate($follower);
is($cluster->put($leader, 'follower_away', 'x'),
	't', 'isolated follower: the others carry on');
ok( holds_for(
		$watch,
		sub {
			my $status = $cluster->status($follower);
			return $status && !$status->{is_leader} && $status->{term} == $term;
		}),
	'isolated follower: it neither leads nor raises its term');
is(healed('isolated follower'), $leader, 'isolated follower: the leader stays');
is($cluster->term($leader), $term, 'isolated follower: so does the term');

# The leader is heard by the others, but does not hear them.
$net->cut($_, $leader) foreach $cluster->others($leader);
$new = $cluster->wait_leader($cluster->others($leader));
isnt($new, $leader, 'deaf leader: another node takes over');
ok( wait_until(
		"node$leader to step down",
		sub { !$cluster->is_leader($leader) }, $step_down),
	'deaf leader: it steps down');
is($cluster->put($new, 'deaf_leader', 'x'), 't', 'deaf leader: writes go on');
healed('deaf leader');

# One follower does not hear the leader, but the other one.
$leader = $cluster->wait_leader;
$term = $cluster->term($leader);
($follower) = $cluster->others($leader);
$net->cut($leader, $follower);
ok( holds_for(
		$watch,
		sub {
			my $status = $cluster->status($leader);
			return $status && $status->{is_leader} && $status->{term} == $term;
		}),
	'deaf follower: it does not disturb the leader');
is($cluster->put($leader, 'deaf_follower', 'x'),
	't', 'deaf follower: writes go on');
is( $cluster->sql(
		$follower, "SELECT pgraft.kv_get('deaf_leader', true)"),
	undef,
	'deaf follower: a consistent read on it fails');
is(healed('deaf follower'), $leader, 'deaf follower: the leader stays');
is($cluster->term($leader), $term, 'deaf follower: so does the term');

# One follower hears the leader, but is not heard by it.
$net->cut($follower, $leader);
is($cluster->put($leader, 'mute_follower', 'x'),
	't', 'mute follower: writes go on');
ok( holds_for(
		$watch,
		sub {
			my $status = $cluster->status($leader);
			return $status && $status->{is_leader} && $status->{term} == $term;
		}),
	'mute follower: the leader stays');
healed('mute follower');

# A slow network: 100 ms each way, a fifth of an election timeout per round
# trip.
$leader = $cluster->wait_leader;
$term = $cluster->term($leader);
$net->delay_all(100);
my $start = time();
is($cluster->put($leader, 'slow', 'x'), 't', 'slow network: writes succeed');
cmp_ok(time() - $start, '>=', 0.2, 'slow network: and take a round trip');
ok( holds_for(
		$watch,
		sub {
			my $status = $cluster->status($leader);
			return $status && $status->{is_leader} && $status->{term} == $term;
		}),
	'slow network: the leader stays');
healed('slow network');

done_testing();
