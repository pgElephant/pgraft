
=pod

=head1 NAME

Pgraft2xState - the files that pgraft 2.x leaves in pgraft.data_dir

=head1 SYNOPSIS

  use Pgraft2xState;

  my $history = Pgraft2xState->new('127.0.0.1:7001', '127.0.0.1:7002');
  $history->put('key', 'value');
  $history->delete('key');

  $history->write_node($dir, 1, store => $history->last);

=head1 DESCRIPTION

Makes the raft log, the raft snapshot and kv_store.dat of a cluster that ran
release 2.x, so that a test can start the current release on them without
having the old one.  The layouts and the rules by which entries change the
store were taken from the sources of 2.0 and 2.1, which are the same in this.

An object holds the history of a cluster: the committed raft log.  Each node
is then written as it would be at some point of it.

All integers in kv_store.dat have the byte order of the machine.  The test
has to run on a 64-bit one, as pgraft does.

=cut

package Pgraft2xState;

use strict;
use warnings FATAL => 'all';

use Carp;
use Digest::SHA qw(sha256_hex);

# Limits of the store in 2.x
use constant {
	MAX_KEYS => 1000,
	KEY_SIZE => 256,
	VALUE_SIZE => 1024
};

# Records of the raft log file
use constant {
	WAL_HARD_STATE => 1,
	WAL_ENTRY => 2,
	WAL_SNAPSHOT => 3
};

# CRC-32C, which protects both files
my @crc_table = map {
	my $crc = $_;
	$crc = $crc & 1 ? ($crc >> 1) ^ 0x82F63B78 : $crc >> 1 foreach 1 .. 8;
	$crc;
} 0 .. 255;

sub crc32c
{
	my $crc = 0xFFFFFFFF;
	$crc = $crc_table[ ($crc ^ $_) & 0xFF ] ^ ($crc >> 8)
	  foreach unpack 'C*', $_[0];
	return $crc ^ 0xFFFFFFFF;
}

# Protocol buffers: a varint, a number field and a bytes field
sub _varint
{
	my ($n) = @_;
	my $out = '';
	while ($n > 0x7F)
	{
		$out .= chr(($n & 0x7F) | 0x80);
		$n >>= 7;
	}
	return $out . chr($n);
}

sub _number { my ($field, $n) = @_; return _varint($field << 3) . _varint($n); }

sub _bytes
{
	my ($field, $data) = @_;
	return _varint($field << 3 | 2) . _varint(length $data) . $data;
}

=pod

=head1 METHODS

=over

=item Pgraft2xState->new(@addresses)

The history of a new cluster with these members, "host:port" each, whose IDs
are 1, 2 and so on.  2.x starts the log with one entry for each of them.  The
first leader adds an empty one.

=item $history->put($key, $value), $history->delete($key)

Add the entry of a write, whether or not 2.x then refuses it.  Neither may
hold characters that JSON has to escape.

=item $history->election

Add the empty entry of a new leader, in a new term.

All return the raft index of the entry.

=item $history->last

The index of the last entry.

=cut

sub new
{
	my ($class, @addresses) = @_;
	my $self = bless { members => scalar @addresses, term => 1, log => [] }, $class;

	foreach my $id (1 .. @addresses)
	{
		# ConfChange: ID, type (add a voter), node ID, context
		$self->_append(
			conf => 1,
			data => _number(1, 0) . _number(2, 0) . _number(3, $id)
			  . _bytes(4, $addresses[ $id - 1 ]));
	}
	$self->election;
	return $self;
}

sub _append
{
	my ($self, %entry) = @_;
	push @{ $self->{log} }, { %entry, term => $self->{term} };
	return $self->last;
}

sub last { my ($self) = @_; return scalar @{ $self->{log} }; }

sub election
{
	my ($self) = @_;
	$self->{term}++;
	return $self->_append;
}

sub put
{
	my ($self, $key, $value) = @_;
	return $self->_append(
		op => 'put',
		key => $key,
		value => $value,
		data => $self->_json('kv_put', key => $key, value => $value));
}

sub delete
{
	my ($self, $key) = @_;
	return $self->_append(
		op => 'delete',
		key => $key,
		data => $self->_json('kv_delete', key => $key));
}

