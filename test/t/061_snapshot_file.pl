
# Snapshot files: exported while a client writes, checked, and used to start a
# new cluster on some of the nodes while a member of the old one still runs.
# The files, tokens and settings that must be refused are, and members that
# started from different files do not mix.

use strict;
use warnings FATAL => 'all';

use File::Copy qw(copy);
use File::Path qw(remove_tree);
use PgraftCluster qw(holds_for);
use PostgreSQL::Test::Utils;
use Test::More;

my $cluster = PgraftCluster->new(nodes => 3, token => 'the-old-token');
my $backup = PostgreSQL::Test::Utils::tempdir();
$cluster->start;
my $leader = $cluster->wait_leader;

# The keys with their values and revisions at a store revision.
sub contents_at
{
	my ($n, $revision) = @_;
	return $cluster->sql_ok(
		$n, qq{
SELECT count(*) || ':' || md5(string_agg(concat_ws('|', key, value, create_revision,
                                                   mod_revision, version),
                                         ',' ORDER BY key COLLATE "C"))
  FROM pgraft.kv_get_prefix('', at_revision => $revision)});
}

# Export on a node and return the revision of the snapshot.
sub export
{
	my ($n, $file) = @_;
	return $cluster->sql_ok($n,
		"SELECT revision FROM pgraft.snapshot_export('$file', consistent => true)");
}

# Give a stopped node an empty raft directory and start it with these settings.
sub start_anew
{
	my ($n, %conf) = @_;
	my $dir = $cluster->raft_dir($n);
	remove_tree($dir);
	mkdir $dir, 0700 or die "could not create directory: $!";
	$cluster->set_conf($n, %conf);
	my $position = $cluster->log_position($n);
	$cluster->start_node($n);
	return $position;
}

is($cluster->fill($leader, 'early', 50), 50, 'writes before the snapshot');
$cluster->sql_ok($leader, 'SELECT pgraft.lease_grant(3600, 11), pgraft.lease_grant(20, 12)');
$cluster->sql_ok($leader, "SELECT pgraft.kv_put('long', 'x', 11), pgraft.kv_put('short', 'x', 12)");

# Under load.
my $writer = $cluster->start_writer('load');
ok($writer->wait_more(20), 'writes arrive');
my @before = $writer->acked;
my $revision = export($leader, "$backup/a");
ok($revision > 0, 'a snapshot is exported on the leader');
ok($writer->wait_more(10), 'writes go on');
my ($follower) = $cluster->others($leader);
my $later = export($follower, "$backup/b");
ok($later > $revision, 'and one on a follower, later');
$writer->stop;
$cluster->check_writer($writer);

is( $cluster->sql_ok(
		1, "SELECT revision, cluster_id = pgraft.get_cluster_id(), leases FROM pgraft.snapshot_verify('$backup/a')"),
	"$revision|t|2",
	'the check shows what is in it');
is((stat "$backup/a")[2] & 07777, 0600, 'only the server may read the file');
my $contents = contents_at($leader, $revision);
my $old_id = $cluster->sql($leader, 'SELECT pgraft.get_cluster_id()');

# Damaged files.
my $data = slurp_file("$backup/a");
my %damaged = (
	'cut' => substr($data, 0, length($data) - 100),
	'longer' => $data . 'x',
	'changed' => $data,
	'version' => $data,
	'empty' => '');
substr($damaged{changed}, length($data) / 2, 1) ^= "\x01";
substr($damaged{version}, 12, 1) ^= "\x40";
my %message = (
	cut => qr/has the wrong length/,
	longer => qr/has the wrong length/,
	changed => qr/checksum mismatch/,
	version => qr/has format version \d+, but this release/,
	empty => qr/is not a pgraft snapshot file/);
foreach my $kind (sort keys %damaged)
{
	open my $out, '>:raw', "$backup/$kind" or die "could not create file: $!";
	print $out $damaged{$kind};
	close $out or die "could not write file: $!";
	my ($status, undef, $stderr) =
	  $cluster->try_sql(1, "SELECT pgraft.snapshot_verify('$backup/$kind')");
	ok($status != 0 && $stderr =~ $message{$kind}, "a damaged file is refused: $kind")
	  or diag($stderr);
}

# On a node that has raft state the setting is refused, and harms nothing.
$cluster->stop_node(1);
$cluster->set_conf(1, 'pgraft.initial_snapshot' => "$backup/a");
my $position = $cluster->log_position(1);
$cluster->start_node(1);
ok( $cluster->wait_logged(
		1, qr/pgraft\.initial_snapshot refused: this node already has raft state/, $position),
	'a node with raft state is not restored');
