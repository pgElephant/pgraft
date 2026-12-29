
=pod

=head1 NAME

PgraftChaos - random faults that a seed repeats

=head1 SYNOPSIS

  my $chaos = PgraftChaos->new($cluster, seed => 1, seconds => 40);
  note($chaos->plan);
  $chaos->run;
  ok($chaos->finish, 'all four nodes are voters again');

=head1 DESCRIPTION

The cluster needs four nodes and a proxy.  All four run; the first three are
the members at the start, and the fourth is configured to join.

The plan is made before anything runs and depends on nothing but the seed and
the length: which faults there are, when each begins and ends, and what it
strikes.  A target is a node by its number, or "the leader", which is whoever
leads when the fault begins; the plan then also names the node to take if
nobody does.  Rounds of one to three faults that overlap take turns with
moments of calm.  The faults are

  isolate      a node hears nobody and is heard by nobody
  deaf, mute   a node does not hear the others, or is not heard by them
  cut          one direction of one link
  split        two pairs of nodes that do not hear each other
  slow         every link has a delay
  slow_link    one direction of one link has a long one
  drop         the connections of a node break again and again
  crash        a server stops at once and is started later
  kill_worker  the background worker is killed, and PostgreSQL restarts all
               its processes
  freeze       the background worker stands still for a while
  transfer     the leader is asked to hand over

Meanwhile the membership changes in small steps, also at planned times: a node
is added as a learner, promoted, and then some voter, perhaps the leader, is
removed.  That one loses its raft state and is the next to be added.  A step
that does not succeed, for example because there is no leader, is tried again
at the time of the next.

The same seed gives the same plan, but not the same run: which node leads, and
what the clients are doing when a fault strikes, depend on timing.

=cut

package PgraftChaos;

use strict;
use warnings FATAL => 'all';

use Carp;
use Test::More import => ["note"];
use Time::HiRes qw(sleep time);

use PgraftCluster;
use PgraftRandom;

my @nodes = (1 .. 4);

# How often a fault of each kind is chosen.
my %weight = (
	isolate => 3,
	deaf => 2,
	mute => 2,
	cut => 2,
	split => 2,
	slow => 2,
	slow_link => 1,
	drop => 2,
	crash => 3,
	kill_worker => 2,
	freeze => 3,
	transfer => 3);

# These strike the processes of a node, one at a time on each.
my %on_process = map { $_ => 1 } qw(crash kill_worker freeze);
my %has_target =
  (%on_process, map { $_ => 1 } qw(isolate deaf mute drop));

=pod

=head1 METHODS

=over

=item PgraftChaos->new($cluster, seed => $seed, seconds => $seconds)

Make the plan.  It ends after about $seconds; the run takes longer when a
server is slow to start.

=item $chaos->plan

The plan as text, one event on each line.

=item $chaos->run

Carry it out.

=item $chaos->finish

End all faults and complete the change of the membership under way, so that all
four nodes are voters.  Returns true if they are.

=back

=cut

sub new
{
	my ($class, $cluster, %options) = @_;
	my $self = bless {
		cluster => $cluster,
		events => _plan($options{seed}, $options{seconds} * 1000),
		faults => {},
		busy => {},
		cut => {},
		delay => {},
		step => 'add',
		joining => 4
	}, $class;
	return $self;
}

# A list of events in the order of their times, which are in milliseconds.
# Each is a hash with time, what (begin, end, again or member) and fault, which
# is shared by the events of one fault, or with node for a change of the
# membership.
sub _plan
{
	my ($seed, $length) = @_;
	my $random = PgraftRandom->new($seed, 'faults');
	my @bag = map { ($_) x $weight{$_} } sort keys %weight;
	my (@events, $number);

	for (my $start = 1000; $start < $length;)
	{
		my $round_end = $start;
		my %kinds;
		$kinds{ $random->pick(@bag) } = 1 foreach 1 .. $random->between(1, 3);
		foreach my $kind (sort keys %kinds)
		{
			my $begin = $start + $random->between(0, 1500);
			my $end = $begin + $random->between(1000, 4500);
			my $fault = _fault($random, $kind);
			$fault->{number} = ++$number;
			push @events, { time => $begin, what => 'begin', fault => $fault };
			next if $kind eq 'transfer' || $kind eq 'kill_worker';

			push @events, { time => $end, what => 'end', fault => $fault };
			$round_end = $end if $end > $round_end;
			next if $kind ne 'drop';
			for (my $at = $begin; ($at += $random->between(100, 700)) < $end;)
			{
				push @events, { time => $at, what => 'again', fault => $fault };
			}
		}
		$start = $round_end + $random->between(500, 2500);
	}
	for (my $at = 2000; $at < $length; $at += $random->between(1500, 4000))
	{
		push @events, { time => $at, what => 'member', node => $random->pick(@nodes) };
	}

	# Events of the same time stay in the order in which they were made.
	my @order =
	  sort { $events[$a]{time} <=> $events[$b]{time} || $a <=> $b } 0 .. $#events;
	return [ @events[@order] ];
}

