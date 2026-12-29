
=pod

=head1 NAME

PgraftWorkload - clients that use a cluster at once and record what they see

=head1 SYNOPSIS

  my $workload = PgraftWorkload->new($cluster, seed => 1, ports => \%port,
      directory => $directory);
  $workload->start(sql => 4, http => 4);
  $workload->wait_more(50);
  $workload->stop;
  $workload->read_everything($_) foreach $cluster->nodes;
  my @files = $workload->files;

=head1 DESCRIPTION

Each client is a process with one operation under way at a time: a read of a
key or a prefix, consistent or of what the node has applied, a put, a delete,
a conditional write, a delete of a prefix, or a transaction on several keys.
Half of them use the SQL functions through a psql that stays connected, and
half the etcd API of the client port.  They move from node to node, and go on
through every failure.  All keys start with "k/".

What a client asks, when, and what it is told goes to a file of its own, in the
format that F<test/linearizability/history.go> describes.  The outcome of an
operation is one of

  ok       with the answer
  failed   pgraft said that it was not carried out and will not be
  unknown  anything else: no answer, or one that leaves it open

so an error that is not on the list of those that promise "not carried out" is
unknown, which is always safe to say.

The operations a client chooses follow from the seed.  When they run, and so
what they meet, does not.

=cut

package PgraftWorkload;

use strict;
use warnings FATAL => 'all';

use Carp;
use JSON::PP;
use PostgreSQL::Test::Utils ();

use EtcdClient;
use PgraftCluster;
use PgraftRandom;

# Every value is written once: the checker tells writes apart by them.
my @groups = ('k/a/', 'k/b/');
my @keys = map { my $group = $_; map { "$group$_" } 1 .. 3 } @groups;

# Never deleted, so that a read of all keys has a row to report the revision
# in.
my $anchor = 'k/0';

# Errors that say that a write was not made.
my $sql_refusal =
  qr/only allowed on the leader|does not accept writes yet|the transaction failed:|raft is not running/;
my $http_refusal =
  qr/^(?:etcdserver: no leader|pgraft: not every member is known to support this API|pgraft: this member has not caught up)/;

=pod

=head1 METHODS

=over

=item PgraftWorkload->new($cluster, %options)

The options are

  seed       what the operations are derived from
  ports      hash of the client port of each node
  user, password  for the client port, if it asks for them
  directory  where to write the history

It writes the first key, so there has to be a leader.

=item $workload->start(sql => $count, http => $count)

Start the clients.

=item $workload->wait_more($count)

Wait until $count more operations of clients of each kind have succeeded.

=item $workload->stop

Let every client finish its operation and end.  Returns true if all did.

=item $workload->read_everything($n)

Read all keys on a node, in every way there is, as part of the history.  Dies
if that fails.

=item $workload->files

The files with the history.

=item $workload->counts

How often each kind of operation ended in each way, as a hash with keys such
as "sql put ok".

=back

=cut

sub new
{
	my ($class, $cluster, %options) = @_;
	my $self = bless {
		%options,
		cluster => $cluster,
		stop_file => "$options{directory}/stop",
		files => [],
		pids => []
	}, $class;

	my $client = $self->_client('sql', 'first');
	PgraftCluster::wait_until(
		'the first write',
		sub {
			$client->{node} = $cluster->claimed_leader or return;
			$client->run(_put($anchor, 'anchor-' . ++$client->{count})) eq 'ok';
		}) or croak 'no write succeeded';
	return $self;
}

sub _client
{
	my ($self, $via, $name) = @_;
	my $file = "$self->{directory}/$name.history";
	push @{ $self->{files} }, $file;
	return PgraftWorkload::Client->_new($self, $via, $name, $file);
}

sub start
{
	my ($self, %count) = @_;
	my $number = 0;
	my @nodes = $self->{cluster}->nodes;

	foreach my $via (sort keys %count)
	{
		foreach my $i (1 .. $count{$via})
		{
			my $client = $self->_client($via, "$via$i");
			$client->{random} = PgraftRandom->new($self->{seed}, ++$number);
			$client->{node} = $nodes[ $number % @nodes ];
			push @{ $self->{pids} }, PgraftCluster::spawn(sub { $client->loop });
		}
	}
	return;
}

sub files { my ($self) = @_; return @{ $self->{files} }; }

