
=pod

=head1 NAME

PgraftCluster - pgraft clusters for TAP tests

=head1 SYNOPSIS

  use PgraftCluster;

  my $cluster = PgraftCluster->new(nodes => 3, proxy => 1);
  $cluster->start;
  my $leader = $cluster->wait_leader;

  is($cluster->put($leader, 'key', 'value'), 't', 'write on the leader');

  $cluster->proxy->isolate($leader);
  my $new = $cluster->wait_leader($cluster->others($leader));

=head1 DESCRIPTION

Nodes are numbered from 1.  Node N is called "nodeN", is member N of the
cluster (the Nth in pgraft.initial_cluster), and is a
PostgreSQL::Test::Cluster underneath, which stops it when the test ends.  Its
raft state is in a directory next to the PostgreSQL data directory.

The election timeout is the default of one second.  A write that cannot be
committed is reported as unknown (NULL) after ten seconds, which cannot be
changed.  The background worker carries out one write every 100 ms at most, so
a test that needs a long raft log should not write it: see prepare_log().

If the environment variable EXTRA_CONF names a file, it is appended to every
node's postgresql.conf, for example to load pgraft from a directory of its
own.

=cut

package PgraftCluster;

use strict;
use warnings FATAL => 'all';

use Carp;
use Cwd qw(abs_path);
use Exporter 'import';
use File::Path qw(remove_tree);
use POSIX ();
use PostgreSQL::Test::Cluster;
use PostgreSQL::Test::Utils;
use Test::More;
use Time::HiRes qw(sleep time);

use PgraftProxy;

our @EXPORT_OK = qw(wait_until holds_for spawn);

# How long to wait for something that has to happen, unless told otherwise.
our $timeout = $ENV{PG_TEST_TIMEOUT_DEFAULT} || 90;

# Longer than any single statement of these tests takes.
my $sql_timeout = 60;

# Processes forked by spawn() and not yet waited for.
my %jobs;

=pod

=head1 FUNCTIONS

=over

=item wait_until($what, $code [, $seconds])

Call $code until it returns true, and return that value.  After $seconds
(default 90, or PG_TEST_TIMEOUT_DEFAULT) say what was waited for and return
false.

=cut

sub wait_until
{
	my ($what, $code, $seconds) = @_;
	my $deadline = time() + ($seconds || $timeout);

	while (1)
	{
		my $result = $code->();
		return $result if $result;
		last if time() >= $deadline;
		sleep 0.1;
	}
	diag("timed out waiting for $what");
	return;
}

=pod

=item holds_for($seconds, $code)

Whether $code returns true every time it is called for $seconds.  For things
that must not happen, of which there is no sign to wait for.

=cut

sub holds_for
{
	my ($seconds, $code) = @_;
	my $deadline = time() + $seconds;

	do
	{
		return 0 unless $code->();
		sleep 0.1;
	} while (time() < $deadline);
	return 1;
}

=pod

=item spawn($code)

Run $code in a process of its own and return its process ID.  The process
ends when $code returns; it is killed when the test ends before that.  It
cannot report test results: have it write to a file.

=item PgraftCluster::reap($pid [, $seconds])

Wait for such a process to end, and kill it if it does not.

=back

=cut

sub spawn
{
	my ($code) = @_;
	my $pid = fork();
	croak "fork failed: $!" unless defined $pid;
	if ($pid == 0)
	{
		# Not exit(): the END blocks would stop the servers of the test.
		$SIG{TERM} = $SIG{INT} = sub { POSIX::_exit(1) };
		%jobs = ();
		eval { $code->(); };
		print STDERR "background process: $@" if $@;
		POSIX::_exit($@ ? 1 : 0);
	}
	$jobs{$pid} = 1;
	return $pid;
}

sub reap
{
	my ($pid, $seconds) = @_;
	my $deadline = time() + ($seconds || $timeout);
	my $ended = 1;

	while (waitpid($pid, POSIX::WNOHANG()) == 0)
	{
		if (time() >= $deadline)
		{
			diag("background process $pid did not end, killing it");
			kill 'KILL', $pid;
			waitpid($pid, 0);
			$ended = 0;
			last;
		}
		sleep 0.05;
	}
	delete $jobs{$pid};
	return $ended;
}

