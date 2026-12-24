
# Nodes, background workers and the end of a raft log file are lost while
# writes arrive.  What was acknowledged must be on every node afterwards, and
# nothing that was reported as failed.

use strict;
use warnings FATAL => 'all';

use File::Copy qw(copy);
use PgraftCluster qw(wait_until);
use PostgreSQL::Test::Utils;
use Test::More;

my $cluster = PgraftCluster->new(nodes => 3);
$cluster->start;
$cluster->wait_leader;

# The leader crashes, again and again.
my $writer = $cluster->start_writer('crash');
foreach my $round (1 .. 4)
{
	ok($writer->wait_more(20), "round $round: writes arrive");
	my $leader = $cluster->wait_leader;
	$cluster->stop_node($leader, 'immediate');
	ok($writer->wait_more(20), "round $round: they go on without node$leader");
	$cluster->start_node($leader);
	ok($cluster->wait_caught_up($leader), "round $round: node$leader is back");
}

# All of them do.
$cluster->stop_node($_, 'immediate') foreach $cluster->nodes;
$cluster->start_node($_) foreach $cluster->nodes;
$cluster->wait_leader;
ok($writer->wait_more(20), 'writes go on after all nodes crashed');
ok($writer->stop, 'the writer ends');
$cluster->check_writer($writer);

# The background worker is killed; PostgreSQL restarts all its processes then.
$writer = $cluster->start_writer('kill');
foreach my $what ('leader', 'follower')
{
	ok($writer->wait_more(20), "worker of the $what: writes arrive");
	my $leader = $cluster->wait_leader;
	my $victim = $what eq 'leader' ? $leader : ($cluster->others($leader))[0];
	my $pid = $cluster->worker_pid($victim);
	my $position = $cluster->log_position($victim);

	ok($pid, "worker of the $what: it runs") or next;
	kill 'KILL', $pid;
	ok( $cluster->wait_logged(
			$victim, qr/raft initialization successful/, $position),
		"worker of the $what: raft starts again");
	ok(wait_until("node$victim to accept connections",
			sub { $cluster->raft_running($victim) }),
		"worker of the $what: so does PostgreSQL");
	ok($cluster->wait_caught_up($victim), "worker of the $what: node$victim is back");
}
ok($writer->stop, 'the writer ends');
$cluster->check_writer($writer);

# The raft log file.  A record is a header of the length and the CRC of the
# rest, four bytes each, and the rest.
sub write_wal
{
	my ($n, $content) = @_;
	open my $file, '>:raw', $cluster->wal_file($n)
	  or die "could not write the raft log: $!";
	print $file $content;
	close $file or die "could not write the raft log: $!";
	return;
}

sub read_wal
{
	my ($n) = @_;
	open my $file, '<:raw', $cluster->wal_file($n)
	  or die "could not read the raft log: $!";
	local $/;
	return scalar <$file>;
}

# A crash in the middle of a write leaves a record at the end that is too
# short, or has its full length but not all of its content.  It was never
# acknowledged to anyone.
my %torn = (
	'a torn header' => "\0\0\0",
	'a torn record' => pack('N N C', 200, 12345, 1) . 'x' x 20,
	'a damaged last record' => pack('N N C', 21, 12345, 1) . 'x' x 20,
	'a tail of zeros' => "\0" x 512);
foreach my $what (sort keys %torn)
{
	my $leader = $cluster->wait_leader;
	my ($victim) = $cluster->others($leader);
	$cluster->stop_node($victim, 'immediate');
	my $good = read_wal($victim);
	write_wal($victim, $good . $torn{$what});
	(my $key = $what) =~ tr/ /_/;
	is($cluster->put($leader, $key, 'x'), 't', "$what: a write meanwhile");

	my $position = $cluster->log_position($victim);
	my $length = length $torn{$what};
	$cluster->start_node($victim);
	ok( $cluster->wait_logged(
			$victim,
			qr/discarding $length bytes of a torn record at the end/, $position),
		"$what: it is discarded");
	ok($cluster->wait_value($victim, $key, 'x'), "$what: the node catches up");
}
$cluster->check_writer($writer);

# Damage in the middle of the file can be to something acknowledged.
my $leader = $cluster->wait_leader;
my ($victim) = $cluster->others($leader);
$cluster->stop_node($victim);
my $good = read_wal($victim);
my @records;
for (my $at = 0; $at < length $good;)
{
	push @records, $at;
	$at += 8 + unpack 'N', substr($good, $at, 4);
}
cmp_ok(scalar @records, '>', 2, 'the raft log has records to damage');
my $at = $records[ @records / 2 ];

# Either the content of a record, or its length, which then seems to run past
# the end of the file like that of a torn one.
my $bad_content = $good;
substr($bad_content, $at + 8, 1) ^= "\xff";
my $bad_length = $good;
substr($bad_length, $at, 1) = "\x7f";

foreach my $damage (
	[ 'content', $bad_content, qr/checksum mismatch in record at offset $at\b/ ],
	[ 'length', $bad_length, qr/invalid record length \d+ at offset $at\b/ ])
{
	my ($what, $damaged, $message) = @$damage;
	write_wal($victim, $damaged);

	my $position = $cluster->log_position($victim);
	$cluster->start_node($victim);
	ok($cluster->wait_logged($victim, $message, $position),
		"a damaged $what in the middle of the raft log is reported");
	ok(!$cluster->raft_running($victim), "damaged $what: raft does not run");
	is($cluster->sql($victim, 'SELECT 1'), '1', "damaged $what: PostgreSQL does");
	is($cluster->put($leader, 'two_left', $what),
		't', "damaged $what: the other nodes carry on");
	$cluster->stop_node($victim);
	ok(read_wal($victim) eq $damaged, "damaged $what: the file is left as it was");
}

write_wal($victim, $good);
$cluster->start_node($victim);
ok($cluster->wait_value($victim, 'two_left', 'length'),
	'the node is back once the file is repaired');
$cluster->check_writer($writer);

done_testing();
