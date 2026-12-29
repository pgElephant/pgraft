
=pod

=head1 NAME

PgraftRandom - random numbers that a seed repeats

=head1 SYNOPSIS

  my $random = PgraftRandom->new($seed, 'faults');
  my $n = $random->between(1, 6);

=head1 DESCRIPTION

A generator of its own, not Perl's rand(): that one is shared with everything
else in the process, such as the choice of free ports, so what a seed gives
would depend on what else has run.  Generators with the same seed and
different streams are independent enough for tests.

=over

=item PgraftRandom->new($seed [, $stream])

The seed is a whole number, the stream any string.

=item $random->below($n), $random->between($low, $high)

A whole number from 0 to $n - 1, or from $low to $high.

=item $random->chance($percent), $random->pick(@list)

True that often, and one of a list.

=back

=cut

package PgraftRandom;

use strict;
use warnings FATAL => 'all';

use Digest::SHA qw(sha256);

sub new
{
	my ($class, $seed, $stream) = @_;
	$stream = '' unless defined $stream;
	return bless { name => "$seed/$stream", count => 0 }, $class;
}

sub below
{
	my ($self, $n) = @_;

	# 32 bits for a small $n: the bias does not matter here.
	return unpack('N', sha256("$self->{name}/" . $self->{count}++)) % $n;
}

sub between
{
	my ($self, $low, $high) = @_;
	return $low + $self->below($high - $low + 1);
}

sub chance
{
	my ($self, $percent) = @_;
	return $self->below(100) < $percent;
}

sub pick
{
	my ($self, @list) = @_;
	return $list[ $self->below(scalar @list) ];
}

1;
