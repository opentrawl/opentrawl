#!/usr/bin/env python3

from __future__ import annotations

import subprocess
import tempfile
import unittest
from pathlib import Path


ROOT = Path(__file__).resolve().parent.parent


class CheckCleanTests(unittest.TestCase):
    def run_guard(self, path: str, content: bytes) -> subprocess.CompletedProcess[str]:
        with tempfile.TemporaryDirectory() as directory:
            repo = Path(directory)
            subprocess.run(["git", "init", "-q"], cwd=repo, check=True)
            target = repo / path
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_bytes(content)
            subprocess.run(["git", "add", path], cwd=repo, check=True)
            return subprocess.run(
                ["python3", str(ROOT / "scripts/check_clean.py")],
                cwd=repo,
                text=True,
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                check=False,
            )

    def test_rejects_phone_number_in_test_source(self) -> None:
        result = self.run_guard("sample_test.go", ("+" + "14155550100").encode())
        self.assertEqual(result.returncode, 1)

    def test_rejects_phone_number_in_testdata(self) -> None:
        result = self.run_guard("testdata/sample.txt", ("+" + "14155550100").encode())
        self.assertEqual(result.returncode, 1)

    def test_rejects_named_home_path(self) -> None:
        result = self.run_guard("sample.txt", ("/" + "Users/private/project").encode())
        self.assertEqual(result.returncode, 1)

    def test_rejects_unapproved_archive(self) -> None:
        result = self.run_guard("testdata/archive.db", b"synthetic")
        self.assertEqual(result.returncode, 1)


if __name__ == "__main__":
    unittest.main()