# An entry as json-c writes it
sub _json
{
	my ($self, $type, @fields) = @_;
	my $index = $self->last + 1;
	my $json = qq({ "type": "$type");
	while (my ($name, $text) = splice @fields, 0, 2)
	{
		croak "cannot write \"$text\"" if $text =~ /["\\[:cntrl:]]/;
		$text =~ s{/}{\\/}g;
		$json .= qq(, "$name": "$text");
	}
	return $json . qq(, "timestamp": ) . _timestamp($index)
	  . qq(, "client_id": "pg_100_$index" });
}

sub _timestamp { my ($index) = @_; return 800_000_000_000_000 + $index * 1000; }

=pod

=item $history->store_at($index)

What 2.x had in its store after the entry at $index, as a hash: slots is the
array of its entries in the order 2.x kept them, applied the raft index the
store was at, puts and deletes the counters, and refused the number of
puts it did not carry out.

=item $history->contents($index)

The keys and values of that store as a hash.

=cut

sub store_at
{
	my ($self, $index) = @_;
	my %store =
	  (slots => [], applied => 0, puts => 0, deletes => 0, refused => 0);
	my $slots = $store{slots};
	my %at;

	foreach my $i (1 .. $index)
	{
		my $entry = $self->{log}[ $i - 1 ];
		my $op = $entry->{op} or next;
		my $key = $entry->{key};

		$store{applied} = $i;
		if ($op eq 'delete')
		{
			my $hole = delete $at{$key};
			next unless defined $hole;

			# The last entry fills the hole.
			my $moved = pop @$slots;
			if ($hole < @$slots)
			{
				$slots->[$hole] = $moved;
				$at{ $moved->{key} } = $hole;
			}
			$store{deletes}++;
		}
		elsif (length $key >= KEY_SIZE
			|| length $entry->{value} >= VALUE_SIZE
			|| (!exists $at{$key} && @$slots >= MAX_KEYS))
		{
			$store{refused}++;
		}
		else
		{
			if (!exists $at{$key})
			{
				$at{$key} = @$slots;
				push @$slots,
				  { key => $key, version => 0, created => _timestamp($i) };
			}
			my $slot = $slots->[ $at{$key} ];
			$slot->{value} = $entry->{value};
			$slot->{version}++;
			$slot->{updated} = _timestamp($i);
			$slot->{log_index} = $i;
			$store{puts}++;
		}
	}
	return \%store;
}

sub contents
{
	my ($self, $index) = @_;
	return { map { $_->{key} => $_->{value} } @{ $self->store_at($index)->{slots} } };
}

=pod

=item $history->image($index [, $applied])

The store after the entry at $index in the layout of kv_store.dat, version 1.
$applied is the raft index to write in it, if not that of the store: a
snapshot has its own index there.

=cut

sub image
{
	my ($self, $index, $applied) = @_;
	my $store = $self->store_at($index);
	my $gets = 7;

	# magic, version, size of an entry, number of entries; operations, applied
	# index, puts, deletes, gets
	my $image = pack 'L3 l q5', 0x4B565247, 1, 1320, scalar @{ $store->{slots} },
	  $store->{puts} + $store->{deletes} + $gets,
	  defined $applied ? $applied : $store->{applied},
	  $store->{puts}, $store->{deletes}, $gets;

	# key, value, version, two times, raft index, "deleted" and padding
	$image .= pack 'a256 a1024 q4 C x7', @$_{qw(key value version created updated log_index)}, 0
	  foreach @{ $store->{slots} };
	return seal($image);
}

=pod

=item Pgraft2xState::seal($data)

Data with the checksum that 2.x writes behind it.

=cut

sub seal { my ($data) = @_; return $data . pack('L', crc32c($data)); }

=pod

=item $history->write_node($dir, $id, %options)

Write the files of member $id to $dir, which has to exist.  The options are

  last      the last entry in the node's log (default: the last there is)
  commit    the commit index it has stored (default: last)
  store     the index at which kv_store.dat was saved (default: no file)
  snapshot  the index of its raft snapshot (default: none)
  base      with a snapshot: the last entry that the compacted log lacks
            (default: snapshot)
  token     pgraft.initial_cluster_token, to write pgraft_identity.json as
            2.1 does, for a member called "nodeN"; 2.0 has no such file

=back

=cut

sub write_node
{
	my ($self, $dir, $id, %options) = @_;
	my $last = $options{last} || $self->last;
	my $commit = $options{commit} || $last;
	my $snapshot = $options{snapshot} || 0;
	my $base = $options{base} || $snapshot;
	my $wal = '';

	croak 'the snapshot is not between the start and the end of the log'
	  if $base > $snapshot || $snapshot > $last;

	if ($snapshot)
	{
		# Snapshot: data, metadata (configuration with the voters, index, term)
		my $conf = join '', map { _number(1, $_) } 1 .. $self->{members};
		$conf .= _number(5, 0);
		$wal .= _record(WAL_SNAPSHOT,
			pack('Q>2', $base, $self->_term($base))
			  . _bytes(1, $self->image($snapshot, $snapshot))
			  . _bytes(2,
				_bytes(1, $conf) . _number(2, $snapshot) . _number(3, $self->_term($snapshot))
			  ));
	}
	foreach my $i ($base + 1 .. $last)
	{
		my $entry = $self->{log}[ $i - 1 ];

		# Entry: type, term, index, data
		$wal .= _record(WAL_ENTRY,
			_number(1, $entry->{conf} ? 1 : 0) . _number(2, $entry->{term}) . _number(3, $i)
			  . (defined $entry->{data} ? _bytes(4, $entry->{data}) : ''));
	}

	# HardState: term, vote (member 1 led), commit
	$wal .= _record(WAL_HARD_STATE,
		_number(1, $self->_term($last)) . _number(2, 1) . _number(3, $commit));

	_write_file("$dir/node_$id.wal", $wal);
	_write_file("$dir/kv_store.dat", $self->image($options{store}))
	  if defined $options{store};
	_write_file("$dir/pgraft_identity.json",
		sprintf '{"cluster":"%s","member_id":%d,"name":"node%d"}',
		substr(sha256_hex("pgraft cluster identity\0$options{token}"), 0, 32), $id, $id)
	  if defined $options{token};
	return;
}

sub _term { my ($self, $index) = @_; return $self->{log}[ $index - 1 ]{term}; }

# length of type and payload, their checksum, type, payload
sub _record
{
	my ($type, $payload) = @_;
	my $body = chr($type) . $payload;
	return pack('N N', length $body, crc32c($body)) . $body;
}

sub _write_file
{
	my ($path, $data) = @_;
	open my $file, '>:raw', $path or croak "could not create $path: $!";
	print $file $data;
	close $file or croak "could not write $path: $!";
	chmod 0600, $path or croak "could not set the mode of $path: $!";
	return;
}

1;
