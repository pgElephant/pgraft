
# Settings that raft accepts, but that do not do what whoever set them expects.
# The node runs, and the server log has to say so, once.

use strict;
use warnings FATAL => 'all';

use PgraftCluster qw(holds_for);
use PostgreSQL::Test::Utils;
use Test::More;

my $cluster = PgraftCluster->new(nodes => 1);
my $conf = $cluster->pg(1)->data_dir . '/postgresql.conf';
my $good_conf = slurp_file($conf);

# How often something is in the log after a position.
sub times_logged
{
	my ($regex, $position) = @_;
	my $log = slurp_file($cluster->pg(1)->logfile, $position);
	my @found = $log =~ /$regex/g;
	return scalar @found;
}

my $no_effect = qr/WARNING:  pgraft: "[^"]+" is set but has no effect/;
my $default_token = qr/WARNING:  pgraft: initial_cluster_token has its default value/;
my $needs_restart = qr/WARNING:  pgraft: "[^"]+" was changed from/;

# Every setting that does nothing, with another value than its default.
my %unused = (
	'pgraft.initial_advertise_peer_urls' => 'http://localhost:2390',
	'pgraft.listen_client_urls' => 'http://localhost:2389',
	'pgraft.advertise_client_urls' => 'http://localhost:2389',
	'pgraft.listen_metrics_urls' => 'http://localhost:2391',
	'pgraft.metrics' => 'extensive',
	'pgraft.quota_backend_bytes' => 2097152,
	'pgraft.max_request_bytes' => 2048,
	'pgraft.log_level' => 'debug',
	'pgraft.log_outputs' => 'stderr',
	'pgraft.log_package_levels' => 'raft=debug',
	'pgraft.max_snapshots' => 6,
	'pgraft.max_wals' => 6,
	'pgraft.auto_compaction_mode' => 'revision',
	'pgraft.auto_compaction_retention' => '1',
	'pgraft.compaction_batch_limit' => 2000,
	'pgraft.max_log_entries' => 20000,
	'pgraft.batch_size' => 200,
	'pgraft.max_batch_delay' => 20);
my %unused_tls = (
	'pgraft.client_cert_auth' => 'on',
	'pgraft.trusted_ca_file' => '/nonexistent/ca.crt',
	'pgraft.cert_file' => '/nonexistent/server.crt',
	'pgraft.key_file' => '/nonexistent/server.key',
	'pgraft.client_cert_file' => '/nonexistent/client.crt',
	'pgraft.client_key_file' => '/nonexistent/client.key',
	'pgraft.peer_trusted_ca_file' => '/nonexistent/ca.crt',
	'pgraft.peer_cert_file' => '/nonexistent/peer.crt',
	'pgraft.peer_key_file' => '/nonexistent/peer.key',
	'pgraft.peer_client_cert_auth' => 'on',
	'pgraft.peer_cert_allowed_cn' => 'peer',
	'pgraft.peer_cert_allowed_hostname' => 'on',
	'pgraft.cipher_suites' => 'TLS_AES_128_GCM_SHA256',
	'pgraft.cors' => '*',
	'pgraft.host_whitelist' => 'localhost');

$cluster->set_conf(1, %unused, %unused_tls);
$cluster->start;
$cluster->wait_leader;
foreach my $name (sort keys %unused)
{
	is( times_logged(
			qr/WARNING:  pgraft: "\Q$name\E" is set but has no effect\n.*DETAIL:  pgraft accepts this setting for compatibility/,
			0),
		1,
		"$name: a warning");
}
foreach my $name (sort keys %unused_tls)
{
	is( times_logged(
			qr/WARNING:  pgraft: "\Q$name\E" is set but has no effect\n.*DETAIL:  TLS is not implemented/,
			0),
		1,
		"$name: a warning that there is no TLS");
}
is(times_logged($no_effect, 0), keys(%unused) + keys(%unused_tls),
	'there are no others');
is(times_logged($default_token, 0), 0, 'nor one about the token');
is($cluster->put(1, 'key', 'x'), 't', 'the node accepts writes');
$cluster->stop_node(1);

# The settings that are read only when raft starts, changed by a reload.
unlink $conf;
append_to_file($conf, $good_conf);
my $position = $cluster->log_position(1);
$cluster->start_node(1);
$cluster->wait_leader;
is(times_logged($no_effect, $position), 0,
	'no warning for settings that are not set');

$position = $cluster->log_position(1);
$cluster->set_conf(
	1,
	'pgraft.election_timeout' => 2000,
	'pgraft.heartbeat_interval' => 200,
	'pgraft.snapshot_count' => 5000);
$cluster->pg(1)->reload;
my %changed = (
	'pgraft.election_timeout' => 'from 1000 to 2000',
	'pgraft.heartbeat_interval' => 'from 100 to 200',
	'pgraft.snapshot_count' => 'from 10000 to 5000');
foreach my $name (sort keys %changed)
{
	ok( $cluster->wait_logged(
			1,
			qr/WARNING:  pgraft: "\Q$name\E" was changed $changed{$name}, but the change takes effect only after a restart/,
			$position),
		"$name: a reload warns that it needs a restart");
}
$position = $cluster->log_position(1);
$cluster->pg(1)->reload;
ok($cluster->wait_logged(1, qr/received SIGHUP/, $position), 'another reload');
ok(holds_for(1, sub { !$cluster->logged(1, $needs_restart, $position) }),
	'it does not repeat the warning');
ok($cluster->is_leader(1), 'raft went on through both');

$position = $cluster->log_position(1);
$cluster->restart_nodes(1);
$cluster->wait_leader;
ok( $cluster->logged(
		1, qr/election_timeout=2000ms, heartbeat_interval=200ms/, $position),
	'a restart applies the new values');
ok(!$cluster->logged(1, $needs_restart, $position), 'and does not warn');
$cluster->stop_node(1);

# The default token, written out and not set at all.  Each time it is a new
# cluster, because raft state is not used with another token.
my $without_token = $good_conf;
ok($without_token =~ s/^\s*pgraft\.initial_cluster_token\b.*\n//mg,
	'the token is taken out of the configuration');
foreach my $case (
	[ 'written', "${good_conf}pgraft.initial_cluster_token = 'etcd-cluster'\n" ],
	[ 'unset', $without_token ])
{
	my ($what, $text) = @$case;
	my $dir = $cluster->raft_dir(1) . "_$what";
	mkdir $dir, 0700 or die "could not create directory: $!";
	unlink $conf;
	append_to_file($conf, $text);
	$cluster->set_conf(1, 'pgraft.data_dir' => $dir);

	$position = $cluster->log_position(1);
	$cluster->start_node(1);
	$cluster->wait_leader;
	is( times_logged(
			qr/$default_token.*\n.*DETAIL:  Anyone who can reach the peer port.*\n.*HINT:  .*openssl rand -hex 32/,
			$position),
		1,
		"default token, $what: one warning");
	ok(!$cluster->logged(1, qr/etcd-cluster/, $position),
		"default token, $what: the log does not show it");
	is($cluster->put(1, 'key', 'x'), 't', "default token, $what: raft runs");
	$cluster->stop_node(1);
}

done_testing();
