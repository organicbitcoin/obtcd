"""Check public handbook Markdown links offline using only the standard library.

Check local inline links in the root guides, docs and review cards. Check
fragments for ATX headings and explicit HTML anchors. Never request remote URLs.
"""

import re
import sys
from pathlib import Path
from urllib.parse import unquote, urlsplit

ROOT = Path(__file__).resolve().parents[1]
LINK = re.compile(r"\]\((?:<([^>]+)>|([^\s)]+))(?:\s+\"[^\"]*\")?\)")
ANCHOR = re.compile(r"""<(?:a|h[1-6])\b[^>]*?\b(?:name|id)=["']([^"']+)["']""", re.I)


def prose(path):
    fence = None
    for number, line in enumerate(path.read_text(encoding="utf-8").splitlines(), 1):
        block = re.match(r"^ {0,3}(`{3,}|~{3,})", line)
        if fence:
            if line.strip().startswith(fence) and not line.strip().strip(fence[0]):
                fence = None
        elif block:
            fence = block[1]
        else:
            yield number, line


def anchors(path):
    found = set()
    for _, line in prose(path):
        found.update(ANCHOR.findall(line))
        match = re.match(r"^#{1,6}\s+(.+)$", line)
        if not match:
            continue
        heading = re.sub(r"\[([^]]+)\]\([^)]+\)", r"\1", match[1])
        slug = re.sub(r"[^\w -]", "", heading.strip().lower()).replace(" ", "-")
        candidate = slug
        suffix = 0
        while candidate in found:
            suffix += 1
            candidate = f"{slug}-{suffix}"
        found.add(candidate)
    return found


def check(root):
    root = root.resolve()
    pages = list(root.glob("*.md"))
    for directory in ("docs", "review-cards"):
        pages.extend((root / directory).rglob("*.md"))
    fragments = {}
    count = 0
    errors = []
    for page in sorted(pages):
        for number, line in prose(page):
            for link in LINK.finditer(line):
                raw = link[1] or link[2]
                url = urlsplit(raw)
                if url.scheme or url.netloc:
                    continue
                count += 1
                path = unquote(url.path)
                target = (page.parent / path).resolve() if path else page
                location = f"{page.relative_to(root)}:{number}"
                if not target.is_relative_to(root) or not target.exists():
                    errors.append(f"{location}: missing local target {raw}")
                elif url.fragment and target.suffix == ".md":
                    if target not in fragments:
                        fragments[target] = anchors(target)
                    if unquote(url.fragment) not in fragments[target]:
                        errors.append(f"{location}: missing anchor {raw}")
    return len(pages), count, errors


if __name__ == "__main__":
    pages, links, errors = check(ROOT)
    for error in errors:
        print(error, file=sys.stderr)
    print(f"Checked {links} local links in {pages} pages, {len(errors)} errors")
    sys.exit(1 if errors else 0)
