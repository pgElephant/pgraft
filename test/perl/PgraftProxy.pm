
=pod

=head1 NAME

PgraftProxy - TCP proxy between pgraft peers, to break the network in tests

=head1 SYNOPSIS

  my $proxy = PgraftProxy->new;

  # Member 1 listens on $listen; the others are given $public as its address.
  $proxy->add_member(1, $public, $listen);
  ...
  $proxy->cut(1, 2);              # what 1 sends no longer reaches 2
  $proxy->isolate(3);             # nothing passes between 3 and the others
  $proxy->delay(1, 2, 50);        # what 1 sends reaches 2 after 50 ms
  $proxy->drop(1, 2);             # their connection breaks
  $proxy->heal_all;
  $proxy->stop;

=head1 DESCRIPTION

Every member is reached through a port of the proxy, so all members can be
given the same pgraft.initial_cluster.  There is one connection per pair of
members, dialed by the one with the lower ID, and used in both directions.
The proxy learns who is dialing from the first bytes of the connection, the
hello of pgraft's peer handshake, and then treats each direction as a link of
its own that can be cut or delayed.

A cut link behaves like a network that drops packets.  Neither side is told:
connections stay open, new ones are accepted, and what is sent is lost.  A
connection that has lost data cannot be used any more, so it is closed when
the link is healed, and the members connect again.

The proxy needs the plain text hello, so it does not work with TLS.  It also
accepts connections for a member that is down.  Do not use it to test
pgraft.force_new_cluster, which takes an address that accepts connections for
a member that is alive.

The proxy runs in a process of its own, which exits when the test does.  A
method returns once the change is in effect, and dies if it fails.

=cut

package PgraftProxy;

use strict;
use warnings FATAL => 'all';

use Carp;
use IO::Handle;
use IO::Select;
use IO::Socket::INET;
use POSIX ();
use Socket;
use Time::HiRes qw(time);

# magic, protocol version, ID of the dialing member
use constant HELLO_MAGIC => 'PGRF';
use constant HELLO_SIZE  => 13;

# Stop reading from a side while this much waits to go to the other.
use constant MAX_QUEUED => 8 * 1024 * 1024;

=pod

=head1 METHODS

=over

=item PgraftProxy->new

Start a proxy with no members.

=cut

sub new
{
	my ($class) = @_;

	socketpair(my $ours, my $theirs, AF_UNIX, SOCK_STREAM, PF_UNSPEC)
	  or croak "socketpair failed: $!";
	$_->autoflush(1) for ($ours, $theirs);

	my $pid = fork();
	croak "fork failed: $!" unless defined $pid;
	if ($pid == 0)
	{
		# Leave with _exit in any case: the END blocks of the test, which
		# stop its servers, are not for this process to run.
		$SIG{$_} = 'DEFAULT' for qw(TERM INT CHLD);
		$SIG{PIPE} = 'IGNORE';
		close $ours;
		eval { _run($theirs); };
		print STDERR "PgraftProxy: $@" if $@;
		POSIX::_exit($@ ? 1 : 0);
	}
	close $theirs;

	return bless {
		pid => $pid,
		owner => $$,
		control => $ours,
		members => {}
	}, $class;
}

=pod

=item $proxy->add_member($id, $port, $target_port)

Listen on $port of 127.0.0.1 for connections to member $id, whose own peer
listener is on $target_port.

=cut

sub add_member
{
	my ($self, $id, $port, $target) = @_;
	$self->_command("listen $id $port $target");
	$self->{members}{$id} = 1;
	return;
}

=pod

=item $proxy->cut($from, $to)

Lose everything that member $from sends to member $to.

=item $proxy->heal($from, $to)

Undo cut() and delay() for one link.

=item $proxy->delay($from, $to, $ms)

Deliver what $from sends to $to $ms milliseconds late.

=item $proxy->drop($id, $id)

Close the connections between two members, with what is on its way.  Both
notice, and may connect again at once.

=cut