# Runs before the END block of PostgreSQL::Test::Cluster, which stops the
# servers, because that module was loaded first.
END
{
	my $exit_code = $?;
	foreach my $pid (keys %jobs)
	{
		kill 'KILL', $pid;
		waitpid($pid, 0);
	}
	$? = $exit_code;
}

=pod

=head1 CLUSTERS

=over

=item PgraftCluster->new(%options)

Create the nodes of a cluster, without starting them.  The options are

  nodes    number of nodes (default 3)
  proxy    if true, the peers talk through a PgraftProxy
  conf     hash of settings for every node, on top of the default ones
  token    pgraft.initial_cluster_token
  name     put before the names of the servers, for a second cluster in one
           test; the members are called "nodeN" all the same
  install  directory of the PostgreSQL installation to run the nodes from, if
           not the one in PATH (see use_install())

=cut

sub new
{
	my ($class, %options) = @_;
	my $count = $options{nodes} || 3;

	my $self = bless {
		token => $options{token} || 'pgraft-tap-test',
		conf => $options{conf} || {},
		install => $options{install},
		name => $options{name} || '',
		founders => [ 1 .. $count ],
		nodes => {},
		proxy => $options{proxy} ? PgraftProxy->new : undef
	}, $class;

	# All addresses first: every node's configuration lists every member.
	$self->_reserve($_) foreach 1 .. $count;
	$self->_create($_, 'new', 1 .. $count) foreach 1 .. $count;
	return $self;
}

# Choose the peer ports of a node.
sub _reserve
{
	my ($self, $n) = @_;
	my $listen = PostgreSQL::Test::Cluster::get_free_port();
	my $public = $listen;

	if ($self->{proxy})
	{
		$public = PostgreSQL::Test::Cluster::get_free_port();
		$self->{proxy}->add_member($n, $public, $listen);
	}
	$self->{nodes}{$n} = { listen => $listen, public => $public };
	return;
}

sub _create
{
	my ($self, $n, $state, @members) = @_;
	my $node = PostgreSQL::Test::Cluster->new("$self->{name}node$n",
		$self->{install} ? (install_path => $self->{install}) : ());
	my $entry = $self->{nodes}{$n};

	$node->init;
	$entry->{pg} = $node;
	$entry->{raft_dir} = abs_path($node->basedir) . '/raft';
	mkdir $entry->{raft_dir}, 0700 or croak "could not create directory: $!";

	$self->set_conf(
		$n,
		'max_connections' => 50,
		'restart_after_crash' => 'on',
		'log_statement' => 'none',
		'shared_preload_libraries' => 'pgraft',
		'pgraft.name' => "node$n",
		'pgraft.initial_cluster' => $self->initial_cluster(@members),
		'pgraft.initial_cluster_state' => $state,
		'pgraft.initial_cluster_token' => $self->{token},
		'pgraft.listen_peer_urls' => "http://127.0.0.1:$entry->{listen}",
		'pgraft.data_dir' => $entry->{raft_dir},
		'pgraft.election_timeout' => 1000,
		'pgraft.heartbeat_interval' => 100,
		%{ $self->{conf} });
	$node->append_conf('postgresql.conf', slurp_file($ENV{EXTRA_CONF}))
	  if $ENV{EXTRA_CONF};
	$self->use_install($n, $self->{install}) if $self->{install};
	return;
}

=pod

=item $cluster->prepare_log($count, $prefix [, $keys])

Give the nodes that new() created, before any of them is started, the raft log
of a cluster that has run: its bootstrap, an election and $count writes, all
committed.  They apply the writes when they start, which takes a moment where
making them would take minutes.  The keys are "${prefix}_1" to
"${prefix}_$keys" (default: $count), over and over, with the values a writer
(see below) gives them.

=cut

