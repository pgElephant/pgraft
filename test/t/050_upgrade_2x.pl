
# A cluster is upgraded from 2.x: the nodes start on the files that release
# left behind, each at another point of the raft log.  All of them have to
# come to the keys and values 2.x had, and to the same revisions.

use strict;
use warnings FATAL => 'all';

use File::Path qw(remove_tree);
use IO::Select;
use IO::Socket::INET;
use Pgraft2xState;
use PgraftCluster qw(wait_until);
use PostgreSQL::Test::Utils;
use Test::More;

my $token = 'pgraft-tap-test';
my $cluster = PgraftCluster->new(nodes => 3, token => $token);
my $taken_over = qr/key\/value store of the earlier release has been taken over at (revision \d+: \d+ keys, checksum [0-9A-F]{8})/;
my %position;

sub new_history
{
	return Pgraft2xState->new(map { '127.0.0.1:' . $cluster->peer_port($_) }
		  $cluster->nodes);
}

# Take away what the last round left.  The servers are stopped.
sub clear_nodes
{
	remove_tree($cluster->raft_dir($_), { keep_root => 1 }) foreach $cluster->nodes;
	return;
}

sub start_all
{
	$position{$_} = $cluster->log_position($_) foreach $cluster->nodes;
	$cluster->start;
	return $cluster->wait_leader;
}

# What a node logged when it took the store over, '' if nothing.
sub taken_over
{
	my ($n) = @_;
	return slurp_file($cluster->pg($n)->logfile, $position{$n}) =~ $taken_over ? $1 : '';
}

# The nodes have the store of 2.x after its last entry, with one revision for
# all keys, and @through_log say so.  Returns the leader.
sub check_upgrade
{
	my ($what, $history, @through_log) = @_;
	local $Test::Builder::Level = $Test::Builder::Level + 1;
	my $leader = $cluster->wait_leader;
	my $contents = $history->contents($history->last);
	my $count = keys %$contents;

	foreach my $n (@through_log)
	{
		$cluster->wait_logged($n, $taken_over, $position{$n});
		like(taken_over($n), qr/: $count keys,/, "$what: node$n took over $count keys");
		is(taken_over($n), taken_over($through_log[0]),
			"$what: node$n logs what node$through_log[0] does");
	}
	ok( wait_until(
			"every node to know the cluster ID",
			sub {
				!grep { !$cluster->sql($_, 'SELECT pgraft.get_cluster_id()') }
				  $cluster->nodes;
			}),
		"$what: every node knows the cluster ID");
	ok($cluster->wait_identical, "$what: all nodes have the same store and revisions");

	my ($revision) = taken_over($through_log[0]) =~ /^revision (\d+)/;
	cmp_ok($revision, '>', $history->last, "$what: the revision is beyond the old log");

	my $expected = join "\n", map { "$_=$contents->{$_}" } sort keys %$contents;
	foreach my $n ($cluster->nodes)
	{
		my $found = $cluster->sql_ok($n,
			q{SELECT string_agg(k || '=' || pgraft.kv_get(k), E'\n' ORDER BY k COLLATE "C")
			    FROM json_array_elements_text(pgraft.kv_list_keys()::json) AS k});
		ok($found eq $expected, "$what: node$n has the keys and values of 2.x");
		is( $cluster->sql_ok(
				$n,
				q{SELECT string_agg(DISTINCT concat_ws(',', e.create_revision, e.mod_revision, e.version), ' ')
				    FROM json_array_elements_text(pgraft.kv_list_keys()::json) AS k,
				         pgraft.kv_get_entry(k) AS e}),
			"$revision,$revision,1",
			"$what: on node$n one write made them all");
		is($cluster->sql_ok($n, 'SELECT revision, num_events FROM pgraft.kv_history()'),
			"$revision|0", "$what: node$n has no older history");
	}
	return $leader;
}

