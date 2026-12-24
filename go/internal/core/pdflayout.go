package core

import (
	_ "embed"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"github.com/go-pdf/fpdf"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// Вёрстка PDF без браузера: строки текста, рамки, заливки и таблицы поверх fpdf. Свою
// вёрстку держим сами, а не отдаём автоматическому разрыву страниц fpdf: так рамки и
// заливки блоков продолжаются на следующей странице, как у WeasyPrint.

//go:embed fonts/DejaVuSans.ttf
var fontRegular []byte

//go:embed fonts/DejaVuSans-Bold.ttf
var fontBold []byte

//go:embed fonts/DejaVuSans-Oblique.ttf
var fontItalic []byte

const (
	pxMM = 25.4 / 96 // CSS px
	ptMM = 25.4 / 72 // пункт
)

type rgb struct{ r, g, b int }

func hexRGB(s string) rgb {
	s = strings.TrimPrefix(s, "#")
	if len(s) == 3 {
		s = string([]byte{s[0], s[0], s[1], s[1], s[2], s[2]})
	}
	n, _ := strconv.ParseUint(s, 16, 32)
	return rgb{int(n >> 16 & 0xff), int(n >> 8 & 0xff), int(n & 0xff)}
}

var textColor = hexRGB("#333")

// run — кусок строки одного вида.
type run struct {
	text   string
	bold   bool
	italic bool
	size   float64 // пт; 0 — размер абзаца
	color  *rgb
	chip   *rgb // фон метки тега
	br     bool // принудительный перенос
}

// frame — открытый блок: отступы внутри, заливка, полоса слева, рамка.
type frame struct {
	padL, padR, padT, padB float64
	fill                   *rgb
	bar                    *rgb
	barW                   float64
	border                 *rgb
	borderW                float64
	x0, x1                 float64 // края блока на странице
}

type layout struct {
	f          *fpdf.Fpdf
	top        float64
	bottom     float64
	left       float64
	right      float64
	y          float64
	frames     []*frame
	pending    float64 // отступ, который ещё не лёг: соседние отступы схлопываются
	measure    bool
	pageBroken bool // в прогоне на замер случился бы разрыв
}

func newLayout() *layout {
	f := fpdf.New("P", "mm", "A4", "")
	f.AddUTF8FontFromBytes("dejavu", "", fontRegular)
	f.AddUTF8FontFromBytes("dejavu", "B", fontBold)
	f.AddUTF8FontFromBytes("dejavu", "I", fontItalic)
	f.SetMargins(20, 20, 20)
	f.SetAutoPageBreak(false, 20)
	f.AliasNbPages("{nb}")
	f.SetFooterFunc(func() {
		f.SetFont("dejavu", "", 10)
		f.SetTextColor(textColor.r, textColor.g, textColor.b)
		text := fmt.Sprintf("Страница %d из {nb}", f.PageNo())
		w := f.GetStringWidth(fmt.Sprintf("Страница %d из %d", f.PageNo(), f.PageNo()))
		f.Text((210-w)/2, 297-12, text)
	})
	l := &layout{f: f, top: 20, bottom: 297 - 20, left: 20, right: 210 - 20}
	l.newPage()
	return l
}

func (l *layout) newPage() {
	if l.measure {
		l.pageBroken = true // на замере страница не рвётся: нужна вся высота блока
		return
	}
	l.f.AddPage()
	l.y = l.top
	l.pending = 0
}

// content — где сейчас лежит текст: между отступами всех открытых блоков.
func (l *layout) content() (float64, float64) {
	if len(l.frames) == 0 {
		return l.left, l.right
	}
	fr := l.frames[len(l.frames)-1]
	return fr.x0 + fr.barW + fr.borderW + fr.padL, fr.x1 - fr.borderW - fr.padR
}

func (l *layout) font(bold, italic bool, size float64) {
	style := ""
	if bold {
		style = "B"
	} else if italic {
		style = "I"
	}
	l.f.SetFont("dejavu", style, size)
}

// decorate — заливки, полосы и боковые рамки открытых блоков на полосе высоты h.
func (l *layout) decorate(y, h float64) {
	if l.measure || h <= 0 {
		return
	}
	for _, fr := range l.frames {
		if fr.fill != nil {
			l.f.SetFillColor(fr.fill.r, fr.fill.g, fr.fill.b)
			l.f.Rect(fr.x0, y, fr.x1-fr.x0, h, "F")
		}
		if fr.bar != nil {
			l.f.SetFillColor(fr.bar.r, fr.bar.g, fr.bar.b)
			l.f.Rect(fr.x0, y, fr.barW, h, "F")
		}
		if fr.border != nil {
			l.f.SetFillColor(fr.border.r, fr.border.g, fr.border.b)
			l.f.Rect(fr.x0, y, fr.borderW, h, "F")
			l.f.Rect(fr.x1-fr.borderW, y, fr.borderW, h, "F")
		}
	}
}

func (l *layout) flushGap() {
	if l.pending <= 0 {
		return
	}
	h := l.pending
	l.pending = 0
	if l.y <= l.top+0.01 {
		return // в начале страницы отступ не нужен
	}
	if l.y+h > l.bottom {
		l.newPage()
		return
	}
	l.decorate(l.y, h)
	l.y += h
}

// slice — полоса высоты h: не влезает — новая страница, потом рамки и сам рисунок.
func (l *layout) slice(h float64, draw func(x0, x1, y float64)) {
	l.flushGap()
	if l.y+h > l.bottom && l.y > l.top+0.01 {
		l.newPage()
	}
	l.decorate(l.y, h)
	if draw != nil && !l.measure {
		x0, x1 := l.content()
		draw(x0, x1, l.y)
	}
	l.y += h
}

func (l *layout) gap(h float64) {
	if h > l.pending {
		l.pending = h
	}
}

func (l *layout) open(fr frame, marginTop float64) {
	l.gap(marginTop)
	l.flushGap()
	x0, x1 := l.content()
	fr.x0, fr.x1 = x0, x1
	if fr.border != nil {
		b := fr.border
		w := fr.borderW
		l.slice(w, func(_, _, y float64) {
			l.f.SetFillColor(b.r, b.g, b.b)
			l.f.Rect(x0, y, x1-x0, w, "F")
		})
	}
	l.frames = append(l.frames, &fr)
	if fr.padT > 0 {
		l.slice(fr.padT, nil)
	}
}

func (l *layout) close(marginBottom float64) {
	fr := l.frames[len(l.frames)-1]
	l.pending = 0 // отступ последнего ребёнка внутри блока с отступом не схлопывается — проще его съесть
	if fr.padB > 0 {
		l.slice(fr.padB, nil)
	}
	l.frames = l.frames[:len(l.frames)-1]
	if fr.border != nil {
		x0, x1, w, b := fr.x0, fr.x1, fr.borderW, fr.border
		l.slice(w, func(_, _, y float64) {
			l.f.SetFillColor(b.r, b.g, b.b)
			l.f.Rect(x0, y, x1-x0, w, "F")
		})
	}
	l.gap(marginBottom)
}

// keep — блок без разрыва внутри (page-break-inside: avoid): не влезает в остаток, но
// влезает в страницу — начинается с новой.
func (l *layout) keep(body func()) {
	if l.measure {
		body()
		return
	}
	y, pending, frames := l.y, l.pending, len(l.frames)
	l.measure, l.pageBroken = true, false
	body()
	height, broken := l.y-y, l.pageBroken
	l.measure, l.y, l.pending, l.frames = false, y, pending, l.frames[:frames]
	if (broken || y+height > l.bottom) && height < l.bottom-l.top && y > l.top+0.01 {
		l.newPage()
	}
	body()
}

// rule — горизонтальная черта под заголовком.
func (l *layout) rule(color rgb, w, padTop float64) {
	l.slice(padTop+w, func(x0, x1, y float64) {
		l.f.SetFillColor(color.r, color.g, color.b)
		l.f.Rect(x0, y+padTop, x1-x0, w, "F")
	})
}

type placed struct {
	run
	x, w float64
}

type textLine struct {
	items  []placed
	width  float64
	height float64
	size   float64
}

// bmpOnly — без символов вне основной плоскости: в DejaVu их нет, fpdf их не пишет.
func bmpOnly(s string) string {
	return strings.Map(func(r rune) rune {
		if r > 0xFFFF {
			return -1
		}
		return r
	}, s)
}

type word struct {
	run
	space bool // перед словом пробел
}

func splitWords(runs []run) []word {
	out := []word{}
	space := false
	for _, r := range runs {
		if r.br {
			out = append(out, word{run: r})
			space = false
			continue
		}
		if r.chip != nil {
			out = append(out, word{run: r, space: space})
			space = true
			continue
		}
		text := bmpOnly(r.text)
		cur := strings.Builder{}
		flush := func() {
			if cur.Len() > 0 {
				w := r
				w.text = cur.String()
				out = append(out, word{run: w, space: space})
				cur.Reset()
				space = false
			}
		}
		for _, ch := range text {
			if unicode.IsSpace(ch) {
				flush()
				space = true
				continue
			}
			cur.WriteRune(ch)
		}
		flush()
	}
	return out
}

const chipPad = 5 * pxMM

// wrap — строки шириной не больше width.
func (l *layout) wrap(runs []run, width, size, leading float64) []textLine {
	lines := []textLine{}
	cur := textLine{}
	x := 0.0
	finish := func() {
		if cur.size == 0 {
			cur.size = size
		}
		cur.width = x
		cur.height = cur.size * leading * ptMM
		lines = append(lines, cur)
		cur, x = textLine{}, 0
	}
	measure := func(w word) float64 {
		s := w.size
		if s == 0 {
			s = size
		}
		l.font(w.bold, w.italic, s)
		width := l.f.GetStringWidth(w.text)
		if w.chip != nil {
			width += 2 * chipPad
		}
		return width
	}
	spaceW := func(w word) float64 {
		s := w.size
		if s == 0 {
			s = size
		}
		l.font(w.bold, w.italic, s)
		return l.f.GetStringWidth(" ")
	}
	for _, w := range splitWords(runs) {
		if w.br {
			finish()
			continue
		}
		ww := measure(w)
		sp := 0.0
		if w.space && len(cur.items) > 0 {
			sp = spaceW(w)
		}
		if len(cur.items) > 0 && x+sp+ww > width {
			finish()
			sp = 0
		}
		// Слово длиннее строки режется по буквам.
		for ww > width && w.chip == nil && len([]rune(w.text)) > 1 {
			rs := []rune(w.text)
			n := len(rs) - 1
			for n > 1 {
				part := w
				part.text = string(rs[:n])
				if measure(word{run: part.run}) <= width-x {
					break
				}
				n--
			}
			head := w
			head.text = string(rs[:n])
			hw := measure(word{run: head.run})
			l.add(&cur, head.run, x, hw, size)
			x += hw
			finish()
			w.text = string(rs[n:])
			ww = measure(w)
		}
		x += sp
		l.add(&cur, w.run, x, ww, size)
		x += ww
	}
	if len(cur.items) > 0 || len(lines) == 0 {
		finish()
	}
	return lines
}

func (l *layout) add(line *textLine, r run, x, w, size float64) {
	s := r.size
	if s == 0 {
		s = size
	}
	if s > line.size {
		line.size = s
	}
	line.items = append(line.items, placed{run: r, x: x, w: w})
}

func (l *layout) drawLine(line textLine, x0, y, size float64) {
	for _, it := range line.items {
		s := it.size
		if s == 0 {
			s = size
		}
		baseline := y + (line.height-s*ptMM)/2 + s*ptMM*0.8
		if it.chip != nil {
			l.f.SetFillColor(it.chip.r, it.chip.g, it.chip.b)
			h := s * ptMM * 1.3
			l.f.RoundedRect(x0+it.x, baseline-s*ptMM*1.0, it.w, h, 0.8, "1234", "F")
		}
		c := textColor
		if it.color != nil {
			c = *it.color
		}
		l.f.SetTextColor(c.r, c.g, c.b)
		l.font(it.bold, it.italic, s)
		x := x0 + it.x
		if it.chip != nil {
			x += chipPad
		}
		l.f.Text(x, baseline, it.text)
	}
}

// para — абзац: строки с переносом, по левому краю или по центру.
func (l *layout) para(runs []run, size float64, center bool) {
	if len(runs) == 0 {
		return
	}
	x0, x1 := l.content()
	for _, line := range l.wrap(runs, x1-x0, size, 1.6) {
		line := line
		l.slice(line.height, func(x0, x1, y float64) {
			off := 0.0
			if center {
				off = (x1 - x0 - line.width) / 2
			}
			l.drawLine(line, x0+off, y, size)
		})
	}
}

// ─── HTML: тексты мастера и блоки правил ───

type cellHTML struct {
	runs []run
	head bool
	span int // colspan; 0 — одна колонка
}

func (c cellHTML) cols() int { return max(c.span, 1) }

// htmlBlocks — фрагмент HTML абзацами и таблицами, как его показал бы браузер.
// prefix — начало первого абзаца (подпись «Мастеру:»).
func (l *layout) htmlBlocks(src string, size float64, keepNewlines bool, prefix ...run) {
	if keepNewlines {
		src = strings.ReplaceAll(src, "\n", "<br>")
	}
	ctx := &html.Node{Type: html.ElementNode, Data: "div", DataAtom: atom.Div}
	nodes, err := html.ParseFragment(strings.NewReader(src), ctx)
	if err != nil {
		l.para([]run{{text: src}}, size, false)
		return
	}
	inline := append([]run{}, prefix...)
	flush := func() {
		if hasText(inline) {
			l.para(inline, size, false)
		}
		inline = nil
	}
	var walk func(n *html.Node, st run)
	walk = func(n *html.Node, st run) {
		switch n.Type {
		case html.TextNode:
			r := st
			r.text = n.Data
			inline = append(inline, r)
			return
		case html.ElementNode:
		default:
			return
		}
		switch n.DataAtom {
		case atom.Script, atom.Style, atom.Head, atom.Title, atom.Img:
			return
		case atom.Br:
			inline = append(inline, run{br: true})
			return
		case atom.Table:
			flush()
			l.table(tableCells(n), size*10/11)
			return
		case atom.Strong, atom.B, atom.Th:
			st.bold = true
		case atom.Em, atom.I:
			st.italic = true
		}
		block := isBlock(n.DataAtom)
		if block {
			flush()
			if n.DataAtom == atom.P {
				l.gap(size * ptMM)
			}
			if n.DataAtom == atom.Li {
				inline = append(inline, run{text: "• "})
			}
			if heading(n.DataAtom) {
				st.bold = true
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c, st)
		}
		if block {
			flush()
			if n.DataAtom == atom.P {
				l.gap(size * ptMM)
			}
		}
	}
	for _, n := range nodes {
		walk(n, run{})
	}
	flush()
}

// htmlInline — фрагмент HTML одной строкой с переносами: для ячейки таблицы.
func htmlInline(src string) []run {
	ctx := &html.Node{Type: html.ElementNode, Data: "div", DataAtom: atom.Div}
	nodes, err := html.ParseFragment(strings.NewReader(src), ctx)
	if err != nil {
		return []run{{text: src}}
	}
	root := &html.Node{Type: html.ElementNode, Data: "div", DataAtom: atom.Div}
	for _, n := range nodes {
		root.AppendChild(n)
	}
	return inlineRuns(root, run{})
}

func hasText(runs []run) bool {
	for _, r := range runs {
		if strings.TrimSpace(r.text) != "" || r.chip != nil {
			return true
		}
	}
	return false
}

func heading(a atom.Atom) bool {
	switch a {
	case atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6:
		return true
	}
	return false
}

func isBlock(a atom.Atom) bool {
	switch a {
	case atom.P, atom.Div, atom.Li, atom.Ul, atom.Ol, atom.Tr, atom.Blockquote, atom.Pre, atom.Section,
		atom.Article, atom.Header, atom.Footer, atom.Hr, atom.Dl, atom.Dt, atom.Dd:
		return true
	}
	return heading(a)
}

// tableCells — строки таблицы: ячейки с текстом, th — жирным.
func tableCells(t *html.Node) [][]cellHTML {
	rows := [][]cellHTML{}
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.DataAtom == atom.Tr {
			row := []cellHTML{}
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				if c.Type == html.ElementNode && (c.DataAtom == atom.Td || c.DataAtom == atom.Th) {
					cell := cellHTML{runs: inlineRuns(c, run{bold: c.DataAtom == atom.Th}), head: c.DataAtom == atom.Th}
					for _, a := range c.Attr {
						if a.Key == "colspan" {
							n, _ := strconv.Atoi(strings.TrimSpace(a.Val))
							cell.span = min(max(n, 1), 50)
						}
					}
					row = append(row, cell)
				}
			}
			rows = append(rows, row)
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(t)
	return rows
}

func inlineRuns(n *html.Node, st run) []run {
	out := []run{}
	var walk func(n *html.Node, st run)
	walk = func(n *html.Node, st run) {
		switch n.Type {
		case html.TextNode:
			r := st
			r.text = n.Data
			out = append(out, r)
			return
		case html.ElementNode:
		default:
			return
		}
		switch n.DataAtom {
		case atom.Br:
			out = append(out, run{br: true})
			return
		case atom.Strong, atom.B:
			st.bold = true
		case atom.Em, atom.I:
			st.italic = true
		case atom.Script, atom.Style:
			return
		}
		if isBlock(n.DataAtom) && len(out) > 0 {
			out = append(out, run{br: true})
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c, st)
		}
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		walk(c, st)
	}
	return out
}

