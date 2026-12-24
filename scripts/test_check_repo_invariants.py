"""Exercise the checker exclusively against disposable Git repositories."""

import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path


class RepoInvariantsTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        # A caller such as a Git hook may export the real repository's index.
        self.env = {k: v for k, v in os.environ.items() if not k.startswith("GIT_")}
        self.git("init", "-q")
        self.write(".gitignore", ".env\ndata/\n")
        self.write("internal/config/config.go", '''
package config
// getenv("OLD")
var a = get("FIRST", "VALUE")
var b = getAlias("SECOND", "SIGNAL_STALE_ORDER_SEC", "180")
''')
        self.write("internal/config/extra.go", 'var c = getenv("EXTRA")')
        self.write("internal/config/config_test.go", 'getenv("TEST_ONLY")')
        self.write(".env.example", "FIRST=\n# SECOND=\nEXTRA=\n")
        for name in ("alpha", "beta"):
            self.write(f"cmd/{name}/main.go", "package main")
        self.write("Makefile", "build-all:\n\tgo build -o bin/ ./cmd/...\nverify: build-all\n")
        self.write(".github/workflows/ci.yml", "steps:\n  - run: make verify\n")
        self.write("README.md", "[map](docs/architecture.md#graph) [web](https://example.org)")
        self.write("docs/architecture.md", "[up](../README.md) [here](#graph)\n"
                   "`[example](missing)`\n```md\n[example](missing)\n```\n")
        self.git("add", ".")

    def write(self, name, content):
        path = self.root / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(content, encoding="utf-8")

    def git(self, *args):
        subprocess.run(["git", *args], cwd=self.root, env=self.env, check=True, capture_output=True)

    def check(self, *errors):
        checker = Path(__file__).with_name("check_repo_invariants.py")
        target = self.root / "scripts" / checker.name
        target.parent.mkdir(exist_ok=True)
        shutil.copyfile(checker, target)
        proc = subprocess.run([sys.executable, target], cwd=target.parent, env=self.env,
                              capture_output=True, text=True)
        output = proc.stdout + proc.stderr
        self.assertEqual(proc.returncode, int(bool(errors)), output)
        for expected in errors:
            self.assertIn(expected, output)
        return output

    def test_valid_without_optional_documents(self):
        self.check()

    def test_env_reads_and_new_alias(self):
        self.write("internal/config/new.go", '''
var val = os.LookupEnv("NEW_VALUE")
var fallback = getAlias("FIRST", "UNLISTED_ALIAS", "DEFAULT")
''')
        self.write(".env.example", "# FIRST mentioned\nSECOND=\n")
        self.check("FIRST", "EXTRA", "NEW_VALUE", "UNLISTED_ALIAS")

    def test_build_coverage_is_scoped_to_target(self):
        self.write("Makefile", "build-all:\n\tgo build ./cmd/alpha\n"
                   "other:\n\tgo build ./cmd/beta\nverify: build-all\n")
        self.check("Makefile", "beta")

    def test_ci_must_build(self):
        self.write(".github/workflows/ci.yml", "# make verify\n- run: go build ./cmd/alpha\n")
        self.check("ci.yml", "beta")

    def test_echo_is_not_a_build(self):
        self.write("Makefile", "build-all:\n\t@echo go build ./cmd/...\nverify: build-all\n")
        self.check("Makefile", "alpha", "beta")

    def test_verify_must_reach_build_all(self):
        self.write("Makefile", "build-all:\n\tgo build ./...\nverify:\n\tgo vet ./...\n")
        self.check("ci.yml")

    def test_local_links_and_images(self):
        self.write("docs/file name.md", "ok")
        self.write("AGENTS.md", '[ok](docs/file%20name.md "title")\n')
        self.check()
        self.write("AGENTS.md", "[oops](docs/missing.md#header)")
        self.write("docs/remote-mcp-and-nas.md", "![diagram](missing.svg)\n[ref]: broken.md")
        self.check("AGENTS.md", "missing.md", "missing.svg", "broken.md")

    def test_ignores_and_force_tracked_runtime_files(self):
        self.write(".gitignore", "# .env\n# data/\n")
        self.check(".gitignore", ".env", "data/")
        self.write(".gitignore", ".env\ndata/\n")
        self.write(".env", "dummy")
        self.write("data/state", "dummy")
        self.git("add", "-f", ".env", "data/state")
        self.check("tracked", ".env", "data/state")

    def test_negated_ignores_do_not_protect_runtime_files(self):
        self.write(".gitignore", ".env\ndata/\n!.env\n!data/\n")
        self.check(".gitignore", ".env", "data/")

    def test_secrets_are_redacted_and_untracked_files_ignored(self):
        fake = "t." + "a" * 81
        bearer = "Bearer " + "b" * 48
        self.write("local.txt", fake)
        self.write("notes.md", "Bearer $VARIABLE\nt.short")
        self.git("add", "notes.md")
        self.check()
        self.write("notes.md", "line\n" + fake + "\n" + bearer)
        output = self.check("notes.md:2", "notes.md:3")
        self.assertNotIn(fake, output)
        self.assertNotIn(bearer, output)


if __name__ == "__main__":
    unittest.main()
