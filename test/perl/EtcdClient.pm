=pod

=head1 NAME

EtcdClient - a client of etcd's JSON gateway for TAP tests

=head1 SYNOPSIS

  use EtcdClient qw(b64 unb64);

  my $client = EtcdClient->new(port => 2379, user => 'app', password => 'x');
  my ($status, $body) =
    $client->call('/v3/kv/put', { key => b64('k'), value => b64('v') });
  is($client->get('k'), 'v');

  my $watch = $client->watch({ key => b64('k') });
  my $message = $watch->next;

=head1 DESCRIPTION

It uses only modules that come with Perl, and does not know which program
answers, so the same requests can be sent to pgraft and to etcd.

=cut

package EtcdClient;

use strict;
use warnings FATAL => 'all';

use Carp;
use Exporter 'import';
use HTTP::Tiny;
use IO::Select;
use IO::Socket::INET;
use JSON::PP;
use MIME::Base64 ();
use Time::HiRes qw(time);

our @EXPORT_OK = qw(b64 unb64 prefix_end);

sub b64   { return MIME::Base64::encode_base64($_[0], ''); }
sub unb64 { return MIME::Base64::decode_base64($_[0]); }

# The end of the range of all keys with a prefix.
sub prefix_end
{
	my ($prefix) = @_;
	return substr($prefix, 0, -1) . chr(ord(substr($prefix, -1)) + 1);
}

=pod

=over

=item EtcdClient->new(port => $port [, user => $user, password => $password] [, timeout => $seconds])

With a user, every request carries the name and the password.  The timeout is
for a server that sends nothing; the default is 30 seconds.

=item $client->call($path [, \%message])

POST a message, or with none GET the path.  Returns the HTTP status and the
decoded answer.  The status is 599 if there was no answer.

=item $client->put($key, $value [, %fields]), $client->get($key [, %fields])

put returns whether it succeeded, and get the value, undef without the key.

=item $client->can_write

Whether a write is accepted.  It changes nothing, the revision included.

=item $client->watch(\%create_request), $client->stream($path, \%message)

Start a stream; $stream->next([$seconds]) returns its next message, or undef
if it ends or nothing arrives in time (default 30), $stream->status the HTTP
status, and $stream->close ends it.

=back

=cut

sub new
{
	my ($class, %options) = @_;
	my $self = bless {%options}, $class;

	$self->{http} = HTTP::Tiny->new(
		timeout => $options{timeout} || 30,
		no_proxy => '127.0.0.1');
	$self->{headers} = { 'Content-Type' => 'application/json' };
	$self->{headers}{Authorization} =
	  'Basic ' . b64("$self->{user}:$self->{password}")
	  if defined $self->{user};
	return $self;
}

sub call
{
	my ($self, $path, $message) = @_;
	my %options = (headers => $self->{headers});
	$options{content} = encode_json($message) if defined $message;

	my $answer =
	  $self->{http}->request(defined $message ? 'POST' : 'GET',
		"http://127.0.0.1:$self->{port}$path", \%options);
	my $body = eval { decode_json($answer->{content}) };
	$body = { not_json => $answer->{content} } unless ref $body eq 'HASH';
	return ($answer->{status}, $body);
}

sub put
{
	my ($self, $key, $value, %fields) = @_;
	my ($status) = $self->call('/v3/kv/put',
		{ key => b64($key), value => b64($value), %fields });
	return $status == 200;
}

sub get
{
	my ($self, $key, %fields) = @_;
	my ($status, $body) =
	  $self->call('/v3/kv/range', { key => b64($key), %fields });
	return unless $status == 200 && $body->{kvs};
	my $value = $body->{kvs}[0]{value};
	return defined $value ? unb64($value) : '';
}

sub can_write
{
	my ($self) = @_;
	my ($status) =
	  $self->call('/v3/kv/deleterange', { key => b64('no such key') });
	return $status == 200;
}

sub watch
{
	my ($self, $create) = @_;
	return $self->stream('/v3/watch', { create_request => $create });
}

sub stream
{
	my ($self, $path, $message) = @_;
	my $body = encode_json($message);
	my $headers = join '',
	  map { "$_: $self->{headers}{$_}\r\n" } keys %{ $self->{headers} };
	my $socket = IO::Socket::INET->new(
		PeerAddr => '127.0.0.1',
		PeerPort => $self->{port},
		Timeout => 10) or croak "could not connect to port $self->{port}: $!";

	print $socket "POST $path HTTP/1.1\r\nHost: 127.0.0.1\r\n$headers"
	  . 'Content-Length: '
	  . length($body)
	  . "\r\n\r\n$body";
	$socket->flush;
	my $stream = bless { socket => $socket, data => '', begun => 0 },
	  'EtcdClient::Stream';
	return $stream;
}

package EtcdClient::Stream;

use strict;
use warnings FATAL => 'all';

use JSON::PP;
use Time::HiRes qw(time);

# Read more; false at the end of the stream or the deadline.
sub _fill
{
	my ($self, $deadline) = @_;
	my $wait = $deadline - time();

	return 0
	  if $wait <= 0
	  || !IO::Select->new($self->{socket})->can_read($wait);
	my $n = sysread($self->{socket}, $self->{data}, 65536, length $self->{data});
	return $n;
}

sub status
{
	my ($self) = @_;
	my $deadline = time() + 30;

	while (!$self->{begun})
	{
		if ($self->{data} =~ s{^HTTP/1\.1 (\d+).*?\r\n\r\n}{}s)
		{
			$self->{status} = $1;
			$self->{begun} = 1;
		}
		elsif (!$self->_fill($deadline))
		{
			return 0;
		}
	}
	return $self->{status};
}

# The server sends a message on a line and flushes it, so the sizes of the
# chunks are on lines of their own.
sub next
{
	my ($self, $seconds) = @_;
	my $deadline = time() + ($seconds || 30);

	return unless $self->status;
	while (1)
	{
		while ($self->{data} =~ s/^(.*?)\n//)
		{
			my $line = $1;
			return decode_json($line) if $line =~ /^\{/;
		}
		return unless $self->_fill($deadline);
	}
}

sub close
{
	my ($self) = @_;
	$self->{socket}->close;
	return;
}

1;