sub prepare_log
{
	my ($self, $count, $prefix, $keys) = @_;
	my @members = @{ $self->{founders} };
	my $index = 0;
	my $log = '';

	# In raft's protocol buffers: an entry has type, term, index and data; a
	# configuration change has ID, type, member and address; the state has term,
	# vote and commit index.  Types 0 are a normal entry and the addition of a
	# voter.
	foreach my $n (@members)
	{
		my $address = '127.0.0.1:' . $self->peer_port($n);
		$log .= _wal_record(2,
			_message(1, 1, ++$index, \_message(0, 0, $n, \$address)));
	}
	$log .= _wal_record(2, _message(0, 2, ++$index));
	foreach my $i (0 .. $count - 1)
	{
		my $key = "${prefix}_" . ($i % ($keys || $count) + 1);
		my $put = qq({ "type": "kv_put", "key": "$key", "value": "v:$key", )
		  . qq("timestamp": 0, "client_id": "prepared_$i" });
		$log .= _wal_record(2, _message(0, 2, ++$index, \$put));
	}
	$log .= _wal_record(1, _message(2, 1, $index));

	foreach my $n (@members)
	{
		open my $file, '>:raw', $self->wal_file($n)
		  or croak "could not create the raft log: $!";
		print $file $log;
		close $file or croak "could not write the raft log: $!";
	}
	return;
}

# A protocol buffer whose fields are numbered from 1.  A reference is to a
# string, anything else is a number.
sub _message
{
	my (@fields) = @_;
	my $out = '';
	foreach my $i (1 .. @fields)
	{
		my $value = $fields[ $i - 1 ];
		$out .= ref $value
		  ? _varint($i << 3 | 2) . _varint(length $$value) . $$value
		  : _varint($i << 3) . _varint($value);
	}
	return $out;
}

sub _varint
{
	my ($value) = @_;
	my $out = '';
	while ($value > 127)
	{
		$out .= chr($value & 127 | 128);
		$value >>= 7;
	}
	return $out . chr($value);
}

# A record of the raft log file: length, CRC-32C, type and payload.
my @crc_table = map {
	my $crc = $_;
	$crc = $crc & 1 ? $crc >> 1 ^ 0x82F63B78 : $crc >> 1 foreach 1 .. 8;
	$crc;
} 0 .. 255;

sub _wal_record
{
	my ($type, $payload) = @_;
	my $body = chr($type) . $payload;
	my $crc = 0xFFFFFFFF;
	$crc = $crc_table[ ($crc ^ $_) & 255 ] ^ $crc >> 8 foreach unpack 'C*', $body;
	return pack('N N', length $body, $crc ^ 0xFFFFFFFF) . $body;
}

=pod

=item $cluster->add_node($n)

Create one more node, configured to join the running cluster (with
pgraft.initial_cluster_state = 'existing').  Neither starts it nor makes it a
member.

=item $cluster->reset_node($n)

Take away the raft state of a stopped node and configure it to join as a new
member.

=cut

sub add_node
{
	my ($self, $n) = @_;
	$self->_reserve($n);
	$self->_create($n, 'existing', $self->nodes);
	return;
}

sub reset_node
{
	my ($self, $n) = @_;
	my $dir = $self->raft_dir($n);
	remove_tree($dir);
	mkdir $dir, 0700 or croak "could not create directory: $!";
	$self->set_conf(
		$n,
		'pgraft.initial_cluster' => $self->initial_cluster($self->nodes),
		'pgraft.initial_cluster_state' => 'existing');
	return;
}

=pod

=item $cluster->nodes, $cluster->others($n, ...)

The numbers of all nodes, and of all but some.

=item $cluster->pg($n)

The PostgreSQL::Test::Cluster of a node.

=item $cluster->proxy

The PgraftProxy, if there is one.  Its member IDs are the node numbers.

=item $cluster->peer_port($n), $cluster->listen_port($n)

The port in the member's URL, and the one it listens on.  They differ only
with a proxy.

=item $cluster->raft_dir($n), $cluster->wal_file($n)

pgraft.data_dir of a node, and its raft log.

=item $cluster->initial_cluster(@nodes)

The value of pgraft.initial_cluster that lists these nodes, in this order.

=cut

sub nodes
{
	my ($self) = @_;
	return sort { $a <=> $b } keys %{ $self->{nodes} };
}

