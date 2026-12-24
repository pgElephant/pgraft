
# Nodes come and go, and all are restarted in turn, while a client writes.  The
# log is kept short, so the new node starts from a snapshot.

use strict;
use warnings FATAL => 'all';

use PgraftCluster;
use Test::More;

my $cluster = PgraftCluster->new(
	nodes => 3,
	conf => {
		'pgraft.snapshot_count' => 100,
		'pgraft.max_log_entries' => 10
	});
$cluster->add_node(4);
$cluster->start_node($_) foreach 1 .. 3;
my $leader = $cluster->wait_leader(1 .. 3);
is($cluster->fill($leader, 'early', 250), 250, 'enough writes for a snapshot');
ok($cluster->wait_logged($leader, qr/compacted log to/), 'the log is compacted');

my $writer = $cluster->start_writer('load');
ok($writer->wait_more(10), 'writes arrive');

$cluster->start_node(4);
ok($cluster->add_learner(4), 'node4 is added as a learner');
ok($cluster->wait_logged(4, qr/installed snapshot at index/),
	'it starts from a snapshot');
ok($cluster->wait_members($_, '1=voter,2=voter,3=voter,4=learner'),
	"node$_ lists it")
  foreach 1 .. 4;
ok($cluster->wait_caught_up(4), 'it catches up while writes arrive');
is(join(' ', $cluster->missing(4, map { "early_$_" } 1 .. 250)),
	'', 'it has what was written before it came');

ok($cluster->promote(4), 'it is promoted');
ok($cluster->wait_members(4, '1=voter,2=voter,3=voter,4=voter'),
	'it knows that it is a voter');
ok($writer->wait_more(10), 'writes go on');

$leader = $cluster->wait_leader;
my ($old) = grep { $_ != 4 } $cluster->others($leader);
my @members = $cluster->others($old);
my $list = join ',', map { "$_=voter" } @members;
ok($cluster->remove($old), "node$old is removed");
$cluster->stop_node($old);
ok($cluster->wait_members($_, $list), "node$_ does not list it")
  foreach @members;
ok($writer->wait_more(10), 'writes go on');

foreach my $n (@members)
{
	$cluster->stop_node($n);
	$cluster->start_node($n);
	ok($cluster->wait_caught_up($n, grep { $_ != $n } @members),
		"node$n is back after a restart");
	$cluster->wait_leader(@members);
	ok($cluster->wait_members($n, $list), "node$n lists the same members");
	ok($writer->wait_more(10), 'writes go on');
}

# The removed node comes back, as a new member without its old state.
$cluster->reset_node($old);
$cluster->start_node($old);
ok($cluster->add_learner($old), "node$old is added again");
ok($cluster->wait_caught_up($old, @members), 'it catches up');
ok($cluster->promote($old), 'it is promoted');
ok($cluster->wait_members($_, '1=voter,2=voter,3=voter,4=voter'),
	"node$_ lists four voters")
  foreach 1 .. 4;

ok($writer->stop, 'the writer ends');
$cluster->wait_leader;
$cluster->check_writer($writer);

done_testing();
