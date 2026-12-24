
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
		is($cluster->sql(1, 'SELECT 1'), '1', 'PostgreSQL runs');
		is(scalar $cluster->put(1, 'refused', 'x'), 'error',
			'a write is refused');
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
	qr/ERROR:.*"node1:1" in pgraft\.initial_cluster/,
	'pgraft.initial_cluster' => 'node1:1');
refused(
	'a member without a name',
	qr/ERROR:.*initial_cluster/,
	'pgraft.initial_cluster' => "=$url");
refused(
	'a member URL without a scheme',
	qr/ERROR:.*"node1:1=127\.0\.0\.1:\d+" in pgraft\.initial_cluster/,
	'pgraft.initial_cluster' => 'node1:1=127.0.0.1:' . $cluster->peer_port(1));
refused(
	'a member URL without a port',
	qr/ERROR:.*member 'node1' in pgraft\.initial_cluster/,
	'pgraft.initial_cluster' => 'node1:1=http://127.0.0.1');
refused(
	'a member ID that is out of range',
	qr/ERROR:.*initial_cluster(?s:.*)DETAIL:.*between 1 and 2147483647/,
	'pgraft.initial_cluster' => "node1:0=$url");
refused(
	'a member listed twice',
	qr/pgraft\.initial_cluster lists the member "node1" twice/,
	'pgraft.initial_cluster' => "node1:1=$url,node1:2=$url");
refused(
	'two members with one ID',
	qr/pgraft\.initial_cluster gives the members "node1" and "node2" the same ID, 1/,
	'pgraft.initial_cluster' => "node1:1=$url,node2:1=$url");
refused(
	'too many members',
	qr/pgraft\.initial_cluster lists 65 members; a cluster can have at most 64/,
	'pgraft.initial_cluster' => join(',', map { "node$_:$_=$url" } 1 .. 65));
refused(
	'a name that is not in the list',
	qr/\(pgraft\.name\), is not in pgraft\.initial_cluster/,
	'pgraft.name' => 'node9');
refused(
	'an invalid cluster state',
	qr/ERROR:.*initial_cluster_state/,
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
	qr/ERROR:.*initial_cluster_token must be set(?s:.*)HINT:.*pgraft\.initial_cluster_token.*openssl rand/,
	'pgraft.initial_cluster_token' => '');

# The default token up to 2.0.  The message must not repeat a token.
my $log_start = $cluster->log_position(1);
refused(
	'the former default token',
	qr/ERROR:.*initial_cluster_token must not be the former default(?s:.*)HINT:.*pgraft\.initial_cluster_token.*openssl rand/,
	'pgraft.initial_cluster_token' => 'etcd-cluster');
ok(!$cluster->logged(1, qr/etcd-cluster/, $log_start),
	'the log does not show the token');

# Not set at all.
my $without_token = $good_conf;
ok($without_token =~ s/^\s*pgraft\.initial_cluster_token\b.*\n//mg,
	'the token is taken out of the configuration');
unlink $conf;
append_to_file($conf, $without_token);
refused('a token that is not set', qr/ERROR:.*initial_cluster_token must be set/);

# Timing.  The tick interval is 100 ms.
refused(
	'a heartbeat interval that is no multiple of the tick interval',
	qr/ERROR:.*timing(?s:.*)DETAIL:.*pgraft\.heartbeat_interval.*multiple/,
	'pgraft.heartbeat_interval' => 150);
refused(
	'an election timeout that is no multiple of the tick interval',
	qr/ERROR:.*timing(?s:.*)DETAIL:.*pgraft\.election_timeout.*multiple/,
	'pgraft.election_timeout' => 1050);
refused(
	'an election timeout below ten heartbeat intervals',
	qr/ERROR:.*timing(?s:.*)DETAIL:.*pgraft\.election_timeout.*ten times/,
	'pgraft.heartbeat_interval' => 200);

# TLS.  None of these gets as far as reading a certificate, but the last.
refused(
	'an https URL without a certificate',
	qr/ERROR:.*listen_peer_urls is an https/,
	'pgraft.listen_peer_urls' => 'https://127.0.0.1:' . $cluster->peer_port(1));
