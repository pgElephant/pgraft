
=pod

=head1 NAME

PgraftSmallShm - nodes with little dynamic shared memory

=head1 SYNOPSIS

  use PgraftSmallShm qw(confine take give_back);

  confine($cluster, 1);    # before the node starts
  take(40);                # leaves it 40 MB less
  give_back();

=head1 DESCRIPTION

The segments of a node are files on a small file system, whose mount point
PGRAFT_SMALL_FS names.  To mount one takes privileges that the tests do not
have, so the caller does it.  Tests that use this module are skipped without
one.  They expect 64 MB, as /dev/shm has in a container unless told otherwise:

  sudo mount -t tmpfs -o size=64m,mode=1777 tmpfs /mnt/small

Only one node at a time can be on it.  Tests that prove runs in parallel wait
for each other.

=cut

package PgraftSmallShm;

use strict;
use warnings FATAL => 'all';

use Exporter 'import';
use Fcntl qw(:flock);
use File::Path qw(remove_tree);
use Test::More;

our @EXPORT_OK = qw(confine take give_back);

my $small = $ENV{PGRAFT_SMALL_FS};
plan skip_all => 'PGRAFT_SMALL_FS does not name the mount point of a small file system'
  unless $small && -d $small && -w $small;

# Held until the test ends, and so by its nodes no longer than that.  A lexical
# variable would be freed, and the lock with it, once this file has been read.
our $lock;
open $lock, '>', "$small/lock" or die "could not create file: $!";
flock($lock, LOCK_EX) or die "could not lock file: $!";

# Left behind by a test that was killed.
give_back();
remove_tree("$small/dsm");

# Put a node's dynamic shared memory on the small file system.
sub confine
{
	my ($cluster, $n) = @_;
	my $dir = $cluster->pg($n)->data_dir . '/pg_dynshmem';
	mkdir "$small/dsm", 0700 or die "could not create directory: $!";
	remove_tree($dir);
	symlink "$small/dsm", $dir or die "could not create link: $!";
	$cluster->set_conf($n, 'dynamic_shared_memory_type' => 'mmap');
	return;
}

# Leave a node less room, or give it all of it back.
sub take
{
	my ($megabytes) = @_;
	open my $file, '>', "$small/ballast" or die "could not create file: $!";
	binmode $file;
	foreach (1 .. $megabytes)
	{
		print $file "\0" x 1048576 or die "could not write file: $!";
	}
	close $file or die "could not write file: $!";
	return;
}

sub give_back
{
	unlink "$small/ballast";
	return;
}

1;