$cluster->stop_node(1);
$cluster->set_conf(1, 'pgraft.initial_snapshot' => '');
$cluster->start_node(1);
$cluster->wait_leader;
ok($cluster->wait_identical, 'and still has its store');

# The new cluster, on two of the nodes.  Node 1 goes on as it was.
$cluster->stop_node($_) foreach 2, 3;
$position = start_anew(2, 'pgraft.initial_snapshot' => "$backup/a");
ok( $cluster->wait_logged(
		2, qr/initial_cluster_token is that of the cluster the snapshot was taken in/, $position),
	'the token of the old cluster is refused');
$cluster->stop_node(2);
$position = start_anew(
	2,
	'pgraft.initial_snapshot' => "$backup/changed",
	'pgraft.initial_cluster_token' => 'the-new-token');
ok($cluster->wait_logged(2, qr/initial_snapshot refused: checksum mismatch/, $position),
	'a damaged file is refused');
ok(!$cluster->raft_running(2), 'raft does not run then');
$cluster->stop_node(2);

my %new = (
	'pgraft.initial_snapshot' => "$backup/a",
	'pgraft.initial_cluster_token' => 'the-new-token');
$position = start_anew($_, %new) foreach 2, 3;
$leader = $cluster->wait_leader(2, 3);
ok($cluster->wait_members($_, '1=voter,2=voter,3=voter'), "node$_ lists the new members")
  foreach 2, 3;
is(contents_at($_, $revision), $contents, "node$_ has the keys, values and revisions")
  foreach 2, 3;
is(join(' ', $cluster->missing($leader, @before)),
	'', 'every write confirmed before the export is there');
my $new_id = $cluster->sql($leader, 'SELECT pgraft.get_cluster_id()');
isnt($new_id, $old_id, 'the cluster has another ID');
is($cluster->sql($_, 'SELECT pgraft.get_cluster_id()'), $new_id, "node$_ has it")
  foreach 2, 3;

# Leases start their time again.
is($cluster->sql($leader, 'SELECT granted_ttl, keys FROM pgraft.lease_list() WHERE lease_id = 11'),
	'3600|1', 'a lease is there with its key');
ok($cluster->wait_value($_, 'short', ''), "one that nobody keeps alive expires on node$_")
  foreach 2, 3;
is($cluster->get($leader, 'long'), 'x', 'the other one stays');

# Node 1 has the old state and the old token.
ok($cluster->wait_logged(1, qr/node 2 failed authentication/), 'the old member is turned away');
ok(!$cluster->is_leader(1), 'and does not lead');
is($cluster->fill($leader, 'new', 20), 20, 'the new cluster accepts writes');
is($cluster->get(1, 'new_1'), '', 'which the old member does not get');

# Another file, and none at all.
$cluster->stop_node(1);
$position = start_anew(1, %new, 'pgraft.initial_snapshot' => "$backup/b");
ok($cluster->wait_logged(1, qr/did not start from the same snapshot file/, $position),
	'a member that started from another file is told apart');
ok(holds_for(3, sub { $cluster->get(1, 'new_1') eq '' && !$cluster->is_leader(1) }),
	'and takes no part');
$cluster->stop_node(1);
$position = start_anew(1, %new, 'pgraft.initial_snapshot' => '');
ok( $cluster->wait_logged(
		1, qr/only one of them started from the snapshot file/, $position),
	'so is one that started from none');
ok(holds_for(3, sub { $cluster->get(1, 'new_1') eq '' && !$cluster->is_leader(1) }),
	'and takes no part either');
$cluster->stop_node(1);
start_anew(1, %new);
ok($cluster->wait_caught_up(1), 'with the right file the member joins, though late');
$cluster->wait_leader;
ok($cluster->wait_identical, 'all nodes have the same store');

# The setting is still on, and the file is gone.
unlink "$backup/a" or die "could not remove file: $!";
$position = $cluster->log_position(1);
$cluster->restart_nodes($cluster->nodes);
ok($cluster->wait_logged(1, qr/pgraft\.initial_snapshot is still set, but this node already/, $position),
	'the setting is ignored after a restart');
$leader = $cluster->wait_leader;
is($cluster->put($leader, 'after', 'x'), 't', 'the cluster accepts writes');
ok($cluster->wait_identical, 'and all nodes have them');

# A member added later has no file.
$cluster->add_node(4);
$cluster->set_conf(4, 'pgraft.initial_cluster_token' => 'the-new-token');
$cluster->start_node(4);
ok($cluster->add_learner(4), 'a new node is added as a learner');
ok($cluster->promote(4), 'and becomes a voter');
$leader = $cluster->wait_leader;
ok($cluster->wait_identical, 'it has the same store');

done_testing();
