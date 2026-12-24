
# The store holds 1000 keys.  A write that needs one more is in the raft log
# like any other, so every node has to refuse it alike, whoever leads.

use strict;
use warnings FATAL => 'all';

use PgraftCluster qw(wait_until);
use Test::More;

my $cluster = PgraftCluster->new(nodes => 3);
$cluster->prepare_log(1000, 'key');
$cluster->start;

my $leader = $cluster->wait_leader;
my $count = "SELECT num_entries FROM pgraft.kv_get_stats()";
foreach my $n ($cluster->nodes)
{
	ok( wait_until(
			"node$n to have 1000 keys",
			sub { ($cluster->sql($n, $count) || 0) == 1000 }),
		"node$n has 1000 keys");
}

my ($result, $message) = $cluster->put($leader, 'one_more', 'x');
is($result, 'f', 'a write of one more key is reported as failed');
like($message, qr/the store is full/, 'and the message says why');
is($cluster->put($leader, 'key_1', 'changed'),
	't', 'a key that is there can be changed');
is($cluster->sql($leader, "SELECT pgraft.kv_delete('key_2')"),
	't', 'and one can be deleted');
is($cluster->put($leader, 'one_more', 'y'), 't', 'which makes room for another');
is(scalar $cluster->put($leader, 'two_more', 'x'), 'f', 'but not for two');

# The refused write is the last entry of the log.  No node may apply it later.
ok($cluster->wait_identical, 'all nodes have the same store');
my $digest = $cluster->digest($leader);
like($digest, qr/^1000:/, 'with 1000 keys');
$cluster->restart_nodes($cluster->nodes);
$cluster->wait_leader;
foreach my $n ($cluster->nodes)
{
	is($cluster->digest($n), $digest, "node$n has it after a restart");
}

done_testing();
