
# A cluster that runs 2.0 or 2.1 is upgraded the way the release notes say:
# install the new files, restart each server and update the extension.
# PGRAFT_OLD_INSTALL is the installation with the old release that
# test/upgrade/install-old.sh makes.

use strict;
use warnings FATAL => 'all';

use File::Basename qw(dirname);
use PgraftCluster;
use PostgreSQL::Test::Utils;
use Test::More;

my $old = $ENV{PGRAFT_OLD_INSTALL}
  or plan skip_all => 'PGRAFT_OLD_INSTALL does not name an installation with an earlier release';
chomp(my $bindir = `pg_config --bindir`);
my $new = dirname($bindir);

# The release that the old installation has.
chomp(my $sharedir = `"$old/bin/pg_config" --sharedir`);
my ($from) = slurp_file("$sharedir/extension/pgraft.control") =~ /^default_version = '(.*)'/m;
like($from, qr/^2\.[01]$/, "the old installation has $from");

my $version = "SELECT extversion FROM pg_extension WHERE extname = 'pgraft'";

sub identity
{
	my ($cluster, $n) = @_;
	return -e $cluster->raft_dir($n) . '/pgraft_identity.json';
}

# Upgrade one node.
sub upgrade
{
	my ($cluster, $n) = @_;
	is($cluster->sql($n, $version), $from, "node$n has $from");
	ok(!identity($cluster, $n), "node$n: its state does not name the owner")
	  if $from eq '2.0';
	my $position = $cluster->log_position($n);
	$cluster->stop_node($n);
	$cluster->use_install($n, $new);
	$cluster->start_node($n);
	$cluster->sql_ok($n, 'ALTER EXTENSION pgraft UPDATE');
	is($cluster->sql($n, $version), '2.2', "node$n has 2.2");
	ok($cluster->logged($n, qr/initializing extension version 2\.2/, $position),
		"node$n runs the new library");
	return;
}

# One node at a time, while a client writes.  The log has been compacted, so
# the first keys and the members are in the snapshot only.
my $cluster = PgraftCluster->new(
	nodes => 3,
	install => $old,
	conf => { 'pgraft.snapshot_count' => 100 });
$cluster->prepare_log(1150, 'early', 100);
$cluster->start;
my $leader = $cluster->wait_leader;
ok($cluster->wait_logged($_, qr/compacted log to/), "node$_ compacts its log")
  foreach $cluster->nodes;
is($cluster->sql($leader, "SELECT pgraft.kv_delete('early_100')"),
	't', 'a key is deleted');

my $writer = $cluster->start_writer('upgrade');
foreach my $n ($cluster->others($leader), $leader)
{
	ok($writer->wait_more(5), 'writes arrive');
	upgrade($cluster, $n);
	ok($cluster->wait_caught_up($n), "node$n catches up");
	$cluster->wait_leader;
	ok(identity($cluster, $n), "node$n: the owner is recorded");
}
ok($writer->wait_more(5), 'writes go on after the upgrade');
ok($writer->stop, 'the writer ends');
$cluster->wait_leader;

# Not check_writer(): 2.0 could report a write as failed that happened later.
ok($cluster->wait_identical, 'all nodes have the same store');
foreach my $n ($cluster->nodes)
{
	is( join(' ',
			$cluster->missing($n, $writer->acked, map { "early_$_" } 1 .. 99)),
		'',
		"node$n has every write that was acknowledged");
	is($cluster->get($n, 'early_100'), '', "node$n does not have the deleted key");
	ok($cluster->wait_members($n, '1,2,3'), "node$n lists the members");
}
$cluster->stop_node($_) foreach $cluster->nodes;

# One node that never took a snapshot: everything is in the log.
my $single = PgraftCluster->new(nodes => 1, name => 'single_', install => $old);
$single->start;
$single->wait_leader;
is($single->fill(1, 'key', 5), 5, "writes with $from on a single node");
is($single->sql(1, "SELECT pgraft.kv_delete('key_5')"), 't', 'and a delete');
my $digest = $single->digest(1);
upgrade($single, 1);
$single->wait_leader;
ok(!$single->logged(1, qr/snapshotted at index/), 'there never was a snapshot');
is($single->digest(1), $digest, 'the store is the same with 2.2');
ok($single->wait_members(1, '1'), 'so are the members');
is($single->put(1, 'after', 'x'), 't', 'and it accepts writes');

done_testing();