sub _fault
{
	my ($random, $kind) = @_;
	my $fault = { kind => $kind };

	if ($has_target{$kind})
	{
		$fault->{leader} = $random->chance(50);
		$fault->{node} = $random->pick(@nodes);
	}
	elsif ($kind eq 'cut' || $kind eq 'slow_link')
	{
		my $from = $random->pick(@nodes);
		$fault->{link} = [ $from, $random->pick(grep { $_ != $from } @nodes) ];
	}
	elsif ($kind eq 'split')
	{
		$fault->{with} = $random->between(2, 4);
	}
	$fault->{ms} = $random->between(20, 250) if $kind eq 'slow';
	$fault->{ms} = $random->between(200, 1500) if $kind eq 'slow_link';
	return $fault;
}

sub plan
{
	my ($self) = @_;
	return join '', map {
		sprintf("%7.3f s  %s\n",
			$_->{time} / 1000,
			$_->{what} eq 'member'
			? "member change (node$_->{node}, if one is to be removed)"
			: "$_->{what} $_->{fault}{number}: " . _describe($_->{fault}))
	} @{ $self->{events} };
}

sub _describe
{
	my ($fault) = @_;
	my $text = $fault->{kind};
	$text .= ' ' . ($fault->{leader} ? "the leader, else node$fault->{node}" : "node$fault->{node}")
	  if $fault->{node};
	$text .= " node$fault->{link}[0] to node$fault->{link}[1]" if $fault->{link};
	$text .= " node1 and node$fault->{with} from the others" if $fault->{with};
	$text .= " by $fault->{ms} ms" if $fault->{ms};
	return $text;
}

sub run
{
	my ($self) = @_;
	my $start = time();

	foreach my $event (@{ $self->{events} })
	{
		my $wait = $start + $event->{time} / 1000 - time();
		sleep $wait if $wait > 0;
		$self->{now} = sprintf '%.3f s', time() - $start;

		my $what = $event->{what};
		if ($what eq 'member')
		{
			$self->_change_members($event->{node});
			next;
		}
		my $fault = $event->{fault};
		$self->_begin($fault) if $what eq 'begin';
		$self->_again($fault) if $what eq 'again' && $self->{faults}{ $fault->{number} };
		$self->_end($fault) if $what eq 'end' && $self->{faults}{ $fault->{number} };
	}
	return;
}

sub finish
{
	my ($self) = @_;
	my $cluster = $self->{cluster};

	$self->{now} = 'at the end';
	my %faults = %{ $self->{faults} };
	$self->_end($faults{$_}) foreach sort { $a <=> $b } keys %faults;
	$cluster->proxy->heal_all;

	# A removal that was tried may have happened.
	if (my $victim = delete $self->{victim})
	{
		return 0 unless $cluster->remove($victim);
		@{$self}{qw(joining step)} = ($victim, 'reset');
	}
	if ($self->{step} ne 'remove')
	{
		$self->_reset if $self->{step} eq 'reset';
		return 0
		  unless $cluster->add_learner($self->{joining})
		  && $cluster->promote($self->{joining});
	}
	my $all = join ',', map { "$_=voter" } @nodes;
	return !grep { !$cluster->wait_members($_, $all) } @nodes;
}

sub _log
{
	my ($self, $text) = @_;
	note("chaos, $self->{now}: $text");
	return;
}

# ---------------------------------------------------------------------------
# Faults
# ---------------------------------------------------------------------------

sub _begin
{
	my ($self, $fault) = @_;
	my $cluster = $self->{cluster};
	my $kind = $fault->{kind};
	my $n;

	if ($fault->{node})
	{
		$n = ($fault->{leader} && $cluster->claimed_leader) || $fault->{node};

		# One fault at a time for the processes of a node: take the next one.
		if ($on_process{$kind})
		{
			my @free = grep { !$self->{busy}{$_} } $n .. $nodes[-1], 1 .. $n - 1;
			return $self->_log("no node left to $kind") unless @free;
			$n = $free[0];
		}
		$fault->{on} = $n;
	}
	$self->_log("begin $fault->{number}: " . _describe($fault) . ($n ? ", node$n" : ''));

	if ($kind eq 'transfer')
	{
		my $leader = $cluster->claimed_leader
		  or return $self->_log('nobody leads');
		$self->_try($leader, 'pgraft.transfer_leadership()');
		return;
	}
	if ($kind eq 'kill_worker')
	{
		my $pid = $cluster->worker_pid($n);
		kill 'KILL', $pid if $pid;
		return;
	}

	$self->{faults}{ $fault->{number} } = $fault;
	if ($kind eq 'crash')
	{
		$self->{busy}{$n} = 1;
		$cluster->stop_node($n, 'immediate');
	}
	elsif ($kind eq 'freeze')
	{
		$fault->{pid} = $cluster->worker_pid($n);
		return $self->_log("node$n has no worker") unless $fault->{pid};
		$self->{busy}{$n} = 1;
		kill 'STOP', $fault->{pid};
	}
	elsif ($kind eq 'drop')
	{
		$self->_again($fault);
	}
	else
	{
		$self->_apply_network;
	}
	return;
}

