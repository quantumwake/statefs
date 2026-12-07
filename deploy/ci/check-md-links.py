#!/usr/bin/env python3
"""Check the relative links in every tracked Markdown file. Offline.

For each link in a *.md file that git tracks, this script checks that:

- a relative target (a file or a directory) exists in the checkout;
- a #anchor names a heading (GitHub's slug rules) or an <a name/id> in the
  target file, or in the same file when the link is only an anchor.

It ignores links with a scheme (https:, mailto:), fenced code blocks and
inline code. It never uses the network.

    deploy/ci/check-md-links.py            # from the repository root

Exit status 0 when every link resolves, 1 when one or more do not.
The CI workflow (.github/workflows/ci.yml) runs it.
"""
import os
import re
import subprocess
import sys
from urllib.parse import unquote

SKIP = re.compile(r"(^|/)(vendor|node_modules)/")
FENCE = re.compile(r"^\s*(```|~~~)")
INLINE_CODE = re.compile(r"`[^`]*`")
HEADING = re.compile(r"^#{1,6}\s+(.*?)\s*#*\s*$")
HTML_ANCHOR = re.compile(r"<a\s+(?:name|id)=\"([^\"]+)\"")
MD_LINK = re.compile(r"\[(?:[^\[\]]|\[[^\]]*\])*\]\(\s*<?([^)\s>]+)>?(?:\s+\"[^\"]*\")?\s*\)")
REF_LINK = re.compile(r"^\s*\[[^\]]+\]:\s*(\S+)")
HTML_LINK = re.compile(r"<(?:a|img)\s[^>]*?(?:href|src)=\"([^\"]+)\"")
SCHEME = re.compile(r"^[a-zA-Z][a-zA-Z0-9+.-]*:|^//")


def tracked_files():
    """Return every path git tracks, relative to the repository root."""
    out = subprocess.run(["git", "ls-files"], capture_output=True, text=True, check=True)
    return [p for p in out.stdout.split("\n") if p]


def directories(files):
    """Return every directory that holds a tracked file."""
    dirs = set()
    for path in files:
        parent = os.path.dirname(path)
        while parent:
            dirs.add(parent)
            parent = os.path.dirname(parent)
    return dirs


def code_free_lines(text):
    """Yield (line number, line) with fenced blocks and inline code blanked."""
    in_fence = False
    for number, line in enumerate(text.split("\n"), 1):
        if FENCE.match(line):
            in_fence = not in_fence
            continue
        if in_fence:
            continue
        yield number, INLINE_CODE.sub("", line)


def slug(heading):
    """GitHub's anchor for a heading: lower case, punctuation out, spaces to hyphens."""
    text = re.sub(r"<[^>]+>", "", heading)
    text = re.sub(r"\[([^\]]*)\]\([^)]*\)", r"\1", text)
    text = text.replace("`", "").strip().lower()
    text = re.sub(r"[^\w\- ]", "", text)
    return text.replace(" ", "-")


_anchor_cache = {}


def anchors(path):
    """Return the anchors a Markdown file defines (with -1, -2 for repeats)."""
    if path in _anchor_cache:
        return _anchor_cache[path]
    seen, found = {}, set()
    with open(path, encoding="utf-8") as f:
        text = f.read()
    for _, line in code_free_lines(text):
        found.update(HTML_ANCHOR.findall(line))
        match = HEADING.match(line)
        if not match:
            continue
        base = slug(match.group(1))
        count = seen.get(base, 0)
        seen[base] = count + 1
        found.add(base if count == 0 else f"{base}-{count}")
    _anchor_cache[path] = found
    return found


def targets(line):
    """Return every link target on one line."""
    found = MD_LINK.findall(line) + HTML_LINK.findall(line)
    ref = REF_LINK.match(line)
    if ref:
        found.append(ref.group(1))
    return found


def check(md, files, dirs):
    """Return a list of 'file:line target (reason)' problems for one file."""
    problems = []
    with open(md, encoding="utf-8") as f:
        text = f.read()
    for number, line in code_free_lines(text):
        for target in targets(line):
            if SCHEME.match(target):
                continue
            path, _, anchor = target.partition("#")
            resolved = md
            if path:
                path = unquote(path)
                base = "" if path.startswith("/") else os.path.dirname(md)
                resolved = os.path.normpath(os.path.join(base, path.lstrip("/")))
                if resolved not in files and resolved not in dirs and resolved != ".":
                    problems.append(f"{md}:{number}  {target}  (no such file or directory)")
                    continue
            if not anchor or not resolved.endswith(".md") or resolved not in files:
                continue
            if anchor.lower() not in anchors(resolved):
                problems.append(f"{md}:{number}  {target}  (no such anchor)")
    return problems


def main():
    files = set(tracked_files())
    dirs = directories(files)
    markdown = sorted(p for p in files if p.endswith(".md") and not SKIP.search(p))
    problems = []
    for md in markdown:
        problems.extend(check(md, files, dirs))
    print(f"{len(markdown)} Markdown files checked, {len(problems)} broken links")
    for problem in problems:
        print("  " + problem)
    return 1 if problems else 0


if __name__ == "__main__":
    sys.exit(main())
