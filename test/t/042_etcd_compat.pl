# The same requests to a real etcd and to pgraft must get the same answers,
# and the etcd3 client of an unmodified Patroni must work with pgraft.
#
# The first part needs etcd 3.5 or later, by default the etcd in PATH.  The
# second needs a Python that can import patroni, by default python3.  Without
# them these parts are skipped.  To name others give ETCD and PYTHON as
# arguments of make, not in the environment: PostgreSQL's makefiles set PYTHON
# themselves.

use strict;
use warnings FATAL => 'all';

use EtcdClient qw(b64);
use File::Basename qw(dirname);
use IPC::Run ();
use JSON::PP;
use PgraftCluster qw(wait_until);
use PostgreSQL::Test::Cluster;
use PostgreSQL::Test::Utils;
use Test::More;

my $true = JSON::PP::true;

sub works
{
	my @command = @_;
	my $output;
	return eval { IPC::Run::run(\@command, '<', \undef, '>&', \$output); };
}
my $etcd = $ENV{ETCD} || 'etcd';
my $python = $ENV{PYTHON} || 'python3';
my $have_etcd = works($etcd, '--version');
my $have_patroni = works($python, '-c', 'import patroni.dcs.etcd3');
plan skip_all => 'neither etcd nor Patroni is installed'
  unless $have_etcd || $have_patroni;

my $dir = PostgreSQL::Test::Utils::tempdir();
my $passwords = "$dir/passwords";
append_to_file($passwords, "patroni:secret\n");
chmod 0600, $passwords or die "chmod: $!";

my $cluster = PgraftCluster->new(nodes => 1);
my $port = PostgreSQL::Test::Cluster::get_free_port();
$cluster->set_conf(1, 'pgraft.listen_client_urls' => "http://127.0.0.1:$port");
$cluster->start;
$cluster->wait_leader;
my $pgraft = EtcdClient->new(port => $port);
wait_until('pgraft to be ready', sub { ($pgraft->call('/health'))[0] == 200 })
  or BAIL_OUT('the client port does not answer');

# Take out what no two clusters have in common.
sub normalized
{
	my ($value) = @_;
	if (ref $value eq 'HASH')
	{
		return {
			map { $_ => normalized($value->{$_}) }
			grep { !/^(cluster_id|member_id|raft_term)$/ } keys %$value
		};
	}
	return [ map { normalized($_) } @$value ] if ref $value eq 'ARRAY';
	return $value;
}

# In an error the code and the message count.  etcd leaves out or adds other
# members from version to version.
sub answer
{
	my ($status, $body) = @_;
	my $error = ref $body->{error} eq 'HASH' ? $body->{error} : $body;
	$body = {
		code => $error->{code} || $error->{grpc_code},
		message => $error->{message}
	  }
	  if $status >= 400;
	return { status => $status, body => normalized($body) };
}

