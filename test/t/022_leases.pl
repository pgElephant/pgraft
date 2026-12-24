
# Leases while the network fails.  A lease must not expire early for a client
# that keeps it alive, a key must never have two owners, and without a
# majority nothing expires.

use strict;
use warnings FATAL => 'all';

use PgraftCluster qw(wait_until holds_for);
use Test::More;
use Time::HiRes qw(sleep time);

# Seconds.  Longer than the default election timeout of these tests by enough
# for a slow machine to keep a lease alive.
my $ttl = 6;

my $cluster = PgraftCluster->new(nodes => 3, proxy => 1);
my $net = $cluster->proxy;

$cluster->start;
my $leader = $cluster->wait_leader;

sub grant
{
	my ($n, $id, $seconds) = @_;
	return $cluster->sql_ok($n, "SELECT pgraft.lease_grant($seconds, $id)");
}

# The time to live, 0 if the lease is gone, or undef if the node refused or
# could not confirm the keepalive; then also what it said.
sub keep
{
	my ($n, $id) = @_;
	my ($status, $out, $err) = $cluster->try_sql($n,
		"SET pgraft.write_timeout = 1000; SELECT pgraft.lease_keepalive($id)");
	my $result = $status == 0 ? $out : undef;
	return wantarray ? ($result, $err) : $result;
}

# Put a key, attached to a lease, if nobody has it.
sub take
{
	my ($n, $key, $id) = @_;
	my $out = $cluster->sql(
		$n, qq{SELECT pgraft.kv_txn('{
	"compare": [{"key": "$key", "target": "create_revision", "cmp": "=", "value": 0}],
	"success": [{"op": "put", "key": "$key", "value": "$id", "lease": $id}]}')->>'succeeded'});
	return defined $out && $out eq 'true';
}

# The leases of a node with their keys.
sub leases
{
	my ($n) = @_;
	return $cluster->sql(
		$n, q{
SELECT coalesce(string_agg(concat_ws(':', l.lease_id, l.granted_ttl, t.keys::text),
                           ' ' ORDER BY l.lease_id), 'none')
  FROM pgraft.lease_list() AS l, pgraft.lease_time_to_live(l.lease_id) AS t});
}

# Wait until all nodes agree on the leader, the store and the leases.
sub agree
{
	my ($what) = @_;
	my $found = $cluster->wait_leader;
	ok($cluster->wait_identical, "$what: all stores are the same");
	ok( wait_until(
			'the same leases on every node',
			sub {
				my @all = map { leases($_) } $cluster->nodes;
				return !grep { !defined $_ || $_ ne ($all[0] || '') } @all;
			}),
		"$what: all nodes have the same leases");
	return $found;
}

# Wait until a key is gone from a node; return when that was.
sub gone
{
	my ($n, $key) = @_;
	ok( wait_until(
			"\"$key\" to expire on node$n",
			sub {
				my $value = $cluster->get($n, $key);
				return defined $value && $value eq '';
			}),
		"\"$key\" expires on node$n");
	return time();
}

# A leader is cut off while a client holds a key.  The client goes on asking
# it, and another one tries to get the key on the majority's side.
grant($leader, 1, $ttl);
ok(take($leader, 'lock', 1), 'the first client gets the key');
ok(!take($leader, 'lock', 1), 'which nobody can take while it is there');
my $valid = 0;
foreach (1 .. $ttl + 2)
{
	my $sent = time();
	my $answer = keep($leader, 1);
	$valid = $sent + $ttl if $answer;
	sleep 1;
}
is($cluster->get($leader, 'lock'), '1', 'a lease that is kept alive outlasts its time to live');

$net->isolate($leader);
my $new = $cluster->wait_leader($cluster->others($leader));
is($cluster->get($new, 'lock'), '1', 'the key survives the change of leader');
grant($new, 2, 600);
my ($taken, $refused);
wait_until(
	'the second client to get the key',
	sub {
		my $sent = time();
		my ($answer, $message) = keep($leader, 1);
		if ($answer)
		{
			$valid = $sent + $ttl;
		}
		else
		{
			$refused = $message;
		}
		$taken = time() if take($new, 'lock', 2);
		return $taken;
	});
ok($taken, 'the second client gets the key once the lease has expired');
cmp_ok($taken, '>=', $valid, 'and not before the first one had to give it up');
like(
	$refused,
	qr/only allowed on the leader|the leader changed|was not confirmed within/,
	'the old leader does not answer keepalives');
is($cluster->get($leader, 'lock'),
	'1', 'and expires nothing itself: it still has the old key');
$net->heal_all;
$leader = agree('isolated leader');
is($cluster->get($_, 'lock'), '2', "node$_ has the key of the second client")
  foreach $cluster->nodes;
is(keep($leader, 1), '0', 'the first lease is gone');
is(keep($leader, 2), '600', 'the second one is not');

# A leader loses its majority with a write outstanding, which the next leader
# overwrites, and then leads again while its worker still waits for the write.
# It must answer keepalives all the same.
$leader = $cluster->wait_leader;
$net->isolate($leader);
isnt($cluster->put($leader, 'overwritten', 'x'),
	't', 'a write on an isolated leader is not acknowledged');
$new = $cluster->wait_leader($cluster->others($leader));
is($cluster->put($new, 'instead', 'x'), 't', 'the others go on');
$net->heal_all;
$cluster->wait_leader;
is( $cluster->sql($new, "SELECT pgraft.transfer_leadership($leader)"),
	$leader, 'the old leader leads again');
my $answer;
ok( wait_until(
		'the keepalive to be answered',
		sub { $answer = keep($leader, 2); return defined $answer }, 5),
	'and soon answers a keepalive');
is($answer, '600', 'for the lease that it knew');
$leader = agree('overwritten write');
is($cluster->get($leader, 'overwritten'), '', 'the write was lost');

# A planned change of leader starts the time again.
grant($leader, 3, $ttl);
is(scalar take($leader, 'moved', 3), 1, 'a key with a short lease');
sleep $ttl / 2;
my $before = time();
$new = $cluster->sql_ok($leader, 'SELECT pgraft.transfer_leadership()');
my (undef, $message) = keep($leader, 3);
like($message, qr/only allowed on the leader|the leader changed/,
	'the old leader refuses the keepalive');
cmp_ok(gone($new, 'moved') - $before,
	'>=', $ttl, 'the lease lasts its full time from the election');
$leader = agree('planned change');

# No node hears another one, for longer than the time to live.
grant($leader, 4, $ttl);
ok(take($leader, 'alone', 4), 'a key with a short lease');
ok($cluster->wait_identical, 'which all nodes have');
$net->cut_all;
ok( holds_for(
		$ttl * 2,
		sub {
			return !grep { ($cluster->get($_, 'alone') || '') ne '4' } $cluster->nodes;
		}),
	'nothing expires without a majority');
is(scalar keep($_, 4), undef, "node$_ answers no keepalive") foreach $cluster->nodes;
$before = time();
$net->heal_all;
$leader = $cluster->wait_leader;
cmp_ok(gone($leader, 'alone') - $before,
	'>=', $ttl, 'the lease lasts its full time from the next election');
agree('no majority');

done_testing();