refused(
	'a certificate without its key',
	qr/pgraft\.cert_file and pgraft\.key_file must be set together/,
	'pgraft.cert_file' => '/nonexistent/server.crt');
refused(
	'a CA without a certificate',
	qr/pgraft\.trusted_ca_file is set, but pgraft\.cert_file/,
	'pgraft.trusted_ca_file' => '/nonexistent/ca.crt');
refused(
	'client certificates without a certificate of its own',
	qr/pgraft\.client_cert_auth is on, but pgraft\.cert_file/,
	'pgraft.client_cert_auth' => 'on');
refused(
	'client certificates without a CA',
	qr/pgraft\.client_cert_auth is on, but pgraft\.trusted_ca_file/,
	'pgraft.client_cert_auth' => 'on',
	'pgraft.cert_file' => '/nonexistent/server.crt',
	'pgraft.key_file' => '/nonexistent/server.key');
refused(
	'a certificate that does not exist',
	qr{cannot load the certificate /nonexistent/server\.crt},
	'pgraft.cert_file' => '/nonexistent/server.crt',
	'pgraft.key_file' => '/nonexistent/server.key');

# The client port.
refused(
	'a client URL without a port',
	qr/pgraft\.listen_client_urls: .* must have a host and a port/,
	'pgraft.listen_client_urls' => 'http://127.0.0.1');
refused(
	'an https client URL without a certificate',
	qr/pgraft\.listen_client_urls has an https:.*pgraft\.client_api_cert_file/,
	'pgraft.listen_client_urls' => 'https://127.0.0.1:2379');
refused(
	'a client certificate for a port without TLS',
	qr/TLS is configured for the client port, but pgraft\.listen_client_urls/,
	'pgraft.listen_client_urls' => 'http://127.0.0.1:2379',
	'pgraft.client_api_cert_file' => '/nonexistent/server.crt');
refused(
	'an address to advertise that nobody can connect to',
	qr/pgraft\.advertise_client_urls: clients cannot connect to/,
	'pgraft.listen_client_urls' => 'http://127.0.0.1:2379',
	'pgraft.advertise_client_urls' => 'http://0.0.0.0:2379');
refused(
	'a client password file that does not exist',
	qr{/nonexistent/passwords},
	'pgraft.listen_client_urls' => 'http://127.0.0.1:2379',
	'pgraft.client_api_password_file' => '/nonexistent/passwords');
refused(
	'limits for clients that are not authenticated',
	qr/pgraft\.client_api_access_file is set, but clients are not authenticated/,
	'pgraft.listen_client_urls' => 'http://127.0.0.1:2379',
	'pgraft.client_api_access_file' => '/nonexistent/access');

# A configuration that does not go with the raft state.
refused(
	'another cluster token than before',
	qr/belongs to a cluster with a different pgraft\.initial_cluster_token/,
	'pgraft.initial_cluster_token' => 'another-token');
refused(
	'the raft state of another node',
	qr/belongs to member 1 \("node1"\), not to this node, "node9"/,
	'pgraft.name' => 'node9',
	'pgraft.initial_cluster' => "node9:9=$url");
refused(
	'another member ID than before',
	qr/pgraft\.initial_cluster now gives it the member ID 2/,
	'pgraft.initial_cluster' => "node1:2=$url");

my $empty_dir = $cluster->raft_dir(1) . '_empty';
mkdir $empty_dir, 0700 or die "could not create directory: $!";
refused(
	'pgraft.force_new_cluster without raft state',
	qr/pgraft\.force_new_cluster failed: this node holds no raft state/,
	'pgraft.data_dir' => $empty_dir,
	'pgraft.force_new_cluster' => 'on');

# None of this may have harmed the node.
$cluster->start;
$cluster->wait_leader;
is($cluster->get(1, 'before'), 'kept', 'the store is what it was');
is($cluster->get(1, 'refused'), '', 'and has none of the refused writes');
is($cluster->put(1, 'after', 'x'), 't', 'the node accepts writes again');

done_testing();