sub _succeeded
{
	my ($self, $via) = @_;
	my $count = 0;
	foreach my $file (grep { m{/$via\d+\.history$} && -e $_ } $self->files)
	{
		# Only what is new, as the files grow long.
		my $seen = $self->{seen}{$file} ||= { at => 0, count => 0 };
		my $text = PostgreSQL::Test::Utils::slurp_file($file, $seen->{at});
		$text =~ s/[^\n]*\z//;
		$seen->{at} += length $text;
		$seen->{count} += () = $text =~ /"outcome":"ok"/g;
		$count += $seen->{count};
	}
	return $count;
}

sub wait_more
{
	my ($self, $count) = @_;
	my %target = map { $_ => $self->_succeeded($_) + $count } qw(sql http);
	return PgraftCluster::wait_until("$count more operations of each kind",
		sub { !grep { $self->_succeeded($_) < $target{$_} } keys %target });
}

sub stop
{
	my ($self) = @_;
	PostgreSQL::Test::Utils::append_to_file($self->{stop_file}, '');
	my $failed = grep { !PgraftCluster::reap($_) || $? != 0 } @{ $self->{pids} };
	$self->{pids} = [];
	return !$failed;
}

sub read_everything
{
	my ($self, $n) = @_;
	foreach my $via (qw(sql http))
	{
		my $client = $self->{last}{$via} ||= $self->_client($via, "last_$via");
		$client->{node} = $n;
		foreach my $read (qw(consistent local))
		{
			my $outcome = $client->run(_read($read, 'k/', 1));
			croak "node$n: the last $read read over $via: $outcome"
			  if $outcome ne 'ok';
		}
	}
	return;
}

sub counts
{
	my ($self) = @_;
	my %count;
	foreach my $file (grep { -e $_ } $self->files)
	{
		my $what;
		open my $in, '<', $file or croak "could not read $file: $!";
		while (my $line = <$in>)
		{
			my $record = decode_json($line);
			if ($record->{type} eq 'call')
			{
				$what = "$record->{via} $record->{kind}";
				next;
			}
			$count{"$what $record->{outcome}"}++;
		}
		close $in;
	}
	return %count;
}

# Operations, in the form of a transaction.  "kind" is for the statistics.
sub _put
{
	my ($key, $value) = @_;
	return {
		kind => 'put',
		success => [ { op => 'put', key => $key, value => $value } ]
	};
}

sub _read
{
	my ($read, $key, $prefix) = @_;
	return {
		kind => $read . ($prefix ? ' prefix read' : ' read'),
		read => $read,
		success => [ _on_range('range', $key, $prefix) ]
	};
}

sub _on_range
{
	my ($op, $key, $prefix) = @_;
	return { op => $op, key => $key, $prefix ? (prefix => JSON::PP::true) : () };
}

package PgraftWorkload::Client;

use strict;
use warnings FATAL => 'all';

use Carp;
use File::Spec;
use IO::Select;
use JSON::PP;
use POSIX ();
use Time::HiRes qw(sleep clock_gettime CLOCK_MONOTONIC);

my $json = JSON::PP->new->canonical->utf8;

sub _new
{
	my ($class, $workload, $via, $name, $file) = @_;
	return bless {
		workload => $workload,
		cluster => $workload->{cluster},
		via => $via,
		name => $name,
		file => $file,
		owner => $$,
		count => 0,
		known => {},
		http => {}
	}, $class;
}

# Microseconds.  All processes of the host have this clock in common.
sub now { return int(clock_gettime(CLOCK_MONOTONIC) * 1e6); }

# The body of a client process.
sub loop
{
	my ($self) = @_;
	my $random = $self->{random};
	my @nodes = $self->{cluster}->nodes;

	local $SIG{PIPE} = 'IGNORE';
	while (!-e $self->{workload}{stop_file} && getppid() == $self->{owner})
	{
		my $outcome = $self->run($self->choose);

		# A pause, so that the history of a run is of a size that can be
		# checked, and a longer one when a node does not work.
		sleep($random->between(5, 25) / 1000);
		if ($outcome ne 'ok')
		{
			sleep($random->between(20, 80) / 1000);

			# By SQL only the leader takes writes.  Look for it, but not
			# always, so that others are asked too.
			my $leader;
			$leader = $self->{cluster}->claimed_leader
			  if delete $self->{refused} && $random->chance(75);
			$self->{node} = $leader || $random->pick(@nodes);
		}
		elsif ($random->chance(10))
		{
			$self->{node} = $random->pick(@nodes);
		}
	}
	$self->disconnect;
	return;
}

