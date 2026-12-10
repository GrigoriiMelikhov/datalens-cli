"""Print the latest stable tag on main and the next stable tag for HEAD.

Reads the repository's releases as a JSON array on stdin. Prints only the
latest tag if no commit since it warrants a release.
"""

import json
import re
import subprocess
import sys


NUMBER = r"(0|[1-9][0-9]*)"
STABLE = re.compile(rf"v{NUMBER}\.{NUMBER}\.{NUMBER}")
HEADER = re.compile(r"(?P<type>[a-z]+)(?:\([^()\n]+\))?(?P<breaking>!)?: \S", re.IGNORECASE)
# GitHub titles a revert PR 'Revert "<reverted subject>"', and squashing appends " (#N)".
REVERT = re.compile(r'Revert "(?P<subject>.+)"(?: \(#[0-9]+\))?')


def parse(tag):
    match = STABLE.fullmatch(tag)
    if not match:
        raise ValueError(f"Expected a stable vX.Y.Z release tag, got {tag!r}")
    return tuple(map(int, match.groups()))


def next_tag(previous, messages):
    # Only the squash subject (the PR title) counts: the squash body lists the
    # PR's intermediate commits, which may have been reverted or reworded.
    major, minor, patch = parse(previous)
    subjects = [message.partition("\n")[0] for message in messages]
    reverts = [REVERT.fullmatch(subject) for subject in subjects]
    reverted = {revert["subject"] for revert in reverts if revert}
    bump_minor = False
    bump_patch = False
    for subject in subjects:
        header = HEADER.match(subject)
        if not header or subject in reverted:
            continue
        kind = header["type"].lower()
        if header["breaking"]:
            return f"v{major + 1}.0.0" if major else f"v0.{minor + 1}.0"
        if kind == "feat":
            bump_minor = True
        elif kind in ("fix", "perf"):
            bump_patch = True
    if bump_minor:
        return f"v{major}.{minor + 1}.0"
    if bump_patch:
        return f"v{major}.{minor}.{patch + 1}"
    return None


def published_stable(releases):
    return [
        release["tag_name"] for release in releases
        if not release["draft"] and not release["prerelease"] and STABLE.fullmatch(release["tag_name"])
    ]


def latest_stable(tags, on_main):
    """Return the highest of the stable tags that are on main, or None."""
    return max(filter(on_main, tags), key=parse, default=None)


def is_ancestor(ancestor, descendant):
    result = subprocess.run(
        ["git", "merge-base", "--is-ancestor", ancestor, descendant], stderr=subprocess.PIPE, encoding="utf-8",
    )
    if result.returncode > 1:
        sys.exit(f"Cannot check whether {ancestor} is in {descendant}: {result.stderr.strip()}")
    return result.returncode == 0


def main():
    published = published_stable(json.load(sys.stdin))
    previous = latest_stable(published, lambda tag: is_ancestor(tag, "origin/main"))
    if not previous:
        outside = ", ".join(published) or "none"
        sys.exit(
            "Cannot calculate a version: no published stable release is on main "
            f"(releases outside main: {outside}). Enter the version explicitly."
        )
    # A rerun can target a main commit older than the current published release.
    if not is_ancestor(previous, "HEAD"):
        sys.exit(f"Cannot calculate a version: {previous} is newer than this commit. Run the workflow from the current main.")
    messages = subprocess.check_output(
        ["git", "log", "--first-parent", "-z", "--format=%B", f"{previous}..HEAD"],
        encoding="utf-8", errors="replace",
    )
    tag = next_tag(previous, messages.split("\0"))
    if tag in published:
        sys.exit(f"Cannot calculate a version: {tag} is already published outside main. Enter the version explicitly.")
    print(previous, tag or "")


if __name__ == "__main__":
    main()
