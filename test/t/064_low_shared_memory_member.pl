
# A member with less dynamic shared memory than the others.  It stops at an
# entry that it has no room for, neither skips it nor goes on without it, and
# has the same store as the others when it gets the memory.

use strict;
use warnings FATAL => 'all';

use PgraftCluster;
use PgraftSmallShm qw(confine take give_back);
use PostgreSQL::Test::Utils;
use Test::More;

my $cluster = PgraftCluster->new(nodes => 3);
confine($cluster, 3);
take(40);

# Start this member last, so that another one leads.
$cluster->start_node($_) foreach 1, 2;
my $leader = $cluster->wait_leader(1, 2);
$cluster->start_node(3);
is( $cluster->sql_ok($leader, q{
SELECT count(*) FROM generate_series(1, 30) AS i
 WHERE pgraft.kv_put('m' || i, repeat('m', 1000000))}),
	30, 'the leader takes more than one member can hold');
ok($cluster->wait_logged(3, qr/could not apply raft entry/),
	'the member with little memory waits');
is($cluster->sql_ok(3, q{SELECT count(*) = max(substr(key, 2)::int)
  FROM pgraft.kv_get_prefix('m')}), 't', 'and has skipped nothing');
give_back();
ok($cluster->wait_identical, 'it catches up when it has memory');

$cluster->pg($_)->stop foreach 1 .. 3;
done_testing();