var (
	cellBorder = hexRGB("#ddd")
	headFill   = hexRGB("#f0f0f0")
)

// table — таблица на всю ширину, колонки поровну, строка не рвётся между страницами.
func (l *layout) table(rows [][]cellHTML, size float64) {
	cols := 0
	for _, r := range rows {
		n := 0
		for _, c := range r {
			n += c.cols()
		}
		cols = max(cols, n)
	}
	if cols == 0 {
		return
	}
	l.gap(8 * pxMM)
	padX, padY, bw := 8*pxMM, 6*pxMM, 1*pxMM
	x0, x1 := l.content()
	colW := (x1 - x0) / float64(cols)
	for _, row := range rows {
		wrapped := make([][]textLine, len(row))
		h := 0.0
		for i, c := range row {
			wrapped[i] = l.wrap(c.runs, float64(c.cols())*colW-2*padX, size, 1.6)
			ch := 2 * padY
			for _, ln := range wrapped[i] {
				ch += ln.height
			}
			h = max(h, ch)
		}
		l.slice(h, func(x0, _, y float64) {
			l.f.SetDrawColor(cellBorder.r, cellBorder.g, cellBorder.b)
			l.f.SetLineWidth(bw)
			col := 0
			for i := 0; col < cols; i++ {
				cx, cw := x0+float64(col)*colW, colW
				if i < len(row) {
					cw = float64(row[i].cols()) * colW
					if row[i].head {
						l.f.SetFillColor(headFill.r, headFill.g, headFill.b)
						l.f.Rect(cx, y, cw, h, "F")
					}
				}
				l.f.Rect(cx, y, cw, h, "D")
				col += int(cw/colW + 0.5)
				if i >= len(row) {
					continue
				}
				ly := y + padY
				for _, ln := range wrapped[i] {
					l.drawLine(ln, cx+padX, ly, size)
					ly += ln.height
				}
			}
		})
	}
	l.gap(8 * pxMM)
}
