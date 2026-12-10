import json
import os
import subprocess
import sys
import tempfile
import unittest

from next_version import latest_stable, next_tag, published_stable

SCRIPT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "next_version.py")


FENCED_EXAMPLE = """docs: document breaking changes (#12)

For example:

```
feat!: remove a flag

BREAKING CHANGE: use --args instead
```
"""

SQUASHED_REVERT = """feat: add a flag (#13)

* feat: add a flag

BREAKING CHANGE: drop --args

* fix: restore --args"""


class NextVersionTest(unittest.TestCase):
    def test_largest_bump_from_squash_commits(self):
        cases = [
            (["fix: correct output", "perf(cli): reduce startup time"], "v1.9.4"),
            (["feat(rpc): add an action", "fix: correct output"], "v1.10.0"),
            (["feat: add an action", "refactor(cli)!: remove a flag"], "v2.0.0"),
            (["Fix: correct output"], "v1.9.4"),
            (["FEAT(rpc): add an action"], "v1.10.0"),
            (["docs: add example\n\nfeat: an example commit", "ci: run checks"], None),
            ([], None),
        ]
        for messages, expected in cases:
            with self.subTest(messages=messages):
                self.assertEqual(next_tag("v1.9.3", messages), expected)

    def test_only_the_subject_marks_a_breaking_change(self):
        self.assertIsNone(next_tag("v1.9.3", [FENCED_EXAMPLE]))
        self.assertEqual(next_tag("v1.9.3", [SQUASHED_REVERT]), "v1.10.0")
        self.assertEqual(next_tag("v1.9.3", ["fix: x\n\n* feat!: inner commit"]), "v1.9.4")

    def test_reverted_change_does_not_count(self):
        messages = ['Revert "feat(rpc)!: remove a flag (#20)" (#21)', "feat(rpc)!: remove a flag (#20)", "fix: x (#19)"]
        self.assertEqual(next_tag("v1.9.3", messages), "v1.9.4")

    def test_breaking_change_before_one(self):
        self.assertEqual(next_tag("v0.9.3", ["feat!: replace API"]), "v0.10.0")

    def test_beta_is_not_a_stable_baseline(self):
        with self.assertRaises(ValueError):
            next_tag("v1.9.3-beta.2", ["fix: correct output"])


def release(tag, draft=False, prerelease=False):
    return {"tag_name": tag, "draft": draft, "prerelease": prerelease}


class LatestStableTest(unittest.TestCase):
    def test_highest_published_stable_release_on_main(self):
        releases = [
            release("v1.2.0"),  # Marked as Latest after v1.10.0 was published.
            release("v1.10.0"),
            release("v1.11.0", draft=True),
            release("v2.0.0-beta.1", prerelease=True),
            release("v1.10.1"),  # A backport outside main.
            release("latest"),
        ]
        tags = published_stable(releases)
        self.assertEqual(tags, ["v1.2.0", "v1.10.0", "v1.10.1"])
        self.assertEqual(latest_stable(tags, lambda tag: tag != "v1.10.1"), "v1.10.0")

    def test_no_stable_release(self):
        self.assertIsNone(latest_stable([], lambda tag: True))


class ScriptTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.repo = directory.name
        self.git("init", "-q", "-b", "main")

    def git(self, *args):
        subprocess.run(
            ["git", "-c", "user.name=test", "-c", "user.email=test@example.com", *args],
            cwd=self.repo, check=True, capture_output=True,
        )

    def commit(self, message, tag=None):
        self.git("commit", "-q", "--allow-empty", "-m", message)
        self.git("update-ref", "refs/remotes/origin/main", "HEAD")
        if tag:
            self.git("tag", tag)

    def run_script(self, *tags):
        return subprocess.run(
            [sys.executable, "-I", SCRIPT], cwd=self.repo, capture_output=True, encoding="utf-8",
            input=json.dumps([release(tag) for tag in tags]),
        )

    def test_prints_the_previous_and_next_tags(self):
        self.commit("feat: start (#1)", "v1.2.0")
        self.commit("feat: more (#2)", "v1.10.0")
        self.commit("docs: example (#3)\n\n```\nBREAKING CHANGE: x\n```")
        self.assertEqual(self.run_script("v1.2.0", "v1.10.0").stdout, "v1.10.0 \n")
        self.commit("Fix: bug (#4)")
        self.assertEqual(self.run_script("v1.2.0", "v1.10.0").stdout, "v1.10.0 v1.10.1\n")

    def test_stale_commit(self):
        self.commit("feat: start (#1)")
        self.commit("feat: more (#2)", "v1.0.0")
        self.git("checkout", "-q", "HEAD~1")
        result = self.run_script("v1.0.0")
        self.assertEqual(result.returncode, 1)
        self.assertIn("v1.0.0 is newer than this commit", result.stderr)

    def test_no_release_on_main(self):
        self.commit("feat: start (#1)", "v0.1.0")
        self.git("checkout", "-q", "--orphan", "rewritten")
        self.commit("fix: rewritten history (#2)")
        result = self.run_script("v0.1.0")
        self.assertEqual(result.returncode, 1)
        self.assertIn("no published stable release is on main (releases outside main: v0.1.0)", result.stderr)

    def test_git_errors_are_reported(self):
        self.commit("feat: start (#1)")
        result = self.run_script("v0.1.0")  # The release's tag is not fetched.
        self.assertEqual(result.returncode, 1)
        self.assertIn("Cannot check whether v0.1.0 is in origin/main", result.stderr)

    def test_calculated_tag_published_outside_main(self):
        self.commit("feat: start (#1)", "v1.0.0")
        self.commit("fix: on a branch (#2)", "v1.0.1")
        self.git("reset", "-q", "--hard", "v1.0.0")
        self.commit("fix: on main (#3)")
        result = self.run_script("v1.0.0", "v1.0.1")
        self.assertEqual(result.returncode, 1)
        self.assertIn("v1.0.1 is already published outside main", result.stderr)


if __name__ == "__main__":
    unittest.main()
