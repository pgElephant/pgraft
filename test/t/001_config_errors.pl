
# A setting that is wrong must keep raft from starting, and say which setting
# it is, while PostgreSQL itself keeps running.  Once it is corrected the node
# carries on with the state it had.

use strict;
use warnings FATAL => 'all';

use IO::Socket::INET;
use PgraftCluster;
use PostgreSQL::Test::Utils;
use Test::More;

my $cluster = PgraftCluster->new(nodes => 1);
my $url = 'http://127.0.0.1:' . $cluster->peer_port(1);
my $conf = $cluster->pg(1)->data_dir . '/postgresql.conf';

$cluster->start;
$cluster->wait_leader;
is($cluster->put(1, 'before', 'kept'), 't', 'write with a good configuration');
$cluster->stop_node(1);

my $good_conf = slurp_file($conf);

# Start the server with other settings, and check that raft refuses them.
sub refused
{
	my ($what, $message, %settings) = @_;

	$cluster->set_conf(1, %settings);
	my $position = $cluster->log_position(1);
	$cluster->start_node(1);

	subtest $what => sub {
		ok($cluster->wait_logged(1, $message, $position),
			'the log names the problem');
		ok(!$cluster->raft_running(1), 'raft does not run');
		is(scalar $cluster->put(1, 'refused', 'x'), 'error',
			'PostgreSQL runs, but a write is refused');
		ok( !$cluster->logged(
				1, qr/raft initialization successful/, $position),
			'raft was never started');
	};

	$cluster->stop_node(1);
	unlink $conf;
	append_to_file($conf, $good_conf);
	return;
}

# The members and the addresses.
refused(
	'no members',
	qr/ERROR:.*initial_cluster/,
	'pgraft.initial_cluster' => '');
refused(
	'a member without a URL',
	qr/ERROR:.*"node1" in pgraft\.initial_cluster/,
	'pgraft.initial_cluster' => 'node1');
refused(
	'a member without a name',
	qr/ERROR:.*in pgraft\.initial_cluster \(empty member name\)/,
	'pgraft.initial_cluster' => "=$url");
refused(
	'a member URL without a scheme',
	qr/ERROR:.*"node1=127\.0\.0\.1:\d+" in pgraft\.initial_cluster/,
	'pgraft.initial_cluster' => 'node1=127.0.0.1:' . $cluster->peer_port(1));
refused(
	'a member URL without a port',
	qr/ERROR:.*member 'node1' in pgraft\.initial_cluster/,
	'pgraft.initial_cluster' => 'node1=http://127.0.0.1');
refused(
	'too many members',
	qr/cluster size 11 exceeds maximum allowed size of 10/,
	'pgraft.initial_cluster' => join(',', map { "node$_=$url" } 1 .. 11));
refused(
	'a name that is not in the list',
	qr/node name 'node9' not found in initial_cluster/,
	'pgraft.name' => 'node9');
refused(
	'an invalid cluster state',
	qr/ERROR:.*invalid initial_cluster_state 'old'/,
	'pgraft.initial_cluster_state' => 'old');
refused(
	'no address to listen on',
	qr/ERROR:.*listen_peer_urls/,
	'pgraft.listen_peer_urls' => '');
refused(
	'a listen address without a port',
	qr/ERROR:.*listen_peer_urls/,
	'pgraft.listen_peer_urls' => 'http://127.0.0.1');
refused(
	'a listen port that is reserved',
	qr/ERROR:.*listen_peer_urls port must be between 1024 and 65535/,
	'pgraft.listen_peer_urls' => 'http://127.0.0.1:80');

my $other_program = IO::Socket::INET->new(
	LocalAddr => '127.0.0.1',
	LocalPort => $cluster->listen_port(1),
	Proto => 'tcp',
	Listen => 1,
	ReuseAddr => 1) or die "could not listen on the peer port: $!";
refused(
	'a peer port that another program uses',
	qr/ERROR:.*could not listen for peers on 127\.0\.0\.1:\d+/);
close $other_program;

refused(
	'no cluster token',
	qr/ERROR:.*initial_cluster_token must be set/,
	'pgraft.initial_cluster_token' => '');
refused(
	'the text that is shown in place of the token',
	qr/ERROR:.*initial_cluster_token is set to the text that is shown/,
	'pgraft.initial_cluster_token' => '(hidden)');
refused(
	'a heartbeat interval as long as the election timeout',
	qr/pgraft\.heartbeat_interval \(1000 ms, 10 ticks\) must be less than pgraft\.election_timeout/,
	'pgraft.heartbeat_interval' => 1000);

# A configuration that does not go with the raft state.
refused(
	'another cluster token than before',
	qr/belongs to a cluster with a different pgraft\.initial_cluster_token/,
	'pgraft.initial_cluster_token' => 'another-token');
refused(
	'the raft state of another node',
	qr/belongs to member 1 \("node1"\), not to this node, "node9"/,
	'pgraft.name' => 'node9',
	'pgraft.initial_cluster' => "node9=$url");
refused(
	'another place in the list than before',
	qr/its position in pgraft\.initial_cluster now makes it member 2/,
	'pgraft.initial_cluster' => "node2=http://127.0.0.1:7999,node1=$url");

# None of this may have harmed the node.
$cluster->start;
$cluster->wait_leader;
is($cluster->get(1, 'before'), 'kept', 'the store is what it was');
is($cluster->get(1, 'refused'), '', 'and has none of the refused writes');
is($cluster->put(1, 'after', 'x'), 't', 'the node accepts writes again');

done_testing();
