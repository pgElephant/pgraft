
# Clients read and write on all nodes at once, over SQL and over the client
# port, while the network, the servers, the leadership and the membership
# change under them, several at a time.  Everything the clients asked and were
# told is recorded, and a checker, test/linearizability, looks for an order of
# the operations that explains it.
#
# The faults and the operations are derived from a seed.  It is chosen at
# random and printed if the test fails; these repeat a run, or make a long one:
#
#   PGRAFT_CHAOS_SEED     the seed, a whole number
#   PGRAFT_CHAOS_SECONDS  how long the faults go on (default 40)

use strict;
use warnings FATAL => 'all';

use File::Path qw(remove_tree);
use FindBin;
use PgraftChaos;
use PgraftCluster qw(wait_until);
use PgraftWorkload;
use EtcdClient;
use PostgreSQL::Test::Cluster;
use PostgreSQL::Test::Utils;
use Test::More;

my $seconds = $ENV{PGRAFT_CHAOS_SECONDS} || 40;
my $seed = $ENV{PGRAFT_CHAOS_SEED};
$seed = (time() * 1000 + $$) % 1_000_000_000 unless defined $seed && $seed ne '';
die "PGRAFT_CHAOS_SEED must be a whole number\n" unless $seed =~ /^\d+$/;
die "PGRAFT_CHAOS_SECONDS must be a whole number\n" unless $seconds =~ /^\d+$/;

# Below the logs, which CI keeps when a test fails.
my $history = "$PostgreSQL::Test::Utils::log_path/070_chaos_history";

# However the test ends.
END
{
	my $exit_code = $?;
	diag("the seed was $seed; to repeat this run:\n"
		  . "  make tapcheck PROVE_TESTS=test/t/070_chaos.pl PROVE_FLAGS=-v "
		  . "PGRAFT_CHAOS_SEED=$seed PGRAFT_CHAOS_SECONDS=$seconds\n"
		  . "the history of the clients is in $history")
	  if defined $seed && ($exit_code != 0 || !Test::More->builder->is_passing);
	$? = $exit_code;
}

# Build the checker first: without it there is no point in the rest.
my $checker = "$PostgreSQL::Test::Utils::tmp_check/linearizability";
my $go = $ENV{GO} || 'go';
is( system("cd '$FindBin::RealBin/../linearizability' && '$go' build -o '$checker' ."),
	0, 'the checker is built')
  or BAIL_OUT('test/linearizability cannot be built');

my $cluster = PgraftCluster->new(
	nodes => 3,
	proxy => 1,
	conf => {
		# Snapshots, so that nodes that were away or are new catch up from one.
		'pgraft.snapshot_count' => 300,
		'pgraft.max_log_entries' => 50
	});
$cluster->add_node(4);
my %port;
foreach my $n ($cluster->nodes)
{
	$port{$n} = PostgreSQL::Test::Cluster::get_free_port();
	$cluster->set_conf(
		$n,
		'pgraft.listen_client_urls' => "http://127.0.0.1:$port{$n}",
		'pgraft.client_api_request_timeout' => 3000);
}

my $chaos = PgraftChaos->new($cluster, seed => $seed, seconds => $seconds);
note("seed $seed, $seconds seconds; the plan:\n", $chaos->plan);
is( PgraftChaos->new($cluster, seed => $seed, seconds => $seconds)->plan,
	$chaos->plan, 'the seed gives the same plan again');

$cluster->start;
$cluster->wait_leader(1 .. 3);
foreach my $n (1 .. 3)
{
	# Writes are refused until the leader has heard from every member.
	my $client = EtcdClient->new(port => $port{$n});
	ok( wait_until(
			"the client port of node$n",
			sub { ($client->call('/health'))[0] == 200 && $client->can_write }),
		"node$n serves clients");
}

remove_tree($history);
mkdir $history or die "could not create $history: $!";
my $workload = PgraftWorkload->new(
	$cluster,
	seed => $seed,
	ports => \%port,
	directory => $history);
$workload->start(sql => 4, http => 4);
ok($workload->wait_more(20), 'the clients are at work');

$chaos->run;
ok($chaos->finish, 'after the faults all four nodes are voters');
$cluster->wait_leader;
ok($workload->wait_more(20), 'the clients work again');
ok($workload->stop, 'the clients end');

# The checker sees these reads after all other operations, so they have to show
# every write that was confirmed.
ok($cluster->wait_identical, 'all nodes have the same store');
$workload->read_everything($_) foreach $cluster->nodes;

my %count = $workload->counts;
note("$_: $count{$_}") foreach sort keys %count;
foreach my $kind (
	'consistent read', 'consistent prefix read',
	'local read', 'local prefix read',
	'put', 'delete',
	'conditional put', 'conditional delete',
	'prefix delete', 'transaction')
{
	my $ok = ($count{"sql $kind ok"} || 0) + ($count{"http $kind ok"} || 0);
	cmp_ok($ok, '>', 0, "a $kind succeeded");
}
foreach my $via (qw(sql http))
{
	cmp_ok($count{"$via transaction ok"} || 0,
		'>', 0, "a transaction succeeded over $via");
}

# Exit status 2 says that the checker gave up, which is a failure too.
open my $run, '-|', $checker, $workload->files or die "could not run $checker: $!";
my $verdict = do { local $/; <$run> };
close $run;
is($? >> 8, 0, 'the history is linearizable')
  or diag($verdict);
note($verdict);

done_testing();
