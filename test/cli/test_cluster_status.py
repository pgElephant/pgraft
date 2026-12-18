"""Exercise the read-only --status CLI without Docker or PostgreSQL."""

import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest


CLI = Path(__file__).resolve().parents[2] / "scripts" / "pgraft_cluster.py"


class ClusterStatusTests(unittest.TestCase):
    def run_status(self, fail_members=False):
        with tempfile.TemporaryDirectory() as tmp:
            bin_dir = Path(tmp)
            docker = bin_dir / "docker"
            docker.write_text(
                "#!/bin/sh\nprintf '%s\\n' 'pgraft-primary   Up   7001->5432'\n"
            )
            psql = bin_dir / "psql"
            psql.write_text(
                """#!/bin/sh
case "$*" in
    *pgraft.member_list*)
        if [ "${PGRAFT_TEST_FAIL_MEMBERS:-0}" = 1 ]; then
            echo 'synthetic member query failure' >&2
            exit 1
        fi
        echo 'node 1 | leader'
        ;;
    *pg_stat_replication*)
        echo 'replica1 | streaming'
        ;;
    *) exit 2 ;;
esac
"""
            )
            for command in (docker, psql):
                command.chmod(0o755)
            return subprocess.run(
                [sys.executable, str(CLI), "--docker", "--status"],
                env={
                    **os.environ,
                    "PATH": f"{bin_dir}:{os.defpath}",
                    "PGRAFT_TEST_FAIL_MEMBERS": "1" if fail_members else "0",
                },
                capture_output=True,
                text=True,
                timeout=5,
            )

    def test_displays_all_status_sections(self):
        result = self.run_status()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("pgraft-primary   Up", result.stdout)
        self.assertIn("node 1 | leader", result.stdout)
        self.assertIn("replica1 | streaming", result.stdout)

    def test_reports_failure_without_skipping_later_probes(self):
        result = self.run_status(fail_members=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("synthetic member query failure", result.stderr)
        self.assertIn("replica1 | streaming", result.stdout)


if __name__ == "__main__":
    unittest.main()
