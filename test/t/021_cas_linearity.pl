
# Clients increment one counter with pgraft.kv_put_if() while leadership moves.
# An increment that is lost, or made on top of a stale value, shows in the
# final value: it has to be the number of increments that succeeded, plus at
# most those whose outcome is not known.

use strict;
use warnings FATAL => 'all';

use PgraftCluster qw(wait_until spawn);
use PostgreSQL::Test::Utils;
use Test::More;
use Time::HiRes qw(sleep);

my $clients = 4;

my $cluster = PgraftCluster->new(nodes => 3, proxy => 1);
$cluster->start;
is($cluster->put($cluster->wait_leader, 'counter', '0'),
	't', 'the counter starts at zero');

my $results = "$PostgreSQL::Test::Utils::tmp_check/cas_$$.results";
my $stop_file = "$PostgreSQL::Test::Utils::tmp_check/cas_$$.stop";
my $parent = $$;
append_to_file($results, '');

# Read the counter and write the next value if nobody else has meanwhile.
my $increment = q{
SELECT n, coalesce(w.succeeded::text, 'null')
  FROM pgraft.kv_get_entry('counter') AS e,
       LATERAL (SELECT e.value::int + 1 AS n) AS next,
       LATERAL pgraft.kv_put_if('counter', n::text, e.mod_revision) AS w};

sub client
{
	my $leader;
	while (!-e $stop_file && getppid() == $parent)
	{
		$leader = $cluster->claimed_leader unless $leader;
		if (!$leader)
		{
			sleep 0.05;
			next;
		}

		my ($status, $out, $err) = $cluster->try_sql($leader, $increment);
		if ($status == 0 && $out =~ /^(\d+)\|(true|false|null)$/)
		{
			append_to_file($results, "$2 $1\n");
			$leader = undef if $2 eq 'null';
			next;
		}

		# Refused, or the server went away and nobody knows.
		append_to_file($results, "null ?\n")
		  unless $err =~ /only allowed on the leader|the transaction failed/;
		$leader = undef;
	}
	return;
}

sub count
{
	my ($result) = @_;
	return scalar grep { /^$result / } split /\n/, slurp_file($results);
}

# Wait for more increments to succeed.
sub progress
{
	my ($what) = @_;
	my $target = count('true') + 20;
	ok(wait_until("increments $what", sub { count('true') >= $target }),
		"increments succeed $what");
	return;
}

my @pids = map { spawn(\&client) } 1 .. $clients;
progress('at first');

foreach my $round (1 .. 2)
{
	# Handed over.  The leader may have changed by itself just now, so keep
	# trying.
	ok( wait_until(
			'a leadership transfer',
			sub {
				my $leader = $cluster->claimed_leader or return;
				my $to =
				  $cluster->sql($leader, 'SELECT pgraft.transfer_leadership()');
				return $to && $to != $leader;
			}),
		"round $round: leadership is transferred");
	progress('after a transfer');

	# Lost in a crash.
	my $leader = $cluster->wait_leader;
	$cluster->stop_node($leader, 'immediate');
	progress('after a crash');
	$cluster->start_node($leader);
	ok($cluster->wait_caught_up($leader), "round $round: node$leader is back");

	# Lost in a partition, with the old leader still there for the clients.
	$leader = $cluster->wait_leader;
	$cluster->proxy->isolate($leader);
	$cluster->wait_leader($cluster->others($leader));
	progress('during a partition');
	$cluster->proxy->heal_all;
	$cluster->wait_leader;
	progress('after it');
}

append_to_file($stop_file, '');
ok(PgraftCluster::reap($_), 'a client ends') foreach @pids;
$cluster->wait_leader;
ok($cluster->wait_identical, 'all nodes have the same store');

my ($succeeded, $conflicts, $unknown) = map { count($_) } qw(true false null);
note("$succeeded increments, $conflicts conflicts, $unknown unknown");
cmp_ok($conflicts, '>', 0, 'the clients did compete');

my @values = map { /^true (\d+)$/ ? $1 : () } split /\n/, slurp_file($results);
my %seen;
is(join(' ', grep { $seen{$_}++ } @values),
	'', 'no value was written by two successful increments');

my $final = $cluster->get(1, 'counter');
cmp_ok($final, '>=', $succeeded, 'no successful increment is lost');
cmp_ok($final, '<=', $succeeded + $unknown,
	'no increment was made that was not reported');

done_testing();