# The next operation.
sub choose
{
	my ($self) = @_;
	my $random = $self->{random};
	my $roll = $random->below(100);
	my $key = $random->pick(@keys);
	my $value = "$self->{name}-" . ++$self->{count};

	return PgraftWorkload::_read('consistent', $key, 0) if $roll < 20;
	return PgraftWorkload::_read('consistent', $random->pick('k/', @groups), 1)
	  if $roll < 34;
	return PgraftWorkload::_read('local', $key, 0) if $roll < 39;
	return PgraftWorkload::_read('local', 'k/', 1) if $roll < 45;
	return PgraftWorkload::_put($key, $value) if $roll < 59;
	return {
		kind => 'delete',
		success => [ PgraftWorkload::_on_range('delete', $key, 0) ]
	  }
	  if $roll < 65;
	return {
		kind => 'conditional put',
		compare => [ $self->_unchanged($key) ],
		success => [ { op => 'put', key => $key, value => $value } ]
	  }
	  if $roll < 79;
	return {
		kind => 'conditional delete',
		compare => [ $self->_unchanged($key) ],
		success => [ PgraftWorkload::_on_range('delete', $key, 0) ]
	  }
	  if $roll < 83;
	return {
		kind => 'prefix delete',
		success => [ PgraftWorkload::_on_range('delete', $groups[1], 1) ]
	  }
	  if $roll < 86;

	# A key of each group, so that a read of a prefix sees both.
	my ($one, $two) = map { $_ . $random->between(1, 3) } @groups;
	my $compare = $random->pick(
		$self->_unchanged($one),
		{ key => $two, target => 'version', cmp => '<', value => $random->between(1, 4) },
		{ key => $key, target => 'create_revision', cmp => '=', value => 0 },
		{ key => $one, target => 'value', cmp => '!=', value => "$self->{name}-1" });
	return {
		kind => 'transaction',
		compare => [ $compare, $random->chance(30) ? $self->_unchanged($two) : () ],
		success => [
			{ op => 'put', key => $one, value => $value },
			{ op => 'put', key => $two, value => $value },
			PgraftWorkload::_on_range('range', 'k/', 1)
		],
		failure => [
			PgraftWorkload::_on_range('range', $one, 0),
			$random->chance(50)
			? { op => 'put', key => $two, value => "$value-else" }
			: PgraftWorkload::_on_range('delete', $two, 0),
			PgraftWorkload::_on_range('range', $groups[1], 1)
		]
	};
}

# A compare that holds if nobody has written a key since this client last heard
# of it.
sub _unchanged
{
	my ($self, $key) = @_;
	return {
		key => $key,
		target => 'mod_revision',
		cmp => '=',
		value => ($self->{known}{$key} || 0) + 0
	};
}

# Carry out an operation on the client's node and record it.  Returns its
# outcome.
sub run
{
	my ($self, $op) = @_;
	my $n = $self->{node};
	my ($session, $carry_out);

	if ($self->{via} eq 'sql')
	{
		# Not part of the operation: nothing is asked for before there is a
		# connection.
		$self->_connect($n) or return 'failed';
		my ($sql, $read_row) = _as_sql($op);
		$session = "$self->{name}/$n/$self->{connection}";
		$carry_out = sub { $self->_run_sql($op, $sql, $read_row) };
	}
	else
	{
		my ($path, $message) = _as_http($op);
		$session = "$self->{name}/$n";
		$carry_out = sub { $self->_run_http($n, $op, $path, $message) };
	}

	$self->_record(
		{
			type => 'call',
			client => $self->{name},
			session => $session,
			node => $n + 0,
			via => $self->{via},
			time => now(),
			%$op
		});
	my ($outcome, $result) = $carry_out->();
	my $time = now();

	# A read of an empty prefix by SQL has no row, and so no revision.  Before
	# the first write arrived on a node that is no news.
	$outcome = 'failed'
	  if $outcome eq 'ok' && ($op->{read} || '') eq 'local' && !$result->{revision};

	$self->_record(
		{
			type => 'return',
			client => $self->{name},
			time => $time,
			outcome => $outcome,
			$outcome eq 'ok' ? (result => $result) : ()
		});
	$self->_learn($op, $result) if $outcome eq 'ok';
	return $outcome;
}

