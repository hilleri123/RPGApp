package core

import (
	"regexp"
	"slices"
	"strings"

	"golang.org/x/net/html"
)

// safeHTML — app/services/safe_html.py: текст снаружи (API мастера) → HTML по списку. Обычный текст
// бьётся на абзацы; разметка проходит только из списка, script и style выбрасываются целиком.
// Python 3.11.18 разбирает HTMLParser по HTML5: внутри script, style, iframe, xmp, noembed,
// noframes, plaintext — сырой текст, в textarea и title — текст со ссылками на знаки. Токенизатор
// Go устроен так же; noscript у Python обычный тег (без scripting), у Go — сырой текст.

var (
	safeAllowed = map[string]bool{"p": true, "br": true, "strong": true, "b": true, "em": true, "i": true,
		"u": true, "s": true, "ul": true, "ol": true, "li": true, "h1": true, "h2": true, "h3": true, "h4": true,
		"blockquote": true, "code": true, "pre": true, "hr": true, "a": true}
	safeVoid    = map[string]bool{"br": true, "hr": true}
	safeDropped = map[string]bool{"script": true, "style": true, "iframe": true, "object": true,
		"template": true, "noscript": true}
	safeRawText = map[string]bool{"script": true, "style": true, "iframe": true, "xmp": true, "noembed": true,
		"noframes": true, "plaintext": true}
	safeHref     = regexp.MustCompile(`(?i)^(https?://|/[^/]|/$|#)`)
	looksHTML    = regexp.MustCompile(`(?i)</?[a-z][a-z0-9]*(\s[^<>]*)?/?>`)
	blankLines   = regexp.MustCompile(`\n\s*\n`)
	pyEscapeText = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	pyEscapeAttr = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&#x27;")
)

func safeHTML(text string) string {
	if text == "" {
		return text
	}
	if !looksHTML.MatchString(text) {
		var b strings.Builder
		for _, block := range blankLines.Split(pyStrip(text), -1) {
			if block = pyStrip(block); block != "" {
				b.WriteString("<p>" + strings.ReplaceAll(pyEscapeText.Replace(block), "\n", "<br>") + "</p>")
			}
		}
		return b.String()
	}
	var out strings.Builder
	var open []string
	muted := 0
	start := func(tag string, attrs []html.Attribute) {
		if safeDropped[tag] {
			muted++
			return
		}
		if muted > 0 || !safeAllowed[tag] {
			return
		}
		out.WriteString("<" + tag)
		if tag == "a" {
			for _, a := range attrs {
				if a.Namespace == "" && a.Key == "href" && safeHref.MatchString(pyStrip(a.Val)) {
					out.WriteString(` href="` + pyEscapeAttr.Replace(pyStrip(a.Val)) + `"`)
				}
			}
		}
		out.WriteString(">")
		if !safeVoid[tag] {
			open = append(open, tag)
		}
	}
	end := func(tag string) {
		if safeDropped[tag] {
			muted = max(0, muted-1)
			return
		}
		if muted > 0 || !slices.Contains(open, tag) {
			return
		}
		for len(open) > 0 {
			last := open[len(open)-1]
			open = open[:len(open)-1]
			out.WriteString("</" + last + ">")
			if last == tag {
				break
			}
		}
	}
	z := html.NewTokenizer(strings.NewReader(text))
	rawText := false // текст внутри script, style, iframe, xmp…: ссылки на знаки не раскрываются
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			break
		}
		raw := string(z.Raw()) // до Token(): тот раскрывает ссылки прямо в буфере
		tok := z.Token()
		if tt != html.TextToken {
			rawText = false
		}
		switch tt {
		case html.StartTagToken:
			if tok.Data == "noscript" {
				z.NextIsNotRawText()
			}
			rawText = safeRawText[tok.Data]
			start(tok.Data, tok.Attr)
		case html.SelfClosingTagToken:
			if tok.Data == "noscript" {
				z.NextIsNotRawText()
			}
			start(tok.Data, tok.Attr)
			if !safeVoid[tok.Data] {
				end(tok.Data)
			}
		case html.EndTagToken:
			end(tok.Data)
		case html.TextToken:
			// Text() у Go меняет \r на \n, HTMLParser оставляет как есть: берём сырой кусок.
			text := raw
			if !rawText {
				text = html.UnescapeString(text)
			}
			if muted == 0 {
				out.WriteString(pyEscapeText.Replace(text))
			}
		}
	}
	for len(open) > 0 {
		out.WriteString("</" + open[len(open)-1] + ">")
		open = open[:len(open)-1]
	}
	return out.String()
}
