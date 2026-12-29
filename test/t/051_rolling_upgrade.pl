
# A cluster is upgraded one node at a time while a client writes.  The nodes
# start with a build that supports the cluster versions before the latest one,
# and go to the current build.  The cluster version goes up when the last node
# has been upgraded, not earlier, and a node with an older build is refused
# from then on.

use strict;
use warnings FATAL => 'all';

use PgraftCluster qw(holds_for);
use PostgreSQL::Test::Utils;
use Test::More;

my $cluster = PgraftCluster->new(
	nodes => 3,
	build => 'previous',
	conf => {
		'pgraft.snapshot_count' => 100,
		'pgraft.max_log_entries' => 10
	});

# Stop a node and start it with another build.
sub change_build
{
	my ($n, $build) = @_;
	$cluster->stop_node($n);
	$cluster->use_build($n, $build);
	$cluster->start_node($n);
	return;
}

# What the leader shows of the others, as "latest_version" by node.
sub announced
{
	my $leader = $cluster->wait_leader;
	return $cluster->sql_ok($leader,
		q{SELECT string_agg(node_id || '=' || coalesce(latest_version::text, 'unknown'), ',' ORDER BY node_id)
		    FROM pgraft.peer_stats});
}

$cluster->start;
$cluster->wait_leader;
my $build = qr/built for tests: it supports cluster versions up to (\d+), not (\d+)/;
ok($cluster->wait_logged(1, $build, 0), 'the older build says what it is');
my ($previous, $latest) = slurp_file($cluster->pg(1)->logfile) =~ $build;
is($previous, $latest - 1, 'and supports all versions but the latest');
ok($cluster->wait_version($previous), 'the cluster runs at its latest version');

my $writer = $cluster->start_writer('load');
ok($writer->wait_more(20), 'writes arrive');

# The followers first, the leader last.
my $leader = $cluster->wait_leader;
my ($first, $second) = $cluster->others($leader);

change_build($first, 'current');
ok($cluster->wait_caught_up($first), "node$first is upgraded and has caught up");
ok($writer->wait_more(20), 'writes go on');

# So far there is a way back.
change_build($first, 'previous');
ok($cluster->wait_caught_up($first), "node$first is back at the older build");
ok($writer->wait_more(20), 'writes go on');

change_build($first, 'current');
ok($cluster->wait_caught_up($first), "node$first is upgraded again");
change_build($second, 'current');
ok($cluster->wait_caught_up($second), "node$second is upgraded");
ok($writer->wait_more(20), 'writes go on');

# Also under a leader with the current build.
my ($status, $out, $err) =
  $cluster->try_sql($cluster->wait_leader, "SELECT pgraft.transfer_leadership($first)");
note($status == 0 ? "leadership went to node$out" : "no transfer: $err");
ok( holds_for(
		5,
		sub {
			!grep { my $v = $cluster->version($_); defined $v && $v != $previous } $cluster->nodes;
		}),
	'the version stays while one node has the older build');
like(announced(), qr/=$previous\b/, 'the leader shows which one')
  if $cluster->wait_leader != $leader;

# The last one, and a change of leader at the time the version is raised.
change_build($leader, 'current');
($status, $out, $err) =
  $cluster->try_sql($cluster->wait_leader, 'SELECT pgraft.transfer_leadership()');
note($status == 0 ? "leadership went to node$out" : "no transfer: $err");
ok($cluster->wait_version($latest), 'the version goes up once all nodes are upgraded');
is(join(',', map { $cluster->version($_) } $cluster->nodes),
	"$latest,$latest,$latest", 'to the latest one, on every node');
unlike(announced(), qr/=(?!$latest\b)/, 'which the leader shows for every member');
ok($writer->wait_more(20), 'writes go on');
ok($writer->stop, 'the client stops');
$cluster->check_writer($writer);

# Now there is no way back: the older build does not touch what it finds.
$leader = $cluster->wait_leader;
my ($node) = $cluster->others($leader);
my $digest = $cluster->digest($leader);
my $position = $cluster->log_position($node);
change_build($node, 'previous');
ok( $cluster->wait_logged(
		$node,
		qr/has cluster version $latest, which this release of pgraft does not support.*It supports cluster versions 1 to $previous\./s,
		$position),
	"node$node does not run with the older build, and says why");
ok(!$cluster->raft_running($node), 'raft does not run there');
change_build($node, 'current');
ok($cluster->wait_caught_up($node), 'with the current build it goes on');
is($cluster->digest($node), $digest, 'with the same store');

# A new member with an older build is refused by the others, whether it lacks
# only the last version or all but the first.
ok($cluster->remove($node), "node$node is removed");
$cluster->stop_node($node);
$cluster->reset_node($node);
ok($cluster->add_learner($node), 'and added again as a learner');
is($cluster->fill($leader, 'more', 250), 250, 'enough writes for a snapshot');
foreach my $build ('previous', 'oldest')
{
	my $at_leader = $cluster->log_position($leader);
	$position = $cluster->log_position($node);
	$cluster->use_build($node, $build);
	$cluster->start_node($node);
	ok( $cluster->wait_logged(
			$leader,
			qr/node $node is too old for this cluster, which runs at cluster version $latest: /,
			$at_leader),
		"$build build: the leader refuses it");
	ok( $cluster->wait_logged(
			$node,
			qr/this node is too old for the cluster of node \d+, which runs at cluster version $latest: .*Install a newer release here/,
			$position),
		"$build build: the node says so too");
	is($cluster->sql_ok($node, 'SELECT count(*) FROM json_array_elements(pgraft.kv_list_keys()::json)'),
		0, "$build build: it has been sent nothing");
	is($cluster->put($leader, 'key', $build), 't', "$build build: the cluster goes on");
	$cluster->stop_node($node);
}

# With the current build it gets the store, and the version with it.
$position = $cluster->log_position($node);
$cluster->use_build($node, 'current');
$cluster->start_node($node);
ok($cluster->wait_version($latest, $node), 'the version comes with the store');
ok($cluster->promote($node), 'the learner is promoted');
ok($cluster->wait_identical, 'all nodes have the same store');
ok($cluster->logged($node, qr/restored the store from raft snapshot/, $position),
	'which came in a snapshot');

$cluster->restart_nodes($cluster->nodes);
$cluster->wait_leader;
is(join(',', map { $cluster->version($_) } $cluster->nodes),
	"$latest,$latest,$latest", 'the version outlives a restart');
$cluster->stop_node($_, 'immediate') foreach $cluster->nodes;
$cluster->start_node($_) foreach $cluster->nodes;
$cluster->wait_leader;
ok($cluster->wait_version($latest), 'and a crash');

done_testing();
