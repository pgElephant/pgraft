
# Leadership is handed over again and again while a client writes, also right
# after the leader was silent for about an election timeout.  A follower may
# have begun an election by then, so the leader that all nodes name at first
# can lose its role a moment later.

use strict;
use warnings FATAL => 'all';

use PgraftCluster qw(wait_until);
use Test::More;
use Time::HiRes qw(sleep);

my $transfers = $ENV{PGRAFT_TEST_TRANSFERS} || 12;
my $silences = $ENV{PGRAFT_TEST_SILENCES} || 6;

my $cluster = PgraftCluster->new(nodes => 3);
$cluster->start;
$cluster->wait_leader;

my $writer = $cluster->start_writer('load');
ok($writer->wait_more(10), 'writes arrive');

# Ask a node to hand over to the target, or to any follower.  Returns the new
# leader, or undef and the error.
sub transfer
{
	my ($n, $target) = @_;
	my $arg = defined $target ? $target : '';
	my ($status, $out, $err) =
	  $cluster->try_sql($n, "SELECT pgraft.transfer_leadership($arg)");
	return ($out, '') if $status == 0 && defined $out && $out =~ /^\d+$/;
	return (undef, $err);
}

# What must hold after a transfer from node $from in $term, whether it
# succeeded or not.  Returns true if it did.
sub check_transfer
{
	my ($what, $from, $term, $target, $new, $err) = @_;
	my $leader = $cluster->wait_leader;
	my $now = $cluster->term($leader);

	if (defined $new)
	{
		ok($new != $from && (!defined $target || $new == $target),
			"$what: node$new took over from node$from");
		ok($now > $term, "$what: in a new term");

		# Another election may have followed, but only in a later term.
		ok($leader == $new || $now > $term + 1, "$what: it is the leader");
	}
	else
	{
		like($err,
			qr/leadership can only be transferred from|cannot transfer leadership:|leadership was not transferred/,
			"$what: the error says why it failed");
	}
	ok($writer->wait_more(5), "$what: writes go on");
	return defined $new;
}

my $done = 0;
foreach my $i (1 .. $transfers)
{
	my $from = $cluster->wait_leader;
	my $term = $cluster->term($from);
	my $target = $i % 3 ? ($cluster->others($from))[ $i % 2 ] : undef;
	my ($new, $err) = transfer($from, $target);
	$done++
	  if check_transfer("transfer $i", $from, $term, $target, $new, $err);
}
cmp_ok($done, '>', $transfers / 2, 'most transfers succeed');
note("$done of $transfers transfers succeeded");

# The election timeout is one second, and a follower waits one to two.
my ($moved, $handed) = (0, 0);
foreach my $i (1 .. $silences)
{
	my $from = $cluster->wait_leader;
	my $worker = $cluster->worker_pid($from) or die "no worker on node$from";
	kill 'STOP', $worker or die "could not stop the worker: $!";
	sleep 0.95 + 0.1 * $i;
	kill 'CONT', $worker or die "could not continue the worker: $!";

	my $named = $cluster->wait_leader;
	my $term = $cluster->term($named);
	my ($new, $err) = transfer($named);
	$moved++ if $named != $from;
	$handed++
	  if check_transfer("silence $i", $named, $term, undef, $new, $err);
}
note("$moved of $silences silent leaders were replaced at once, ",
	"$handed transfers succeeded");

ok($writer->stop, 'the writer ends');
$cluster->check_writer($writer);

done_testing();
