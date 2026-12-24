#!/usr/bin/env bash
#
# Installs the pinned Patroni into a new virtual environment.
#
#   test/patroni/install.sh DIRECTORY
#
#   PYTHON  the Python to make it with, 3.11 or later (default python3)
#
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
venv=${1:?usage: install.sh DIRECTORY}

pip_install() {
    "$venv/bin/python" -m pip install --quiet --disable-pip-version-check \
        --require-hashes "$@"
}

"${PYTHON:-python3}" -m venv "$venv"
# With build isolation pip would fetch the build tools itself, and not check
# them against our checksums.
pip_install --only-binary :all: -r "$here/requirements-build.txt"
pip_install --no-build-isolation -r "$here/requirements.txt"
"$venv/bin/patroni" --version
