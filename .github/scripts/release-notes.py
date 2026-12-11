"""Print a version's CHANGELOG section as GitHub release notes.

usage: release-notes.py <tag> [<previous tag>]

The CHANGELOG wraps its lines; GitHub shows every line break in
release notes, so wrapped lines are joined back into one per
paragraph or list item. Code blocks are left as they are.
"""
import os
import re
import sys

tag = sys.argv[1]
prev = sys.argv[2] if len(sys.argv) > 2 else ""
version = tag.lstrip("v")

section, on = [], False
for line in open("CHANGELOG.md", encoding="utf-8").read().split("\n"):
    if line.startswith("## [" + version + "]"):
        on = True
        continue
    if on and (line.startswith("## [") or re.match(r"^\[[^\]]+\]: ", line)):
        break
    if on:
        section.append(line)
if not on:
    sys.exit("no CHANGELOG section for " + version)

out, fence = [], False
for line in section:
    if line.strip().startswith("```"):
        fence = not fence
        out.append(line)
        continue
    starts_block = not line.strip() or re.match(r"^\s*([-*+]|\d+\.|#|\||>)", line)
    if not fence and not starts_block and out and out[-1].strip() and not out[-1].startswith(("#", "```")):
        out[-1] += " " + line.strip()
    else:
        out.append(line)

notes = "\n".join(out).strip() + "\n"
repo = os.environ["GITHUB_REPOSITORY"]
# A relative link in the CHANGELOG (docs/GUIDE.md) means a file in the
# repository; on a release page it has to say which version's.
notes = re.sub(
    r"\]\((?!https?:|#|mailto:)([^)]+)\)",
    lambda m: f"](https://github.com/{repo}/blob/{tag}/{m.group(1)})",
    notes,
)
if prev:
    notes += f"\n**Full Changelog**: https://github.com/{repo}/compare/{prev}...{tag}\n"
sys.stdout.write(notes)