# One write for each line, so that a client that is killed leaves whole ones.
sub _record
{
	my ($self, $record) = @_;
	if (!$self->{out} || $self->{writer} != $$)
	{
		open $self->{out}, '>>', $self->{file} or croak "could not open $self->{file}: $!";
		$self->{writer} = $$;
	}
	my $line = $json->encode($record) . "\n";
	my $written = syswrite($self->{out}, $line);
	croak "could not write to $self->{file}: $!"
	  unless defined $written && $written == length $line;
	return;
}

# Keep the revisions of the keys that an answer reports.
sub _learn
{
	my ($self, $op, $result) = @_;
	foreach my $response (@{ $result->{responses} || [] })
	{
		next unless $response->{op} eq 'range';
		$self->{known}{ $_->{key} } = $_->{mod_revision}
		  foreach grep { $_->{mod_revision} } @{ $response->{kvs} };
		$self->{known}{ $op->{success}[0]{key} } = 0
		  if $op->{read} && !@{ $response->{kvs} };
	}
	return;
}

# ---------------------------------------------------------------------------
# SQL
# ---------------------------------------------------------------------------

# How long an operation may take before the client gives up on the session.
# pgraft.write_timeout ends it long before that unless the server hangs.
my $sql_timeout = 20;

# A psql that stays connected to node $n.
sub _connect
{
	my ($self, $n) = @_;
	return 1 if $self->{psql} && $self->{psql}{node} == $n;
	$self->disconnect;

	pipe(my $in, my $to) or croak "pipe failed: $!";
	pipe(my $from, my $out) or croak "pipe failed: $!";
	my @command =
	  ('psql', '-XAtq', '-d', $self->{cluster}->pg($n)->connstr('postgres'));
	my $pid = fork();
	croak "fork failed: $!" unless defined $pid;
	if ($pid == 0)
	{
		$SIG{$_} = 'DEFAULT' for qw(TERM INT PIPE);
		open STDIN, '<&', $in or POSIX::_exit(127);
		open STDOUT, '>&', $out or POSIX::_exit(127);
		open STDERR, '>', File::Spec->devnull or POSIX::_exit(127);
		close $_ foreach $in, $to, $from, $out;
		{ no warnings; exec @command; }
		POSIX::_exit(127);
	}
	close $in;
	close $out;
	$self->{psql} = { node => $n, pid => $pid, to => $to, from => $from, data => '' };
	$self->{connection}++;

	my ($answered, $row) = $self->_query('SELECT 1');
	return 1 if $answered && $row eq '1';
	$self->disconnect;
	return 0;
}

sub disconnect
{
	my ($self) = @_;
	my $psql = delete $self->{psql} or return;
	close $psql->{to};
	close $psql->{from};
	kill 'KILL', $psql->{pid};
	local $?;
	waitpid($psql->{pid}, 0);
	return;
}

sub DESTROY
{
	my ($self) = @_;

	# A forked process has a copy of the object, but not the psql.
	$self->disconnect if $self->{psql} && ($self->{writer} || 0) == $$;
	return;
}

# Run a statement that returns one line.  Returns whether it was answered, the
# line, and the message if it failed.  The connection is gone if it was not.
sub _query
{
	my ($self, $sql) = @_;
	my $psql = $self->{psql};
	my $script = "$sql;\n\\echo END :ERROR :LAST_ERROR_MESSAGE\n";
	my $deadline = clock_gettime(CLOCK_MONOTONIC) + $sql_timeout;

	local $SIG{PIPE} = 'IGNORE';
	my $written = syswrite($psql->{to}, $script);
	if (defined $written && $written == length $script)
	{
		while (1)
		{
			return (1, $1, $2 eq 'true' ? $3 : undef)
			  if $psql->{data} =~ s/\A(.*?)\n?^END (true|false) ?([^\n]*)\n//ms;
			my $wait = $deadline - clock_gettime(CLOCK_MONOTONIC);
			last if $wait <= 0;
			next unless IO::Select->new($psql->{from})->can_read($wait);
			my $n = sysread($psql->{from}, $psql->{data}, 65536, length $psql->{data});
			next if !defined $n && $!{EINTR};
			last unless $n;
		}
	}
	$self->disconnect;
	return 0;
}