# The cluster goes on from there, and a restart changes nothing.
sub check_goes_on
{
	my ($what) = @_;
	local $Test::Builder::Level = $Test::Builder::Level + 1;
	my $leader = $cluster->wait_leader;
	my $revision = $cluster->sql_ok($leader, 'SELECT pgraft.kv_revision()');

	is( $cluster->sql_ok($leader,
			"SELECT succeeded FROM pgraft.kv_put_if('steady', 'changed', $revision)"),
		't', "$what: a conditional write finds the common revision");
	is($cluster->put($leader, 'later', 'x' x 5000), 't',
		"$what: the limits of 2.x are gone");
	ok($cluster->wait_identical, "$what: all nodes have the same store after writes");

	my $digest = $cluster->digest($leader);
	$cluster->restart_nodes($cluster->nodes);
	$cluster->wait_leader;
	ok($cluster->wait_identical, "$what: also after a restart");
	is($cluster->digest(1), $digest, "$what: which changed nothing");
	$cluster->stop_node($_) foreach $cluster->nodes;
	return;
}

# The log was never compacted.  One node saved its store at the end, as 2.1
# does, one lost it, and one had fallen behind.
my $history = new_history();
$history->put('steady', 'first');
$history->put("app/key$_", "value $_") foreach 1 .. 40;
$history->delete("app/key$_") foreach 3, 40, 17;
my $middle = $history->last;
$history->election;
$history->put('app/key3', 'again');
$history->put('app/key5', '');
$history->delete('never/there');
$history->put('app/large', 'v' x 1023);
$history->put('app/too_large', 'v' x 1024);