sub _again
{
	my ($self, $fault) = @_;
	my $n = $fault->{on};
	$self->{cluster}->proxy->drop($n, $_) foreach grep { $_ != $n } @nodes;
	return;
}

sub _end
{
	my ($self, $fault) = @_;
	my $kind = $fault->{kind};
	my $n = $fault->{on};

	$self->_log("end $fault->{number}: $kind" . ($n ? ", node$n" : ''));
	delete $self->{faults}{ $fault->{number} };
	if ($kind eq 'crash')
	{
		$self->{cluster}->start_node($n);
		delete $self->{busy}{$n};
	}
	elsif ($kind eq 'freeze')
	{
		return unless $fault->{pid};
		kill 'CONT', $fault->{pid};
		delete $self->{busy}{$n};
	}
	elsif ($kind ne 'drop')
	{
		$self->_apply_network;
	}
	return;
}

# Bring the proxy to what the faults that are under way add up to.  One that
# ends must not heal what another one still cuts.
sub _apply_network
{
	my ($self) = @_;
	my $proxy = $self->{cluster}->proxy;
	my (%cut, %delay);

	foreach my $fault (values %{ $self->{faults} })
	{
		my ($kind, $n) = @{$fault}{qw(kind on)};
		foreach my $from (@nodes)
		{
			foreach my $to (grep { $_ != $from } @nodes)
			{
				my $link = "$from $to";
				my $is_link = $fault->{link} && "@{$fault->{link}}" eq $link;
				$cut{$link} = 1
				  if $kind eq 'isolate' && ($from == $n || $to == $n)
				  || $kind eq 'deaf' && $to == $n
				  || $kind eq 'mute' && $from == $n
				  || $kind eq 'cut' && $is_link
				  || $kind eq 'split'
				  && _beside($fault, $from) != _beside($fault, $to);
				$delay{$link} = $fault->{ms}
				  if ($kind eq 'slow' || $kind eq 'slow_link' && $is_link)
				  && $fault->{ms} > ($delay{$link} || 0);
			}
		}
	}

	foreach my $from (@nodes)
	{
		foreach my $to (grep { $_ != $from } @nodes)
		{
			my $link = "$from $to";
			my $healed = $self->{cut}{$link} && !$cut{$link}
			  || $self->{delay}{$link} && !$delay{$link};
			$proxy->heal($from, $to) if $healed;

			# heal() takes both away.
			$proxy->cut($from, $to)
			  if $cut{$link} && ($healed || !$self->{cut}{$link});
			$proxy->delay($from, $to, $delay{$link})
			  if $delay{$link}
			  && ($healed || $delay{$link} != ($self->{delay}{$link} || 0));
		}
	}
	$self->{cut} = \%cut;
	$self->{delay} = \%delay;
	return;
}

# Whether a node is on the side of node 1 in a split.
sub _beside
{
	my ($fault, $n) = @_;
	return $n == 1 || $n == $fault->{with} ? 1 : 0;
}

# ---------------------------------------------------------------------------
# Membership
# ---------------------------------------------------------------------------

# Call a function on a node, once and not for long.  Returns whether it
# returned something true.
sub _try
{
	my ($self, $n, $call) = @_;
	my ($status, $out, $err) = $self->{cluster}->try_sql($n,
		"SET statement_timeout = '2s'; SELECT $call");
	$out = '' unless defined $out;
	$self->_log("node$n: $call: "
		  . ($status == 0 ? "returned \"$out\"" : (split /\n/, $err || 'failed')[0]));
	return $status == 0 && $out ne '' && $out ne 'f';
}

sub _change_members
{
	my ($self, $victim) = @_;
	my $cluster = $self->{cluster};
	my $n = $self->{joining};

	if ($self->{step} eq 'reset')
	{
		return $self->_log("node$n is not reset during another fault")
		  if $self->{busy}{$n};
		$self->_reset;
		return;
	}
	my $leader = $cluster->claimed_leader
	  or return $self->_log("nobody leads who could $self->{step} a member");

	if ($self->{step} eq 'add')
	{
		$self->{step} = 'promote'
		  if $self->_try($leader,
			"pgraft.add_learner($n, '127.0.0.1', " . $cluster->peer_port($n) . ')');
	}
	elsif ($self->{step} eq 'promote')
	{
		$self->{step} = 'remove' if $self->_try($leader, "pgraft.promote_learner($n)");
	}
	else
	{
		# Once it was tried it may still happen, so stay with that node.
		$victim = $self->{victim} ||= $victim;
		return unless $self->_try($leader, "pgraft.remove_node($victim)");
		delete $self->{victim};
		@{$self}{qw(joining step)} = ($victim, 'reset');
	}
	return;
}

# Turn the member that was removed into a new one.
sub _reset
{
	my ($self) = @_;
	my $cluster = $self->{cluster};
	my $n = $self->{joining};

	$self->_log("node$n starts again without its raft state");
	$cluster->stop_node($n, 'immediate');
	$cluster->reset_node($n);
	$cluster->start_node($n);
	$self->{step} = 'add';
	return;
}

1;