sub others
{
	my ($self, @not) = @_;
	my %not = map { $_ => 1 } @not;
	return grep { !$not{$_} } $self->nodes;
}

sub pg          { my ($self, $n) = @_; return $self->{nodes}{$n}{pg}; }
sub proxy       { my ($self) = @_; return $self->{proxy}; }
sub peer_port   { my ($self, $n) = @_; return $self->{nodes}{$n}{public}; }
sub listen_port { my ($self, $n) = @_; return $self->{nodes}{$n}{listen}; }
sub raft_dir    { my ($self, $n) = @_; return $self->{nodes}{$n}{raft_dir}; }

sub wal_file
{
	my ($self, $n) = @_;
	return $self->raft_dir($n) . "/node_$n.wal";
}

sub initial_cluster
{
	my ($self, @members) = @_;
	return join ',',
	  map { "node$_=http://127.0.0.1:" . $self->peer_port($_) } @members;
}

=pod

=item $cluster->set_conf($n, setting => value, ...)

Append settings to a node's postgresql.conf, where they override earlier
ones.  Restart or reload the node afterwards.

=cut

sub set_conf
{
	my ($self, $n, @settings) = @_;
	my $text = '';
	while (my ($name, $value) = splice @settings, 0, 2)
	{
		$value =~ s/'/''/g;
		$text .= "$name = '$value'\n";
	}
	$self->pg($n)->append_conf('postgresql.conf', $text);
	return;
}

=pod

=item $cluster->use_install($n, $directory)

Run a stopped node from another PostgreSQL installation from now on, as after
installing other files over the ones it had.  It must be of the same major
version, with bin and lib in $directory.

=cut

sub use_install
{
	my ($self, $n, $directory) = @_;
	my $libdir = `"$directory/bin/pg_config" --pkglibdir`;
	croak "no PostgreSQL installation in $directory" if $? != 0;
	chomp $libdir;

	# The nodes of one cluster can be on different installations, which
	# PostgreSQL::Test::Cluster has no public way to change.  The path of the
	# Go library is compiled in, so it has to be set for a copied one.
	$self->pg($n)->{_install_path} = $directory;
	$self->set_conf($n,
		'pgraft.go_library_path' => "$libdir/pgraft_go."
		  . ($^O eq 'darwin' ? 'dylib' : 'so'));
	return;
}

=pod

=item $cluster->start

Start every node and create the extension.

=item $cluster->start_node($n), $cluster->stop_node($n [, $mode])

Start or stop a node.  $mode is that of pg_ctl stop; the default is "fast".

=item $cluster->restart_nodes(@nodes)

Stop all these nodes, then start them again.

=item $cluster->raft_running($n)

Whether the node's server answers and says that raft runs.

=cut

sub start
{
	my ($self) = @_;
	$self->start_node($_) foreach $self->nodes;
	return;
}

sub start_node
{
	my ($self, $n) = @_;
	$self->pg($n)->start;
	if (!$self->{nodes}{$n}{extension})
	{
		$self->sql_ok($n, 'CREATE EXTENSION pgraft');
		$self->{nodes}{$n}{extension} = 1;
	}
	return;
}

sub stop_node
{
	my ($self, $n, $mode) = @_;
	$self->pg($n)->stop($mode || 'fast');
	return;
}

sub restart_nodes
{
	my ($self, @nodes) = @_;
	$self->stop_node($_) foreach @nodes;
	$self->start_node($_) foreach @nodes;
	return;
}

sub raft_running
{
	my ($self, $n) = @_;
	my $state = $self->sql($n, 'SELECT pgraft.get_worker_state()');
	return defined $state && $state eq 'RUNNING';
}

=pod

=item $cluster->try_sql($n, $sql)

Run SQL on a node; return psql's exit status, its output and its messages.
The status is not 0 when the server is down or the statement failed.

=item $cluster->sql($n, $sql)

The output, or undef if it failed.

=item $cluster->sql_ok($n, $sql)

The output; dies if it failed.

=cut

