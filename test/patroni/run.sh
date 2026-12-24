#!/usr/bin/env bash
#
# Runs an unmodified Patroni on a pgraft cluster through its etcd3 backend.
#
# Three PostgreSQL servers with pgraft are the store.  Patroni manages three
# more, which do not load pgraft.  Every scenario starts from a healthy
# cluster and leaves one behind:
#
#   bootstrap        three empty data directories become one cluster
#   failover         the primary is killed, and later comes back
#   switchover       patronictl moves the primary
#   store_restarts   each store node, and the store's leader, crashes and
#                    comes back; the primary does not notice
#   stale_store_node a store node that was down while the primary changed
#                    comes back; the new primary does not notice
#   store_majority   two store nodes are lost, and come back
#   patroni_restarts every Patroni node is restarted in turn
#   partition        the primary is cut off from the store and the others
#
#   test/patroni/run.sh                     all of them
#   test/patroni/run.sh failover partition  some of them, after a bootstrap
#
# pgraft must already be installed ("make install") in the PostgreSQL that
# PG_CONFIG names.  Needed as well: the openssl command, Python 3.11 or later
# with the venv module, and, to install Patroni, access to a package index.
#
#   PG_CONFIG   pg_config of that installation (default: from PATH)
#   WORKDIR     where everything lives (default: a new temporary directory,
#               removed on success)
#   BASEPORT    first of the ports used (default 28400, up to BASEPORT+199)
#   EXTRA_CONF  file appended to the postgresql.conf of the store nodes, e.g.
#               to load pgraft from a non-standard location
#   PYTHON      the Python to make the virtual environment with (default
#               python3)
#   VENV        virtual environment with Patroni; made if it does not exist
#               (default: WORKDIR/venv)
#   DCS         "pgraft" (default), or "etcd" to run the same scenarios on a
#               real etcd: what fails there too is not pgraft's doing
#   ETCD        the etcd program for that (default: from PATH)
#
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
remove_workdir=
if [ -z "${WORKDIR:-}" ]; then
    WORKDIR=$(mktemp -d)
    remove_workdir=1
fi
mkdir -p "$WORKDIR"
WORKDIR=$(cd "$WORKDIR" && pwd)
VENV=${VENV:-$WORKDIR/venv}

if ! [ -x "$VENV/bin/patroni" ]; then
    echo "installing Patroni into $VENV"
    "$here/install.sh" "$VENV"
fi

export PG_CONFIG=${PG_CONFIG:-pg_config} WORKDIR VENV
export BASEPORT=${BASEPORT:-28400} DCS=${DCS:-pgraft} ETCD=${ETCD:-etcd}
status=0
PYTHONDONTWRITEBYTECODE=1 "$VENV/bin/python" "$here/scenarios.py" "$@" || status=$?

if [ "$status" -ne 0 ]; then
    echo "the logs are in $WORKDIR"
elif [ -n "$remove_workdir" ]; then
    rm -rf "$WORKDIR"
fi
exit "$status"