$history->write_node($cluster->raft_dir(1), 1, store => $history->last, token => $token);
$history->write_node($cluster->raft_dir(2), 2, commit => $middle);
$history->write_node($cluster->raft_dir(3), 3, store => $middle, last => $history->last - 2);
start_all();
check_upgrade('whole log', $history, 1, 2, 3);
ok($cluster->logged(1, qr/kv_store\.dat" was written by pgraft 2\.x; converted 40 entries/, $position{1}),
	'whole log: node1 converted its store');
check_goes_on('whole log');
clear_nodes();

# The log was compacted, and the store was full: 2.x refused new keys until a
# delete made room for one.  A node that applied the entries under 2.x and one
# that applies them only now have to agree on which put got it.
$history = new_history();
$history->put('steady', 'first');
$history->put("key$_", "value $_") foreach 1 .. 600;
my $behind = $history->last;
$history->put("key$_", "value $_") foreach 601 .. 999;
my $full = $history->last;
$history->put('refused1', 'x');
$history->put('refused2', 'x');
$history->put('key5', 'changed');
$history->delete('never/there');
$history->put('refused3', 'x');
$history->delete('key7');
$history->put('accepted1', 'x');
$history->put('refused1', 'y');
my $between = $history->last;
$history->delete($_) foreach 'key1', 'accepted1';
$history->put($_, 'z') foreach 'accepted2', 'refused2', 'refused3';
$history->election;
is($history->store_at($history->last)->{refused}, 5, 'full store: 2.x refused five puts');

# node1 lost its store, and its snapshot is from before the refused puts.
# node2 has a store that is older than its snapshot.  node3 needs entries that
# the others no longer have, so it gets a snapshot, which one of them took
# under 2.x.
$history->write_node($cluster->raft_dir(1), 1, snapshot => $full, base => $full - 50);
$history->write_node($cluster->raft_dir(2), 2,
	snapshot => $between, base => $full, store => $full - 100, token => $token);
$history->write_node($cluster->raft_dir(3), 3, last => $behind, store => $behind - 30);
start_all();
check_upgrade('full store', $history, 1, 2, 3);
ok( $cluster->logged($_, qr/raft snapshot at index \d+ was written by pgraft 2\.x/, $position{$_}),
	"full store: node$_ converted a snapshot")
  foreach $cluster->nodes;
check_goes_on('full store');
clear_nodes();

# Damaged files are not used, and the log makes up for them.
$history = new_history();
$history->put('steady', 'first');
$history->put("key$_", "value $_") foreach 1 .. 20;
$history->write_node($cluster->raft_dir($_), $_) foreach $cluster->nodes;

my $image = $history->image($history->last);
my %damaged = (1 => $image, 2 => $image, 3 => substr($image, 0, -4));
substr($damaged{1}, -1000, 1) ^= "\x01";
substr($damaged{2}, -1320) = '';

# This one has a correct checksum, but a key without an end.
substr($damaged{3}, 56, 256) = 'k' x 256;
$damaged{3} = Pgraft2xState::seal($damaged{3});

foreach my $n ($cluster->nodes)
{
	my $path = $cluster->raft_dir($n) . '/kv_store.dat';
	open my $file, '>:raw', $path or die "could not create $path: $!";
	print $file $damaged{$n};
	close $file or die "could not write $path: $!";
}
my $leader = start_all();
check_upgrade('damaged files', $history, 1, 2, 3);
ok($cluster->logged(1, qr/checksum mismatch in ".*kv_store\.dat"/, $position{1}),
	'damaged files: a wrong checksum is reported');
ok($cluster->logged(2, qr/kv_store\.dat" has the wrong length/, $position{2}),
	'damaged files: so is a missing entry');
ok($cluster->logged(3, qr/kv_store\.dat" is not consistent/, $position{3}),
	'damaged files: and a key without an end');

# A node that still runs 2.x is refused before it has said anything else.
$SIG{PIPE} = 'IGNORE';
$leader = $cluster->wait_leader;
my ($member) = $cluster->others($leader);
my $position = $cluster->log_position($leader);
my $old = IO::Socket::INET->new(
	PeerAddr => '127.0.0.1',
	PeerPort => $cluster->listen_port($leader),
	Proto => 'tcp') or die "could not connect to the peer port: $!";
syswrite $old, pack('a4 C Q>', 'PGRF', 1, $member) . 'n' x 16;
ok(IO::Select->new($old)->can_read(30), 'node of 2.x: there is an answer');
ok(!sysread($old, my $answer, 4096), 'node of 2.x: the connection is closed');
ok( $cluster->wait_logged(
		$leader, qr/says it is node $member, runs pgraft 2\.x: .*install this release/, $position),
	'node of 2.x: the log says what to do');
is($cluster->put($leader, 'key', 'x'), 't', 'node of 2.x: the cluster goes on');
close $old;
$cluster->stop_node($_) foreach $cluster->nodes;
clear_nodes();

# A store of 2.x without keys is taken over like any other: a node that kept it
# and one that replays the log have counted differently.
$history = new_history();
$history->put('gone', 'x');
$history->delete('gone');
$history->write_node($cluster->raft_dir($_), $_, $_ == 1 ? (store => $history->last) : ())
  foreach $cluster->nodes;
start_all();
foreach my $n ($cluster->nodes)
{
	$cluster->wait_logged($n, $taken_over, $position{$n});
	like(taken_over($n), qr/: 0 keys,/, "no keys: node$n took over the empty store");
}
ok($cluster->wait_identical, 'no keys: all nodes have the same revision');
$cluster->stop_node($_) foreach $cluster->nodes;
clear_nodes();

# A new cluster has nothing to take over, and starts at revision 1.
$leader = start_all();
is($cluster->put($leader, 'key', 'x'), 't', 'new cluster: a write succeeds');
ok($cluster->wait_identical, 'new cluster: all nodes have the same store');
is($cluster->sql_ok($_, 'SELECT pgraft.kv_revision()'), 2,
	"new cluster: the first write made revision 2 on node$_")
  foreach $cluster->nodes;
is(taken_over($_), '', "new cluster: node$_ took over nothing") foreach $cluster->nodes;

done_testing();