sub try_sql
{
	my ($self, $n, $sql) = @_;
	my $timed_out;

	# Some versions of IPC::Run die when psql exits without reading its input,
	# as it does when the server is down.
	my ($status, $out, $err) = eval {
		$self->pg($n)->psql(
			'postgres', $sql,
			timeout => $sql_timeout,
			timed_out => \$timed_out);
	};
	return (-1, '', "psql failed: $@") unless defined $status;
	return (-1, $out, "psql timed out: $err") if $timed_out;
	return ($status, $out, $err);
}

sub sql
{
	my ($self, $n, $sql) = @_;
	my ($status, $out) = $self->try_sql($n, $sql);
	return $status == 0 ? $out : undef;
}

sub sql_ok
{
	my ($self, $n, $sql) = @_;
	my ($status, $out, $err) = $self->try_sql($n, $sql);
	croak "node$n: \"$sql\" failed: $err" if $status != 0;
	return $out;
}

=pod

=item $cluster->status($n)

What the node says of the cluster, as a hash with leader (a node number, or
0), is_leader, term and applied (the raft index the key/value store is at);
undef if the server does not answer.

=item $cluster->is_leader($n), $cluster->term($n)

Parts of it.

=item $cluster->leader(@nodes)

The leader, if all the nodes (default: all) name the same one and it is one
of them and agrees; otherwise undef.

=item $cluster->wait_leader(@nodes)

Wait until there is one and return it.  Dies if there is none in time: there
is no point in going on.

=item $cluster->claimed_leader(@nodes)

The node that says it is the leader; of several, the one with the highest
term.  For clients that have to carry on while the nodes disagree.

=cut

sub status
{
	my ($self, $n) = @_;
	my $out = $self->sql($n,
		"SELECT greatest(pgraft.get_leader(), 0), pgraft.is_leader()::int, "
		  . "pgraft.get_term(), "
		  . "(SELECT last_applied_index FROM pgraft.kv_get_stats())");
	return unless defined $out && $out =~ /^(\d+)\|([01])\|(-?\d+)\|(\d+)$/;
	return { leader => $1, is_leader => $2, term => $3, applied => $4 };
}

sub is_leader
{
	my ($self, $n) = @_;
	my $status = $self->status($n);
	return $status && $status->{is_leader};
}

sub term
{
	my ($self, $n) = @_;
	my $status = $self->status($n);
	return $status ? $status->{term} : -1;
}

sub leader
{
	my ($self, @nodes) = @_;
	@nodes = $self->nodes unless @nodes;
	my ($leader, $agrees);

	foreach my $n (@nodes)
	{
		my $status = $self->status($n) or return;
		$leader = $status->{leader} unless defined $leader;
		return if $status->{leader} == 0 || $status->{leader} != $leader;
		$agrees = 1 if $n == $leader && $status->{is_leader};
	}
	return $agrees ? $leader : undef;
}

sub wait_leader
{
	my ($self, @nodes) = @_;
	@nodes = $self->nodes unless @nodes;
	my $leader =
	  wait_until("a leader agreed by nodes @nodes", sub { $self->leader(@nodes) });
	croak "no leader among nodes @nodes" unless $leader;
	note("node$leader leads nodes @nodes");
	return $leader;
}

sub claimed_leader
{
	my ($self, @nodes) = @_;
	@nodes = $self->nodes unless @nodes;
	my ($leader, $term) = (undef, -1);

	foreach my $n (@nodes)
	{
		my $status = $self->status($n) or next;
		($leader, $term) = ($n, $status->{term})
		  if $status->{is_leader} && $status->{term} > $term;
	}
	return $leader;
}

=pod

=item $cluster->put($n, $key, $value)

pgraft.kv_put() on a node: 't', 'f', 'null' (outcome unknown) or 'error'.  In
list context also what psql printed as messages.

=item $cluster->start_put($n, $key, $value)

The same in the background.  Returns a function that waits for the write to
end and returns its result.

=item $cluster->fill($n, $prefix, $count)

Write that many keys, "${prefix}_1" and so on, with the values a writer (see
below) gives them, and return how many writes returned true.

=item $cluster->get($n, $key)

The value on that node, '' if there is none and undef if the node is down.

=item $cluster->wait_value($n, $key, $value)

Wait until a node has it.

=cut

