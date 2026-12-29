# The official Go client of etcd, unmodified, with a cluster of three nodes:
# reads, writes, transactions, watches, leases, locks and elections over gRPC,
# also while the leader is changed or crashes.
#
# test/etcd/client has the program that uses the client.  It is built here,
# which needs the go command and the modules in its go.mod, from the module
# cache or the network.  Without a go command the test is skipped; to name
# another one give GO as an argument of make.

use strict;
use warnings FATAL => 'all';

use EtcdClient;
use File::Basename qw(dirname);
use IPC::Run ();
use PgraftCluster qw(wait_until);
use PostgreSQL::Test::Cluster;
use PostgreSQL::Test::Utils;
use Test::More;

my $go = $ENV{GO} || 'go';
my $output;
plan skip_all => 'go is not installed'
  unless eval { IPC::Run::run([ $go, 'version' ], '<', \undef, '>&', \$output); };

my $dir = PostgreSQL::Test::Utils::tempdir();
my $program = "$dir/client.test";
my $source = dirname(__FILE__) . '/../etcd/client';
if (!IPC::Run::run([ $go, 'test', '-mod=readonly', '-c', '-o', $program, '.' ],
		'<', \undef, '>&', \$output, init => sub { chdir $source or die "chdir: $!"; }))
{
	diag($output);
	BAIL_OUT('the client of etcd cannot be built');
}

my $passwords = "$dir/passwords";
append_to_file($passwords, "app:secret\n");
chmod 0600, $passwords or die "chmod: $!";

my $cluster = PgraftCluster->new(nodes => 3);
my %port;
foreach my $n ($cluster->nodes)
{
	$port{$n} = PostgreSQL::Test::Cluster::get_free_port();
	$cluster->set_conf(
		$n,
		'pgraft.listen_client_urls' => "http://127.0.0.1:$port{$n}",
		'pgraft.client_api_password_file' => $passwords);
}
$cluster->start;
$cluster->wait_leader;
foreach my $n ($cluster->nodes)
{
	my $client =
	  EtcdClient->new(port => $port{$n}, user => 'app', password => 'secret');
	ok(wait_until("node$n to accept writes", sub { $client->can_write }),
		"node$n accepts writes");
}

ok($cluster->wait_version(3), 'the cluster supports users in the store');

# What the program asks for between its steps.
my $down;
my %change = (
	transfer => sub {
		return wait_until(
			'a transfer of leadership',
			sub {
				my $leader = $cluster->leader or return 0;
				my ($status) = $cluster->try_sql($leader,
					'SELECT pgraft.transfer_leadership()');
				return $status == 0;
			});
	},
	crash => sub {
		$down = $cluster->wait_leader;
		$cluster->stop_node($down, 'immediate');
		return $cluster->wait_leader($cluster->others($down));
	},
	restart => sub {
		$cluster->start_node($down);
		return $cluster->wait_leader;
	});

my ($in, $out) = ('', '');
my $running = IPC::Run::start(
	[
		$program, '-test.v', '-test.timeout=15m', '-control', '-auth',
		'-user' => 'app',
		'-password' => 'secret',
		'-endpoints' => join(',', map { "http://127.0.0.1:$port{$_}" } $cluster->nodes)
	],
	'<', \$in, '>&', \$out,
	IPC::Run::timeout(1000));

my $tests = 0;
my $line = sub {
	my ($text) = @_;
	note($text);
	if ($text =~ /^\@(\w+)$/)
	{
		my $done = $change{$1} && $change{$1}->();
		$in .= $done ? "done\n" : "failed\n";
	}
	elsif ($text =~ /^\s*--- (PASS|FAIL|SKIP): (\S+)/)
	{
		is($1, 'PASS', $2);
		$tests++;
	}
};
my $ended = eval {
	while ($running->pumpable)
	{
		$running->pump;
		$line->($1) while $out =~ s/^(.*?)\r?\n//;
	}
	$running->finish;
};
diag($@) if $@;
$running->kill_kill unless defined $ended;
$line->($_) foreach split /\n/, $out;
ok($ended, 'the program succeeds');
cmp_ok($tests, '>=', 10, 'its tests were run');

done_testing();
