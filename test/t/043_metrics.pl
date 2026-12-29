# GET /metrics on three nodes: it agrees with the SQL views, needs what
# pgraft.client_api_metrics says, shows no keys or passwords, and answers
# without a leader and before the member has caught up.

use strict;
use warnings FATAL => 'all';

use EtcdClient qw(b64);
use PgraftCluster qw(wait_until);
use PostgreSQL::Test::Cluster;
use PostgreSQL::Test::Utils;
use Test::More;
use Time::HiRes qw(time);

my $cluster = PgraftCluster->new(nodes => 3);
my $passwords = PostgreSQL::Test::Utils::tempdir() . '/passwords';
append_to_file($passwords, "monitoring:hunter2\n");
chmod 0600, $passwords or die "chmod: $!";

my %port;
foreach my $n ($cluster->nodes)
{
	$port{$n} = PostgreSQL::Test::Cluster::get_free_port();
	$cluster->set_conf(
		$n,
		'pgraft.listen_client_urls' => "http://127.0.0.1:$port{$n}",
		'pgraft.client_api_password_file' => $passwords);
}

sub client
{
	my ($n) = @_;
	return EtcdClient->new(
		port => $port{$n},
		user => 'monitoring',
		password => 'hunter2');
}

# The samples of a node by name and labels, and the text.
sub scrape
{
	my ($n, $client) = @_;
	my ($status, $body) = ($client || client($n))->call('/metrics');
	return ({}, $status, '') if $status != 200;
	my $text = $body->{not_json};
	my %samples = map { /^([^#]\S*) (\S+)$/ ? ($1 => $2) : () } split /\n/, $text;
	return (\%samples, $status, $text);
}

$cluster->start;
my $leader = $cluster->wait_leader;
my ($follower, $third) = $cluster->others($leader);
ok( wait_until("node$_ to be ready",
		sub { (client($_)->call('/health'))[0] == 200 && client($_)->can_write }),
	"node$_ is ready") foreach $cluster->nodes;

# The state of raft and of the store.
ok(client($follower)->put("secret-key/$_", 'secret-value'), "put $_") foreach 1 .. 5;
foreach my $n ($cluster->nodes)
{
	my ($m, $status, $text) = scrape($n);
	is($status, 200, "node$n answers");
	is($m->{etcd_server_has_leader}, 1, 'it has a leader');
	is($m->{etcd_server_is_leader}, $n == $leader ? 1 : 0, 'and knows whether it is the leader');
	is($m->{pgraft_raft_leader_id}, $leader, 'and which member is');
	is($m->{pgraft_raft_term}, $cluster->term($n), 'the term is that of SQL');
	is($m->{pgraft_client_caught_up}, 1, 'it has caught up');
	is(scalar(grep { /^pgraft_peer_match_index/ } keys %$m),
		$n == $leader ? 2 : 0, 'only the leader has peers');
	unlike($text, qr/secret|hunter2|monitoring/, 'no key, value, user or password is shown');
}

ok( wait_until(
		'the figures of the store to agree with SQL',
		sub {
			my ($m) = scrape($follower);
			my $sql = $cluster->sql_ok($follower,
				'SELECT s.entries_applied, s.proposals, s.elections, s.leader_changes, k.total_bytes, k.num_entries'
				  . ' FROM pgraft.stats s, pgraft.kv_get_stats() k');
			return $sql eq join '|', map { defined $_ ? $_ : '' } @{$m}{
				qw(pgraft_entries_applied_total pgraft_raft_proposals_total
				  pgraft_raft_elections_total etcd_server_leader_changes_seen_total
				  pgraft_store_size_bytes pgraft_store_keys) };
		}),
	'the counters and the size of the store agree with SQL');
my ($before) = scrape($follower);
$cluster->sql_ok($follower, 'SELECT pgraft.stats_reset()');
my ($after) = scrape($follower);
cmp_ok($after->{pgraft_entries_applied_total},
	'>=', $before->{pgraft_entries_applied_total},
	'pgraft.stats_reset() does not set the counters back');

# Requests.
cmp_ok($after->{'pgraft_client_requests_total{endpoint="/kv/put",code="200"}'} || 0,
	'>=', 5, 'the puts are counted');
my $stranger = EtcdClient->new(port => $port{$follower});
is((scrape($follower, $stranger))[1], 401, 'without a password it is refused');
($after) = scrape($follower);
is($after->{'pgraft_client_requests_total{endpoint="/metrics",code="401"}'}, 1, 'which is counted');

# The setting.
$cluster->set_conf($follower, 'pgraft.client_api_metrics' => 'public');
$cluster->set_conf($third, 'pgraft.client_api_metrics' => 'off');
$cluster->restart_nodes($follower, $third);
ok(wait_until("node$_ to be ready", sub { (client($_)->call('/health'))[0] == 200 }),
	"node$_ is back") foreach $follower, $third;
is((scrape($follower, $stranger))[1], 200, 'public metrics need no password');
is(($stranger->call('/health'))[0], 401, 'but everything else does');
is((scrape($third))[1], 404, 'and none are served if they are off');

# One node of three, that has just been started: there is no leader, and it
# has not caught up.
$cluster->stop_node($_) foreach $cluster->nodes;
$cluster->start_node($follower);
ok(wait_until('the metrics without a leader', sub { (scrape($follower))[1] == 200 }),
	'a lone member answers');
my $start = time();
($after) = scrape($follower);
cmp_ok(time() - $start, '<', 5, 'without waiting');
is($after->{etcd_server_has_leader}, 0, 'it has no leader');
is($after->{pgraft_client_caught_up}, 0, 'and has not caught up');
is((client($follower)->call('/health'))[0], 503, 'which /health reports as well');
ok( wait_until(
		'the size of the store', sub { ((scrape($follower))[0]->{pgraft_store_keys} || 0) >= 5 }),
	'the store it has is measured all the same');

done_testing();