sub put
{
	my ($self, $n, $key, $value) = @_;
	my ($status, $out, $err) = $self->try_sql($n,
		"SELECT coalesce(pgraft.kv_put('$key', '$value')::text, 'null')");
	my $result = $status != 0 ? 'error' : $out;
	$result = 't' if $result eq 'true';
	$result = 'f' if $result eq 'false';
	note("node$n: kv_put('$key') gave $result", $err ? ": $err" : '');
	return wantarray ? ($result, $err) : $result;
}

my $puts = 0;

sub start_put
{
	my ($self, $n, $key, $value) = @_;
	my $file =
	  $PostgreSQL::Test::Utils::tmp_check . "/put_$$" . '_' . ++$puts;
	my $pid = spawn(
		sub { append_to_file($file, scalar $self->put($n, $key, $value)); });
	return sub {
		reap($pid);
		return -e $file ? slurp_file($file) : 'error';
	};
}

sub fill
{
	my ($self, $n, $prefix, $count) = @_;
	return $self->sql_ok($n,
		"SELECT count(*) FILTER (WHERE pgraft.kv_put("
		  . "'${prefix}_' || i, 'v:${prefix}_' || i)) "
		  . "FROM generate_series(1, $count) AS i");
}

sub get
{
	my ($self, $n, $key) = @_;
	return $self->sql($n, "SELECT pgraft.kv_get('$key')");
}

sub wait_value
{
	my ($self, $n, $key, $value) = @_;
	return wait_until(
		"\"$key\" on node$n",
		sub {
			my $found = $self->get($n, $key);
			return defined $found && $found eq $value;
		});
}

=pod

=item $cluster->digest($n)

The number of keys and a digest of every key with its value.  Two nodes with
the same digest have the same store.

=item $cluster->wait_identical(@nodes)

Wait until the stores of the nodes (default: all) are the same.  Nothing may
be writing meanwhile.

=item $cluster->wait_caught_up($n, @nodes)

Wait until a node has applied everything that any of the others (default: all
others) has applied by now.

=cut

sub digest
{
	my ($self, $n) = @_;
	return $self->sql(
		$n, q{
SELECT count(*) || ':' ||
       coalesce(md5(string_agg(concat_ws('|', k, md5(pgraft.kv_get(k))),
                               ',' ORDER BY k COLLATE "C")), '')
  FROM json_array_elements_text(pgraft.kv_list_keys()::json) AS k});
}

sub wait_identical
{
	my ($self, @nodes) = @_;
	@nodes = $self->nodes unless @nodes;
	my @digests;

	my $same = wait_until(
		"identical stores on nodes @nodes",
		sub {
			@digests = map { $self->digest($_) } @nodes;
			return !grep { !defined $_ || $_ ne ($digests[0] || '') } @digests;
		});
	diag("node$nodes[$_] has ", $digests[$_] || 'no answer')
	  foreach $same ? () : 0 .. $#nodes;
	return $same;
}

sub wait_caught_up
{
	my ($self, $n, @nodes) = @_;
	@nodes = $self->others($n) unless @nodes;
	my $target = 0;

	foreach my $other (@nodes)
	{
		my $status = $self->status($other) or next;
		$target = $status->{applied} if $status->{applied} > $target;
	}
	return wait_until(
		"node$n to apply raft index $target",
		sub {
			my $status = $self->status($n);
			return $status && $status->{applied} >= $target;
		});
}

=pod

=item $cluster->add_member($n), $cluster->remove($n)

Change the membership on whichever node leads, trying again until it has
succeeded, and return true if it did.  Both may be repeated.

=item $cluster->members($n)

The members a node lists, as "1,2,4".

=item $cluster->wait_members($n, $members)

Wait until it lists these.

=cut

sub add_member
{
	my ($self, $n) = @_;
	return $self->_change_members(
		"pgraft.add_node($n, '127.0.0.1', " . $self->peer_port($n) . ")");
}

sub remove
{
	my ($self, $n) = @_;
	return $self->_change_members("pgraft.remove_node($n)");
}