sub cut
{
	my ($self, $from, $to) = @_;
	return $self->_command("cut $from $to");
}

sub heal
{
	my ($self, $from, $to) = @_;
	return $self->_command("heal $from $to");
}

sub delay
{
	my ($self, $from, $to, $ms) = @_;
	return $self->_command("delay $from $to $ms");
}

sub drop
{
	my ($self, $one, $other) = @_;
	return $self->_command("drop $one $other");
}

=pod

=item $proxy->isolate($id)

Cut every link to and from a member.

=item $proxy->partition(\@ids, \@ids, ...)

Cut every link between members of different groups.

=item $proxy->cut_all, $proxy->heal_all, $proxy->delay_all($ms)

Do it to every link.

=cut

sub isolate
{
	my ($self, $id) = @_;
	return $self->partition([$id],
		[ grep { $_ != $id } keys %{ $self->{members} } ]);
}

sub partition
{
	my ($self, @groups) = @_;
	foreach my $i (0 .. $#groups)
	{
		foreach my $j (0 .. $#groups)
		{
			next if $i == $j;
			foreach my $from (@{ $groups[$i] })
			{
				$self->cut($from, $_) foreach @{ $groups[$j] };
			}
		}
	}
	return;
}

sub cut_all
{
	my ($self) = @_;
	return $self->partition(map { [$_] } keys %{ $self->{members} });
}

sub heal_all
{
	my ($self) = @_;
	$self->heal(@$_) foreach $self->_links;
	return;
}

sub delay_all
{
	my ($self, $ms) = @_;
	$self->delay(@$_, $ms) foreach $self->_links;
	return;
}

sub _links
{
	my ($self) = @_;
	my @ids = sort { $a <=> $b } keys %{ $self->{members} };
	my @links;
	foreach my $from (@ids)
	{
		push @links, map { [ $from, $_ ] } grep { $_ != $from } @ids;
	}
	return @links;
}

=pod

=item $proxy->stop

End the proxy and close all its connections.  Also done when the object goes
away.

=back

=cut

sub stop
{
	my ($self) = @_;

	# A process forked by the test has a copy of the object, but not the
	# proxy.
	return if !defined $self->{pid} || $self->{owner} != $$;

	local ($?, $!);
	close $self->{control};
	kill 'TERM', $self->{pid};
	waitpid($self->{pid}, 0);
	$self->{pid} = undef;
	return;
}

sub DESTROY
{
	my ($self) = @_;
	$self->stop;
	return;
}

# Send a command to the proxy process and wait for its answer.
sub _command
{
	my ($self, $command) = @_;
	my $control = $self->{control};

	croak "the proxy is not running" unless defined $self->{pid};
	croak "the proxy belongs to another process" if $self->{owner} != $$;

	syswrite($control, "$command\n") or croak "proxy has gone away: $!";
	my $answer = '';
	while ($answer !~ /\n/)
	{
		# A signal can cut the wait short, so go by the clock.
		my $deadline = time() + 10;
		my $ready = 0;
		while (!$ready && time() < $deadline)
		{
			$ready = IO::Select->new($control)->can_read(0.5);
		}
		croak "proxy did not answer \"$command\"" unless $ready;
		my $n = sysread($control, $answer, 4096, length $answer);
		next if !defined $n && $!{EINTR};
		croak "proxy has gone away" unless $n;
	}
	croak "proxy: $1 (for \"$command\")" if $answer =~ /^error (.*)/;
	return;
}

# ---------------------------------------------------------------------------
# The proxy process.
#
# A connection is a hash with its two ends.  An end has
#   sock     its socket
#   peer     the other end
#   from,to  the link that carries what is read from this end
#   queue    what was read from this end and not yet written to the other,
#            as [time due, data]
#   queued   the number of bytes in the queue
#   lost     set once something read from this end was dropped
#   eof      set once this end has been closed by the member
#   shut     set once the other end has been told so
# ---------------------------------------------------------------------------

my (%listeners, %ends, %cut, %delay);

sub _run
{
	my ($control) = @_;
	my $commands = '';

	while (1)
	{
		my $now = time();
		my $timeout;

		# Pass on what is due.
		foreach my $end (_all_ends())
		{
			_flush($end, $now) if exists $ends{ $end->{sock} };
		}

		my $read = IO::Select->new($control, map { $_->{sock} } values %listeners);
		my $write = IO::Select->new;
		foreach my $end (_all_ends())
		{
			$read->add($end->{sock})
			  if !$end->{eof} && $end->{queued} < MAX_QUEUED;
			next unless @{ $end->{queue} };
			my $wait = $end->{queue}[0][0] - time();
			if ($wait <= 0)
			{
				$write->add($end->{peer}{sock}) if $end->{peer};
			}
			elsif (!defined $timeout || $wait < $timeout)
			{
				$timeout = $wait;
			}
		}

		my ($readable) = IO::Select->select($read, $write, undef, $timeout);
		foreach my $sock (@{ $readable || [] })
		{
			if ($sock == $control)
			{
				# End of file: the test has ended, however it did.
				my $n = sysread($control, $commands, 4096, length $commands);
				next if !defined $n && ($!{EINTR} || $!{EAGAIN});
				return unless $n;
				while ($commands =~ s/^(.*)\n//)
				{
					my $answer = eval { _execute($1); 1 } ? 'ok' : "error $@";
					$answer =~ s/\s+$//;
					$answer =~ s/\n/ /g;
					syswrite($control, "$answer\n");
				}
			}
			elsif (exists $listeners{$sock})
			{
				_accept($listeners{$sock});
			}
			elsif (exists $ends{$sock})
			{
				_read($ends{$sock});
			}
		}
	}
}

sub _all_ends
{
	return values %ends;
}

sub _execute
{
	my ($command) = @_;
	my ($what, @args) = split / /, $command;

	if ($what eq 'listen')
	{
		my ($id, $port, $target) = @args;
		my $sock = IO::Socket::INET->new(
			LocalAddr => '127.0.0.1',
			LocalPort => $port,
			Proto => 'tcp',
			Listen => 64,
			ReuseAddr => 1) or die "cannot listen on port $port: $!\n";
		$sock->blocking(0);
		$listeners{$sock} = { sock => $sock, id => $id, target => $target };
		return;
	}

	my ($from, $to, $ms) = @args;
	my $link = "$from $to";
	my @on_link = grep { defined $_->{from} && "$_->{from} $_->{to}" eq $link }
	  _all_ends();

	if ($what eq 'cut')
	{
		$cut{$link} = 1;
		_lose($_) foreach grep { @{ $_->{queue} } } @on_link;
	}
	elsif ($what eq 'heal')
	{
		delete $cut{$link};
		delete $delay{$link};
		_close($_) foreach grep { $_->{lost} } @on_link;
	}
	elsif ($what eq 'delay')
	{
		$delay{$link} = $ms / 1000;
	}
	elsif ($what eq 'drop')
	{
		# Closing an end closes the other direction too, but an end of a
		# connection over a cut link has no other.
		_close($_)
		  foreach grep { defined $_->{from} && "$_->{to} $_->{from}" eq $link }
		  _all_ends();
		_close($_) foreach grep { exists $ends{ $_->{sock} } } @on_link;
	}
	else
	{
		die "unknown command\n";
	}
	return;
}

# Drop what waits to be passed on from an end.
sub _lose
{
	my ($end) = @_;
	$end->{queue} = [];
	$end->{queued} = 0;
	$end->{lost} = 1;
	return;
}

sub _new_end
{
	my ($sock, %fields) = @_;
	$sock->blocking(0);
	my $end = { sock => $sock, queue => [], queued => 0, %fields };
	$ends{$sock} = $end;
	return $end;
}

sub _accept
{
	my ($listener) = @_;
	my $sock = $listener->{sock}->accept or return;
	setsockopt($sock, Socket::IPPROTO_TCP, Socket::TCP_NODELAY, 1);

	# Who is dialing, and so which link this is, is known after the hello.
	_new_end($sock, hello => '', listener => $listener);
	return;
}

sub _read
{
	my ($end) = @_;
	my $n = sysread($end->{sock}, my $data, 65536);

	if (!defined $n)
	{
		return if $!{EAGAIN} || $!{EWOULDBLOCK} || $!{EINTR};
		$n = 0;    # a reset is an end like any other
	}
	if (defined $end->{hello})
	{
		return _close($end) if $n == 0;
		$end->{hello} .= $data;
		return if length $end->{hello} < HELLO_SIZE;
		_identify($end) or return;
		$data = delete $end->{hello};
	}

	# What is sent over a cut link is lost, the end of the connection
	# included, and so is whatever follows on the same connection.
	if ($end->{lost} || $cut{"$end->{from} $end->{to}"})
	{
		$end->{lost} = 1;
		$end->{eof} = 1 if $n == 0;
		return;
	}
	if ($n == 0)
	{
		$end->{eof} = 1;
		return;    # _flush passes it on once the queue is empty
	}

	my $due = time() + ($delay{"$end->{from} $end->{to}"} || 0);

	# Shortening a delay must not reorder the stream.
	$due = $end->{queue}[-1][0]
	  if @{ $end->{queue} } && $end->{queue}[-1][0] > $due;
	push @{ $end->{queue} }, [ $due, $data ];
	$end->{queued} += length $data;
	return;
}

# The hello is complete: work out the links and connect to the member.
sub _identify
{
	my ($end) = @_;
	my $listener = delete $end->{listener};
	my ($magic, $version, $from) = unpack 'a4 C Q>', $end->{hello};

	if ($magic ne HELLO_MAGIC)
	{
		print STDERR "PgraftProxy: refusing a connection to member "
		  . "$listener->{id} that does not start with pgraft's plain text "
		  . "hello; the proxy does not work with TLS\n";
		_close($end);
		return 0;
	}
	$end->{from} = $from;
	$end->{to} = $listener->{id};

	# If the hello does not get through, the member does not hear of the
	# connection at all.
	return 1 if $cut{"$end->{from} $end->{to}"};

	my $sock = IO::Socket::INET->new(
		PeerAddr => '127.0.0.1',
		PeerPort => $listener->{target},
		Proto => 'tcp');
	if (!$sock)
	{
		_close($end);    # the member is down
		return 0;
	}
	setsockopt($sock, Socket::IPPROTO_TCP, Socket::TCP_NODELAY, 1);
	my $other =
	  _new_end($sock, from => $end->{to}, to => $end->{from}, peer => $end);
	$end->{peer} = $other;
	return 1;
}

# Write what is due from an end to the other one.
sub _flush
{
	my ($end, $now) = @_;
	my $peer = $end->{peer};

	while ($peer && @{ $end->{queue} } && $end->{queue}[0][0] <= $now)
	{
		my $n = syswrite($peer->{sock}, $end->{queue}[0][1]);
		if (!defined $n)
		{
			return if $!{EAGAIN} || $!{EWOULDBLOCK} || $!{EINTR};
			return _close($end);
		}
		$end->{queued} -= $n;
		substr($end->{queue}[0][1], 0, $n) = '';
		shift @{ $end->{queue} } if $end->{queue}[0][1] eq '';
	}

	if ($end->{eof} && !$end->{lost} && !$end->{shut} && !@{ $end->{queue} })
	{
		$end->{shut} = 1;
		shutdown($peer->{sock}, 1) if $peer;
		_close($end) if !$peer || $peer->{shut};
	}
	return;
}

# Close both ends of a connection.
sub _close
{
	my ($end) = @_;
	foreach my $e (grep { defined } $end, $end->{peer})
	{
		delete $ends{ $e->{sock} };
		close $e->{sock};
	}
	delete $end->{peer}{peer} if $end->{peer};
	delete $end->{peer};
	return;
}

1;
