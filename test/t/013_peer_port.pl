
# Strangers on the port the peers talk through: a client that speaks another
# protocol, one that claims to be a member, and many that say nothing.

use strict;
use warnings FATAL => 'all';

use IO::Select;
use IO::Socket::INET;
use PgraftCluster qw(holds_for);
use Test::More;

my $cluster = PgraftCluster->new(nodes => 3);
$cluster->start;
my $leader = $cluster->wait_leader;
my $term = $cluster->term($leader);

sub connect_to_leader
{
	my $sock = IO::Socket::INET->new(
		PeerAddr => '127.0.0.1',
		PeerPort => $cluster->listen_port($leader),
		Proto => 'tcp') or die "could not connect to the peer port: $!";
	return $sock;
}

# Whether the node ends the connection, without waiting for ever.
sub closed_by_node
{
	my ($sock) = @_;
	while (IO::Select->new($sock)->can_read(30))
	{
		return 1 unless sysread $sock, my $data, 4096;
	}
	return 0;
}

$SIG{PIPE} = 'IGNORE';

my $position = $cluster->log_position($leader);
my $http = connect_to_leader();
syswrite $http, "GET / HTTP/1.1\r\nHost: 127.0.0.1\r\nAccept: */*\r\n\r\n";
ok(closed_by_node($http), 'an HTTP client is turned away');
ok($cluster->wait_logged($leader, qr/rejecting peer connection/, $position),
	'and logged');

# The right greeting, in the name of a member, but no proof of the token.
$position = $cluster->log_position($leader);
my ($member) = $cluster->others($leader);
my $impostor = connect_to_leader();
syswrite $impostor, pack('a4 C Q>', 'PGRF', 1, $member) . 'n' x 16;
syswrite $impostor, 'm' x 64;
ok(closed_by_node($impostor), 'a client without the cluster token is turned away');
ok($cluster->wait_logged($leader, qr/rejecting peer connection/, $position),
	'and logged');

my @silent = map { connect_to_leader() } 1 .. 50;
is($cluster->put($leader, 'key', 'x'), 't', 'writes go on meanwhile');
ok( holds_for(
		3,
		sub {
			my $status = $cluster->status($leader);
			return $status && $status->{is_leader} && $status->{term} == $term;
		}),
	'and the leader stays');
close $_ foreach @silent;
ok($cluster->wait_identical, 'all nodes have the same store');

done_testing();