sub _change_members
{
	my ($self, $call) = @_;
	return wait_until(
		"$call to succeed",
		sub {
			my $leader = $self->claimed_leader or return;
			my $out = $self->sql($leader, "SELECT $call");
			return defined $out && $out eq 't';
		});
}

sub members
{
	my ($self, $n) = @_;
	return $self->sql($n,
		"SELECT string_agg(node_id::text, ',' ORDER BY node_id) "
		  . "FROM pgraft.get_nodes()");
}

sub wait_members
{
	my ($self, $n, $members) = @_;
	my $found;
	my $same = wait_until(
		"node$n to list the members $members",
		sub {
			$found = $self->members($n);
			return defined $found && $found eq $members;
		});
	diag("node$n lists ", defined $found ? $found : 'nothing') unless $same;
	return $same;
}

=pod

=item $cluster->log_position($n)

The current end of a node's server log.

=item $cluster->logged($n, $regex, $position)

Whether the log has a match after a position (default: anywhere).

=item $cluster->wait_logged($n, $regex, $position)

Wait for one.

=cut

sub log_position
{
	my ($self, $n) = @_;
	return -s $self->pg($n)->logfile || 0;
}

sub logged
{
	my ($self, $n, $regex, $position) = @_;
	return 0 unless -e $self->pg($n)->logfile;
	my $log = slurp_file($self->pg($n)->logfile, $position || 0);
	return defined $log && $log =~ $regex ? 1 : 0;
}

sub wait_logged
{
	my ($self, $n, $regex, $position) = @_;
	return wait_until("node$n to log $regex",
		sub { $self->logged($n, $regex, $position) });
}

=pod

=item $cluster->worker_pid($n)

The process ID of a node's pgraft background worker, undef if it does not
run.

=cut

sub worker_pid
{
	my ($self, $n) = @_;
	open my $file, '<', $self->pg($n)->data_dir . '/postmaster.pid' or return;
	my $postmaster = <$file>;
	close $file;
	return unless defined $postmaster && $postmaster =~ /^(\d+)/;
	$postmaster = $1;

	# The worker has no database connection, so pg_stat_activity is no help.
	foreach my $process (split /\n/, `ps -A -o pid= -o ppid= -o args=`)
	{
		return $1
		  if $process =~ /^\s*(\d+)\s+(\d+)\s.*pgraft worker/
		  && $2 == $postmaster;
	}
	return;
}

=pod

=item $cluster->start_writer($prefix [, @nodes])

Start a client that writes new keys, one after the other, to whichever of the
nodes (default: all) leads, and carries on through failures.  Returns a
writer, with these methods:

=over

=item $writer->acked, $writer->failed, $writer->unknown

Lists of the keys whose write returned true, false, or neither.

=item $writer->wait_more($count)

Wait until $count more writes have been acknowledged.

=item $writer->stop

Stop writing.

=back

The value of each key is the key with "v:" before it.

=item $cluster->missing($n, @keys)

Which of a writer's keys a node does not have, or has with another value.

=item $cluster->check_writer($writer, @nodes)

Four tests, for a writer that has been stopped: the nodes (default: all) come
to have the same store, every acknowledged write is on each of them, no write
that was reported as failed is, and there were acknowledged writes at all.

=back

=cut

sub start_writer
{
	my ($self, $prefix, @nodes) = @_;
	@nodes = $self->nodes unless @nodes;
	return PgraftCluster::Writer->_start($self, $prefix, @nodes);
}

sub missing
{
	my ($self, $n, @keys) = @_;
	return () unless @keys;
	my $list = join ',', map { "'$_'" } @keys;
	my $out = $self->sql_ok($n,
		"SELECT k FROM unnest(ARRAY[$list]) AS k "
		  . "WHERE pgraft.kv_get(k) IS DISTINCT FROM 'v:' || k");
	return split /\n/, $out;
}

