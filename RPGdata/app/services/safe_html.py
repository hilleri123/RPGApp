"""Текст от внешнего API → HTML, который не стыдно показать.

Описания и заметки страница вставляет как HTML, поэтому разметка снаружи проходит
только по списку: абзацы, списки, выделение, ссылки. Остальное становится текстом
или выбрасывается (script, style).
"""

from __future__ import annotations

import re
from html import escape
from html.parser import HTMLParser

ALLOWED = {
    "p", "br", "strong", "b", "em", "i", "u", "s", "ul", "ol", "li", "h1", "h2", "h3", "h4",
    "blockquote", "code", "pre", "hr", "a",
}
VOID = {"br", "hr"}
DROPPED = {"script", "style", "iframe", "object", "template", "noscript"}
_HREF = re.compile(r"^(https?://|/(?!/)|#)", re.IGNORECASE)
_LOOKS_HTML = re.compile(r"</?[a-z][a-z0-9]*(\s[^<>]*)?/?>", re.IGNORECASE)


class _Cleaner(HTMLParser):
    def __init__(self) -> None:
        super().__init__(convert_charrefs=True)
        self.out: list[str] = []
        self.open: list[str] = []
        self.muted = 0

    def handle_starttag(self, tag: str, attrs: list[tuple[str, str | None]]) -> None:
        if tag in DROPPED:
            self.muted += 1
            return
        if self.muted or tag not in ALLOWED:
            return
        kept = []
        for name, value in attrs:
            value = value or ""
            if tag == "a" and name == "href" and _HREF.match(value.strip()):
                kept.append(("href", value.strip()))
        self.out.append("<" + tag + "".join(f' {n}="{escape(v, quote=True)}"' for n, v in kept) + ">")
        if tag not in VOID:
            self.open.append(tag)

    def handle_startendtag(self, tag: str, attrs: list[tuple[str, str | None]]) -> None:
        self.handle_starttag(tag, attrs)
        if tag not in VOID:
            self.handle_endtag(tag)

    def handle_endtag(self, tag: str) -> None:
        if tag in DROPPED:
            self.muted = max(0, self.muted - 1)
            return
        if self.muted or tag not in self.open:
            return
        while self.open:
            last = self.open.pop()
            self.out.append(f"</{last}>")
            if last == tag:
                break

    def handle_data(self, data: str) -> None:
        if not self.muted:
            self.out.append(escape(data, quote=False))


def safe_html(text: str | None) -> str | None:
    """Обычный текст разбивается на абзацы, HTML чистится по списку."""
    if not text:
        return text
    if not _LOOKS_HTML.search(text):
        blocks = [b.strip() for b in re.split(r"\n\s*\n", text.strip()) if b.strip()]
        return "".join("<p>" + escape(b, quote=False).replace("\n", "<br>") + "</p>" for b in blocks)
    cleaner = _Cleaner()
    cleaner.feed(text)
    cleaner.close()
    while cleaner.open:
        cleaner.out.append(f"</{cleaner.open.pop()}>")
    return "".join(cleaner.out)