# The statement for an operation, and how to read the JSON it returns: a
# function that gives the result, or undef if the outcome is not known.
sub _as_sql
{
	my ($op) = @_;
	my $action = $op->{success}[0];
	my $key = "'$action->{key}'";
	my $kind = $op->{kind};
	my $consistent = ($op->{read} || '') eq 'consistent' ? 'true' : 'false';
	my $row = sub { return "SELECT row_to_json(r) FROM pgraft.$_[0] AS r" };

	if ($op->{read} && $action->{prefix})
	{
		return ("SELECT coalesce(jsonb_agg(to_jsonb(r)), '[]') "
			  . "FROM pgraft.kv_get_prefix($key, consistent => $consistent) AS r",
			sub {
				my ($rows) = @_;
				return {
					@$rows ? (revision => $rows->[0]{revision}) : (),
					responses => [ { op => 'range', kvs => [ map { _kv($_) } @$rows ] } ]
				};
			});
	}
	if ($op->{read} && $consistent eq 'true' && $key =~ /1'$/)
	{
		# The function without revisions gets a share of the keys.
		return ("SELECT json_build_object('value', pgraft.kv_get($key, true))",
			sub {
				my $value = $_[0]{value};
				return {
					responses => [ {
							op => 'range',
							kvs => [
								defined $value
								? { key => $action->{key}, value => $value }
								: ()
							]
						} ]
				};
			});
	}
	if ($op->{read})
	{
		return ($row->("kv_get_entry($key, $consistent)"),
			sub {
				my ($entry) = @_;
				return {
					revision => $entry->{revision},
					responses => [ {
							op => 'range',
							kvs => [
								defined $entry->{mod_revision}
								? _kv({ %$entry, key => $action->{key} })
								: ()
							]
						} ]
				};
			});
	}
	if ($kind eq 'put' && $key =~ /[01]'$/ || $kind eq 'delete')
	{
		# These report nothing but success.  The checker has to try places for
		# them, so most puts are made in a way that reports the revision.
		my $call =
		  $kind eq 'put'
		  ? "kv_put($key, '$action->{value}')"
		  : "kv_delete($key)";
		return ("SELECT json_build_object('done', pgraft.$call)",
			sub {
				my $done = $_[0]{done};
				return unless defined $done;
				return $done ? {} : 'failed';
			});
	}
	if ($kind =~ /^conditional/)
	{
		my $revision = $op->{compare}[0]{value};
		my $call =
		  $kind eq 'conditional put'
		  ? "kv_put_if($key, '$action->{value}', $revision)"
		  : "kv_delete_if($key, $revision)";
		return ($row->($call),
			sub { return defined $_[0]{succeeded} ? $_[0] : undef; });
	}
	if ($kind eq 'prefix delete')
	{
		return ($row->("kv_delete_prefix($key)"),
			sub {
				my ($r) = @_;
				return unless defined $r->{revision};
				return {
					revision => $r->{revision},
					responses => [ { op => 'delete', deleted => $r->{deleted} } ]
				};
			});
	}

	my %document = map { $_ => $op->{$_} || [] } qw(compare success failure);
	return ("SELECT json_build_object('txn', pgraft.kv_txn('"
		  . $json->encode(\%document)
		  . "'))",
		sub { return $_[0]{txn}; });
}

sub _kv
{
	my ($from) = @_;
	return { map { $_ => $from->{$_} }
		  qw(key value create_revision mod_revision version) };
}

# Returns the outcome and the result.
sub _run_sql
{
	my ($self, $op, $sql, $read_row) = @_;
	my ($answered, $line, $error) = $self->_query($sql);

	return 'unknown' unless $answered;
	$self->{refused} = 1 if defined $error && $error =~ /only allowed on the leader/;
	return $op->{read} || $error =~ $sql_refusal ? 'failed' : 'unknown'
	  if defined $error;
	my $row = eval { $json->decode($line) };
	croak "\"$sql\" returned \"$line\"" unless ref $row;
	my $result = $read_row->($row);
	return 'unknown' unless defined $result;
	return 'failed' if $result eq 'failed';
	return ('ok', $result);
}

# ---------------------------------------------------------------------------
# The client port
# ---------------------------------------------------------------------------

my %etcd_target = (
	value => [ 'VALUE', 'value' ],
	version => [ 'VERSION', 'version' ],
	mod_revision => [ 'MOD', 'mod_revision' ],
	create_revision => [ 'CREATE', 'create_revision' ]);
my %etcd_result =
  ('=' => 'EQUAL', '!=' => 'NOT_EQUAL', '<' => 'LESS', '>' => 'GREATER');
my %etcd_action =
  (range => 'range', put => 'put', delete => 'delete_range');

# The path and the message for an operation.
sub _as_http
{
	my ($op) = @_;
	my @success = @{ $op->{success} };

	return ('/v3/kv/range',
		{
			_etcd_message($success[0]),
			$op->{read} eq 'local' ? (serializable => JSON::PP::true) : ()
		}) if $op->{read};
	if (!$op->{compare} && @success == 1)
	{
		my $path = $success[0]{op} eq 'put' ? 'put' : 'deleterange';
		return ("/v3/kv/$path", { _etcd_message($success[0]) });
	}

	my %message;
	foreach my $compare (@{ $op->{compare} || [] })
	{
		my ($target, $field) = @{ $etcd_target{ $compare->{target} } };
		push @{ $message{compare} },
		  {
			key => EtcdClient::b64($compare->{key}),
			target => $target,
			result => $etcd_result{ $compare->{cmp} },
			$field => $target eq 'VALUE'
			? EtcdClient::b64($compare->{value})
			: $compare->{value}
		  };
	}
	foreach my $branch (qw(success failure))
	{
		$message{$branch} = [
			map { { "request_$etcd_action{$_->{op}}" => { _etcd_message($_) } } }
			  @{ $op->{$branch} || [] } ];
	}
	return ('/v3/kv/txn', \%message);
}

sub _etcd_message
{
	my ($action) = @_;
	return (
		key => EtcdClient::b64($action->{key}),
		$action->{prefix}
		? (range_end => EtcdClient::b64(EtcdClient::prefix_end($action->{key})))
		: (),
		$action->{op} eq 'put' ? (value => EtcdClient::b64($action->{value})) : ());
}

# What an action reported, from its part of the answer.
sub _etcd_response
{
	my ($action, $answer) = @_;
	my $what = $action->{op};
	return { op => $what } if $what eq 'put';
	return { op => $what, deleted => ($answer->{deleted} || 0) + 0 }
	  if $what eq 'delete';
	return {
		op => $what,
		kvs => [
			map {
				{
					key => EtcdClient::unb64($_->{key}),
					value => EtcdClient::unb64($_->{value}),
					create_revision => $_->{create_revision} + 0,
					mod_revision => $_->{mod_revision} + 0,
					version => $_->{version} + 0
				}
			} @{ $answer->{kvs} || [] }
		]
	};
}

# Returns the outcome and the result.
sub _run_http
{
	my ($self, $n, $op, $path, $message) = @_;
	my $workload = $self->{workload};
	my $http = $self->{http}{$n} ||= EtcdClient->new(
		port => $workload->{ports}{$n},
		user => $workload->{user},
		password => $workload->{password},
		timeout => $sql_timeout);
	my ($status, $body) = $http->call($path, $message);

	if ($status != 200)
	{
		return 'failed' if $op->{read};
		return 'failed'
		  if $status == 599 && ($body->{not_json} || '') =~ /^Could not connect/;
		return ($body->{message} || '') =~ $http_refusal ? 'failed' : 'unknown';
	}

	# A connection that ends in the middle of an answer can leave status 200.
	my $revision = $body->{header} && $body->{header}{revision};
	return $op->{read} ? 'failed' : 'unknown' unless $revision;

	my $succeeded = $body->{succeeded} ? 1 : 0;
	my @actions = @{ $op->{success} };
	my @answers = ($body);
	if ($path eq '/v3/kv/txn')
	{
		@actions = @{ $op->{failure} || [] } if !$succeeded;
		@answers = map { (values %$_)[0] } @{ $body->{responses} || [] };
		croak "$path: the answer has " . @answers . ' responses for ' . @actions
		  if @answers != @actions;
	}
	return (
		'ok',
		{
			revision => $revision + 0,
			$path eq '/v3/kv/txn'
			? (succeeded => $succeeded ? JSON::PP::true : JSON::PP::false)
			: (),
			responses =>
			  [ map { _etcd_response($actions[$_], $answers[$_]) } 0 .. $#actions ]
		});
}

1;