sub check_writer
{
	my ($self, $writer, @nodes) = @_;
	@nodes = $self->nodes unless @nodes;
	local $Test::Builder::Level = $Test::Builder::Level + 1;

	my @acked = $writer->acked;
	my @failed = $writer->failed;
	cmp_ok(scalar @acked, '>', 0, 'writes were acknowledged');
	note(scalar(@acked), ' writes acknowledged, ',
		scalar(@failed), ' failed, ', scalar($writer->unknown), ' unknown');

	ok($self->wait_identical(@nodes), "nodes @nodes have the same store");
	my @lost = map { my $n = $_; map { "$_ on node$n" } $self->missing($n, @acked) }
	  @nodes;
	is(join(', ', @lost), '', 'no acknowledged write is lost');

	my @applied;
	foreach my $n (@nodes)
	{
		my %missing = map { $_ => 1 } $self->missing($n, @failed);
		push @applied, map { "$_ on node$n" } grep { !$missing{$_} } @failed;
	}
	is(join(', ', @applied), '', 'no write reported as failed was applied');
	return;
}

package PgraftCluster::Writer;

use strict;
use warnings FATAL => 'all';

use PostgreSQL::Test::Utils ();
use Time::HiRes qw(sleep);

my $writers = 0;

sub _start
{
	my ($class, $cluster, $prefix, @nodes) = @_;
	my $base =
	  $PostgreSQL::Test::Utils::tmp_check . "/writer_$$" . '_' . ++$writers;
	my $self = bless {
		results => "$base.results",
		stop_file => "$base.stop",
		owner => $$
	}, $class;

	PostgreSQL::Test::Utils::append_to_file($self->{results}, '');
	$self->{pid} = PgraftCluster::spawn(
		sub { $self->_write($cluster, $prefix, @nodes); });
	return $self;
}

# The body of the writing process.  psql gets a few writes at a time, to spare
# starting it for each of them, and stops at the first that is not
# acknowledged.
sub _write
{
	my ($self, $cluster, $prefix, @nodes) = @_;
	my $next = 1;
	my $leader;

	while (!-e $self->{stop_file} && getppid() == $self->{owner})
	{
		$leader = $cluster->claimed_leader(@nodes) unless $leader;
		if (!$leader)
		{
			sleep 0.05;
			next;
		}

		my $script = '';
		foreach my $key (map { "${prefix}_$_" } $next .. $next + 9)
		{
			$script .= "\\echo try $key\n"
			  . "SELECT coalesce(w::text, 'null') AS result, w IS NOT TRUE AS stop"
			  . " FROM pgraft.kv_put('$key', 'v:$key') AS w \\gset\n"
			  . "\\echo :result $key\n"
			  . "\\if :stop\n\\q\n\\endif\n";
		}
		my ($status, $out, $err) = $cluster->try_sql($leader, $script);
		$out = '' unless defined $out;

		# A write is unknown if it was tried and there is no answer, unless
		# the node refused to try.
		my %result;
		foreach my $line (split /\n/, $out)
		{
			my ($word, $key) = split / /, $line;
			$result{$key} = $word eq 'try' ? 'null' : $word;
			$next++ if $word eq 'try';
		}
		my @lines;
		foreach my $key (sort keys %result)
		{
			next
			  if $result{$key} eq 'null'
			  && $err =~ /only allowed on the leader/;
			push @lines, "$result{$key} $key\n";
		}
		PostgreSQL::Test::Utils::append_to_file($self->{results},
			join('', @lines));
		$leader = undef if $status != 0 || grep { !/^true / } @lines;
	}
	return;
}

sub _keys
{
	my ($self, $result) = @_;
	return map { /^\Q$result\E (\S+)$/ ? $1 : () } split /\n/,
	  PostgreSQL::Test::Utils::slurp_file($self->{results});
}

sub acked   { my ($self) = @_; return $self->_keys('true'); }
sub failed  { my ($self) = @_; return $self->_keys('false'); }
sub unknown { my ($self) = @_; return $self->_keys('null'); }

sub wait_more
{
	my ($self, $count) = @_;
	my $target = $self->acked + $count;
	return PgraftCluster::wait_until("$count more acknowledged writes",
		sub { $self->acked >= $target });
}

sub stop
{
	my ($self) = @_;
	return 1 unless $self->{pid};
	PostgreSQL::Test::Utils::append_to_file($self->{stop_file}, '');
	my $ended = PgraftCluster::reap($self->{pid});
	$self->{pid} = undef;
	return $ended;
}

1;