SKIP:
{
	skip 'etcd is not installed', 1 unless $have_etcd;

	my $etcd_port = PostgreSQL::Test::Cluster::get_free_port();
	my $peer_port = PostgreSQL::Test::Cluster::get_free_port();
	my $log = '';
	my $server = IPC::Run::start(
		[
			$etcd,
			'--data-dir' => "$dir/etcd",
			'--listen-client-urls' => "http://127.0.0.1:$etcd_port",
			'--advertise-client-urls' => "http://127.0.0.1:$etcd_port",
			'--listen-peer-urls' => "http://127.0.0.1:$peer_port",
			'--initial-advertise-peer-urls' => "http://127.0.0.1:$peer_port",
			'--initial-cluster' => "default=http://127.0.0.1:$peer_port"
		],
		'<', \undef, '>&', \$log);
	my $real = EtcdClient->new(port => $etcd_port);
	my $ready = wait_until('etcd to answer', sub { ($real->call('/health'))[0] == 200 });
	if (!$ready)
	{
		$server->kill_kill;
		fail('etcd starts');
		diag($log);
		skip 'etcd did not start', 1;
	}

	my %a = (key => b64('a'));
	my %all = (key => b64("\0"), range_end => b64("\0"));
	my $long = 60 * 60;

	# Both stores are new, so the revisions are the same as well.
	my @requests = (
		[ 'range of nothing', '/v3/kv/range', {%a} ],
		[ 'range without a key', '/v3/kv/range', {} ],
		[ 'put', '/v3/kv/put', { %a, value => b64('1') } ],
		[ 'put again', '/v3/kv/put', { %a, value => b64('2'), prev_kv => $true } ],
		[ 'put of nothing', '/v3/kv/put', { key => b64('empty') } ],
		[ 'put without a key', '/v3/kv/put', { value => b64('1') } ],
		[ 'put of bytes', '/v3/kv/put', { key => b64("b\0\xff"), value => b64("\0\1\xff") } ],
		[ 'put with an unknown lease', '/v3/kv/put', { %a, lease => 4711 } ],
		[ 'range of a key', '/v3/kv/range', {%a} ],
		[ 'range of all', '/v3/kv/range', {%all} ],
		[ 'range with a limit', '/v3/kv/range', { %all, limit => 2 } ],
		[ 'range of keys only', '/v3/kv/range', { %all, keys_only => $true } ],
		[ 'range that counts', '/v3/kv/range', { %all, count_only => $true } ],
		[ 'range by revision, last first', '/v3/kv/range', { %all, sort_order => 'DESCEND', sort_target => 'MOD' } ],
		[ 'range by version', '/v3/kv/range', { %all, sort_order => 'ASCEND', sort_target => 'VERSION', limit => 1 } ],
		[ 'range by value', '/v3/kv/range', { %all, sort_order => 1, sort_target => 4 } ],
		[ 'range with a least revision', '/v3/kv/range', { %all, min_mod_revision => 4 } ],
		[ 'range in the past', '/v3/kv/range', { %a, revision => 2 } ],
		[ 'range in the future', '/v3/kv/range', { %a, revision => 1000 } ],
		[ 'range that is empty', '/v3/kv/range', { key => b64('b'), range_end => b64('a') } ],
		[ 'serializable range', '/v3/kv/range', { %a, serializable => $true } ],
		[ 'names in the other spelling', '/v3/kv/range', { key => b64('a'), rangeEnd => b64('c'), keysOnly => $true } ],
		[ 'txn that holds', '/v3/kv/txn', {
				compare => [ { %a, target => 'VALUE', value => b64('2') }, { %a, target => 'VERSION', result => 'GREATER', version => 1 } ],
				success => [ { request_put => { %a, value => b64('3'), prev_kv => $true } }, { request_range => {%a} } ] } ],
		[ 'txn that does not', '/v3/kv/txn', {
				compare => [ { %a, target => 'CREATE', create_revision => 0 } ],
				success => [ { request_put => {%a} } ] } ],
		[ 'nested txn', '/v3/kv/txn', {
				compare => [ { %a, target => 'VALUE', value => b64('x') } ],
				failure => [ { request_txn => {
							compare => [ { key => b64('n'), target => 'CREATE', create_revision => 0 } ],
							success => [ { request_put => { key => b64('n'), value => b64('1') } } ] } } ] } ],
		[ 'txn with a compare of a range', '/v3/kv/txn', { compare => [ { %all, target => 'MOD', result => 'LESS', mod_revision => 100 } ] } ],
		[ 'txn with a key put twice', '/v3/kv/txn', { success => [ { request_put => {%a} }, { request_put => {%a} } ] } ],
		[ 'txn with too many operations', '/v3/kv/txn', { success => [ map { { request_range => {%a} } } 1 .. 129 ] } ],
		[ 'txn with nothing in it', '/v3/kv/txn', {} ],
		[ 'grant', '/v3/lease/grant', { ID => 42, TTL => $long } ],
		[ 'grant of the same lease', '/v3/lease/grant', { ID => 42, TTL => $long } ],
		[ 'grant of too long a lease', '/v3/lease/grant', { ID => 43, TTL => '9000000001' } ],
		[ 'put with a lease', '/v3/kv/put', { key => b64('l'), value => b64('1'), lease => '42' } ],
		[ 'range of a key with a lease', '/v3/kv/range', { key => b64('l') } ],
		[ 'compare of a lease', '/v3/kv/txn', { compare => [ { key => b64('l'), target => 'LEASE', lease => 42 } ] } ],
		[ 'keepalive', '/v3/lease/keepalive', { ID => 42 } ],
		[ 'keepalive of no lease', '/v3/lease/keepalive', { ID => 41 } ],
		[ 'time to live of no lease', '/v3/lease/timetolive', { ID => 41 } ],
		[ 'leases', '/v3/lease/leases', {} ],
		[ 'revoke', '/v3/lease/revoke', { ID => 42 } ],
		[ 'revoke of no lease', '/v3/lease/revoke', { ID => 42 } ],
		[ 'range of a key whose lease was revoked', '/v3/kv/range', { key => b64('l') } ],
		[ 'delete', '/v3/kv/deleterange', { %a, prev_kv => $true } ],
		[ 'delete of nothing', '/v3/kv/deleterange', {%a} ],
		[ 'delete without a key', '/v3/kv/deleterange', {} ],
		[ 'delete of all', '/v3/kv/deleterange', {%all} ],
		[ 'authentication that is off', '/v3/auth/authenticate', { name => 'a', password => 'b' } ]);
	foreach my $request (@requests)
	{
		my ($what, $path, $message) = @$request;
		is_deeply(
			answer($pgraft->call($path, $message)),
			answer($real->call($path, $message)),
			"same answer as etcd: $what");
	}

	# The first messages of a watch from the start.
	foreach my $create (
		{ %all, start_revision => 2 },
		{ %all, start_revision => 2, prev_kv => $true, filters => ['NOPUT'] },
		{ key => b64('b'), range_end => b64('a') })
	{
		my @got;
		foreach my $client ($pgraft, $real)
		{
			my $watch = $client->watch($create);
			my ($first, @events) = ($watch->next);
			while (!$first->{result}{canceled})
			{
				my $message = $watch->next(2) or last;
				push @events, @{ $message->{result}{events} || [] };
			}
			$watch->close;
			$first = $first->{result};
			push @got, normalized({
					created => $first->{created}, canceled => $first->{canceled},
					watch_id => $first->{watch_id}, revision => $first->{header}{revision},
					events => \@events });
		}
		is_deeply($got[0], $got[1], 'same watch as etcd: ' . encode_json($create));
	}
	$server->kill_kill;
}

SKIP:
{
	skip 'Patroni is not installed', 1 unless $have_patroni;

	$cluster->set_conf(1, 'pgraft.client_api_password_file' => $passwords);
	$cluster->restart_nodes(1);
	$cluster->wait_leader;
	my $client = EtcdClient->new(port => $port, user => 'patroni', password => 'secret');
	wait_until('pgraft to be ready', sub { ($client->call('/health'))[0] == 200 });

	# The script prints "ok name" or "not ok name: reason" for each call.
	my $script = dirname(__FILE__) . '/../etcd/patroni_calls.py';
	my ($out, $err) = ('', '');
	my $done = IPC::Run::run([ $python, $script, "127.0.0.1:$port", 'patroni', 'secret' ],
		'<', \undef, '>', \$out, '2>', \$err, IPC::Run::timeout(120));
	foreach my $line (split /\n/, $out)
	{
		ok($1 eq 'ok', "Patroni: $2") if $line =~ /^(ok|not ok) (.*)$/;
	}
	ok($done, 'the script with Patroni\'s calls ran to its end') or diag($err);
}

$cluster->stop_node(1);
done_testing();
