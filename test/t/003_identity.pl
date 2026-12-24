
# Whose raft state is in a data directory, and which member is which.  A node
# that ran with the state of another member would vote twice in one term.

use strict;
use warnings FATAL => 'all';

use File::Copy qw(copy);
use PgraftCluster qw(wait_until);
use PostgreSQL::Test::Utils;
use Test::More;

my $cluster = PgraftCluster->new(nodes => 3);
$cluster->start;
my $leader = $cluster->wait_leader;
is($cluster->put($leader, 'before', 'x'), 't', 'write with three nodes');
ok($cluster->wait_identical, 'all nodes have it');

# Every file in a directory, with its content.
sub content
{
	my ($dir) = @_;
	return join "\n",
	  map { "$_: " . unpack 'H*', slurp_file("$dir/$_") } sort(files_in($dir));
}

sub files_in
{
	my ($dir) = @_;
	opendir my $handle, $dir or die "could not open directory: $!";
	return grep { -f "$dir/$_" } readdir $handle;
}

my ($victim, $donor) = $cluster->others($leader);
my $own_dir = $cluster->raft_dir($victim);

# Start the victim on a directory, and expect raft to refuse it, to leave it as
# it is and to leave the others alone.
sub refuses_dir
{
	my ($what, $dir, $message) = @_;

	$cluster->set_conf($victim, 'pgraft.data_dir' => $dir);
	my $before = content($dir);
	my $position = $cluster->log_position($victim);
	$cluster->start_node($victim);
	ok($cluster->wait_logged($victim, $message, $position),
		"$what: the log says whose state it is");
	ok(!$cluster->raft_running($victim), "$what: raft does not run");
	is($cluster->put($leader, 'meanwhile', $what),
		't', "$what: the other nodes carry on");
	$cluster->stop_node($victim);
	ok(content($dir) eq $before, "$what: the files are left as they were");
	return;
}

# A directory copied from another member, as a backup of a whole server does.
$cluster->stop_node($_) foreach $victim, $donor;
my $copied = PostgreSQL::Test::Utils::tempdir('copied');
my $donor_dir = $cluster->raft_dir($donor);
foreach my $file (files_in($donor_dir))
{
	copy("$donor_dir/$file", "$copied/$file") or die "could not copy $file: $!";
}
$cluster->start_node($donor);
$leader = $cluster->wait_leader($leader, $donor);
refuses_dir(
	'copied directory',
	$copied,
	qr/belongs to member $donor \("node$donor"\), not to this node, "node$victim" \(member $victim\)/
);

# The same with state that an earlier release wrote, which did not record the
# owner.  The files are named after it.
unlink "$copied/pgraft_identity.json" or die "no identity in the copy: $!";
refuses_dir(
	'copied directory without a record',
	$copied,
	qr/holds raft state of member $donor, but this node, "node$victim", is member $victim/
);

# A directory this node wrote as a member of another cluster.
my $foreign = PostgreSQL::Test::Utils::tempdir('foreign');
$cluster->set_conf(
	$victim,
	'pgraft.data_dir' => $foreign,
	'pgraft.initial_cluster_token' => 'another-cluster');
$cluster->start_node($victim);
ok( wait_until(
		"node$victim to run as a member of another cluster",
		sub { $cluster->raft_running($victim) && -s "$foreign/node_$victim.wal" }),
	'the node runs as a member of another cluster');
$cluster->stop_node($victim);
$cluster->set_conf($victim,
	'pgraft.initial_cluster_token' => 'pgraft-tap-test');
refuses_dir(
	'directory of another cluster',
	$foreign,
	qr/belongs to a cluster with a different pgraft\.initial_cluster_token/);

# With its own directory the node is what it was.
$cluster->set_conf($victim, 'pgraft.data_dir' => $own_dir);
$cluster->start_node($victim);
$leader = $cluster->wait_leader;
ok($cluster->wait_value($victim, 'meanwhile', 'directory of another cluster'),
	'the node catches up once it has its own directory again');
ok($cluster->wait_identical, 'all nodes have the same store');

# A list in another order.  The first member keeps its place and runs, with the
# membership it has stored; it says which members the list gives another ID.
# The others refuse, because their own ID has changed.
my $reordered = $cluster->initial_cluster(1, 3, 2);
my ($port2, $port3) = map { $cluster->peer_port($_) } 2, 3;
my $position = $cluster->log_position(1);
$cluster->set_conf(1, 'pgraft.initial_cluster' => $reordered);
$cluster->restart_nodes(1);
ok( $cluster->wait_logged(
		1,
		qr/pgraft\.initial_cluster makes "node3" \(127\.0\.0\.1:$port3\) member 2, but the stored membership has it as member 3/,
		$position),
	'reordered list: a warning for one member');
ok( $cluster->wait_logged(
		1,
		qr/pgraft\.initial_cluster makes "node2" \(127\.0\.0\.1:$port2\) member 3, but the stored membership has it as member 2/,
		$position),
	'reordered list: and for the other');
$leader = $cluster->wait_leader;
is($cluster->put($leader, 'reordered', 'x'),
	't', 'reordered list: the cluster works');
ok($cluster->wait_identical, 'reordered list: all nodes have the write');

$position = $cluster->log_position(2);
my $list = $cluster->initial_cluster(1 .. 3);
$cluster->stop_node(2);
$cluster->set_conf(2, 'pgraft.initial_cluster' => $reordered);
$cluster->start_node(2);
ok( $cluster->wait_logged(
		2,
		qr/this node, "node2", was member 2 when .* now makes it member 3/,
		$position),
	'reordered list: a node whose own ID changes refuses it');
ok(!$cluster->raft_running(2), 'reordered list: raft does not run there');

# Put back, there is nothing to warn about.
$cluster->stop_node($_) foreach 1, 2;
$position = $cluster->log_position(1);
$cluster->set_conf($_, 'pgraft.initial_cluster' => $list) foreach 1, 2;
$cluster->start_node($_) foreach 1, 2;
$leader = $cluster->wait_leader;
ok(!$cluster->logged(1, qr/but the stored membership has it as/, $position),
	'the list as it was: no warning');
is($cluster->put($leader, 'after', 'x'), 't', 'the list as it was: a write');
ok($cluster->wait_identical, 'the list as it was: all nodes have it');

done_testing();
