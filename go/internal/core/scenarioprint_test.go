package core

import (
	"bytes"
	"compress/zlib"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

// pdfText — текст PDF от fpdf: строки (…)Tj в UTF-16BE внутри сжатых потоков страниц.
func pdfText(t *testing.T, pdf []byte) string {
	t.Helper()
	var out strings.Builder
	for _, m := range regexp.MustCompile(`/Length (\d+)[^>]*>>\s*stream\r?\n`).FindAllSubmatchIndex(pdf, -1) {
		n, _ := strconv.Atoi(string(pdf[m[2]:m[3]]))
		r, err := zlib.NewReader(bytes.NewReader(pdf[m[1] : m[1]+n]))
		if err != nil {
			continue
		}
		raw, err := io.ReadAll(r)
		if err != nil || !bytes.Contains(raw, []byte(" Tj")) {
			continue
		}
		for _, s := range regexp.MustCompile(`(?s)\(((?:\\.|[^\\)])*)\) Tj`).FindAllSubmatch(raw, -1) {
			b := unescapePDF(s[1])
			u := make([]uint16, len(b)/2)
			for i := range u {
				u[i] = uint16(b[2*i])<<8 | uint16(b[2*i+1])
			}
			out.WriteString(string(utf16.Decode(u)))
			out.WriteByte('\n')
		}
	}
	return out.String()
}

func unescapePDF(b []byte) []byte {
	out := []byte{}
	for i := 0; i < len(b); i++ {
		if b[i] != '\\' || i+1 == len(b) {
			out = append(out, b[i])
			continue
		}
		i++
		switch b[i] {
		case 'n':
			out = append(out, '\n')
		case 'r':
			out = append(out, '\r')
		case 't':
			out = append(out, '\t')
		case 'b':
			out = append(out, '\b')
		case 'f':
			out = append(out, '\f')
		default:
			out = append(out, b[i])
		}
	}
	return out
}

func sampleScenario() *printScenario {
	str := func(s string) *string { return &s }
	n := func(v int) *int { return &v }
	created := time.Date(2026, 3, 4, 22, 0, 0, 0, time.UTC)
	npc := &printCard{entity: "npc", name: "Трактирщик Ульф", tags: []any{"друг", "торговец"},
		master: str("Знает про <b>подвал</b>\nи молчит"), players: str("Толстый & весёлый"),
		html: `<table><tr><th>Сила</th><th>Ловкость</th></tr><tr><td>12</td><td>9</td></tr></table><p><strong>Ход:</strong> торговаться</p>`}
	tmpl := &printCard{entity: "npc", name: "Стражник", template: true}
	item := &printCard{entity: "item", name: "Ключ от подвала", players: str("Ржавый")}
	long := strings.Repeat("Очень длинное описание локации, которое переносится на новые строки. ", 60)
	child := &printLocation{name: "Подвал", number: "1.1", players: str("Темно и сыро")}
	root := &printLocation{name: "Таверна «Пони»", number: "1", tags: []any{"город"}, master: str(long), players: str("Шумно"),
		exposures: []*printExposure{{name: "Вечер", tags: []any{"ночь", "толпа"}, npcs: []*printCard{npc, tmpl},
			items: []*printCard{item}, obstacles: []*printCard{{entity: "obstacle", name: "Запертая дверь"}}}},
		children: []*printLocation{child}}
	return &printScenario{
		name: "Тайна таверны", author: str("Мастер Шурик"), created: &created, rule: str("dw"),
		locations:  []*printLocation{root},
		beats:      []*printBeat{{name: "Завязка", players: str("Вы входите"), master: str("Ульф врёт"), npcs: []*printCard{npc}}},
		npcs:       []*printCard{npc, tmpl},
		items:      []*printCard{item},
		characters: []*printCharacter{{card: &printCard{entity: "character", name: "Арвен", tags: []any{"эльф"}}, shortDesc: str("Лучница"), story: str("Из леса"), owned: []itemOut{{Name: "Лук"}}}},
		notes:      []printNote{{name: "Слухи", text: str("<p>Говорят, в подвале клад</p>"), allowed: []byte(`["a"]`)}},
		counters:   []printCounter{{name: "Тревога", value: n(2), max: n(5), description: str("Растёт")}},
	}
}

func TestScenarioPDFText(t *testing.T) {
	p := sampleScenario()
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	pdf, err := renderScenarioPDF(p, true, []string{"['a']"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if dump := os.Getenv("PDF_DUMP"); dump != "" {
		_ = os.WriteFile(dump, pdf, 0o644)
	}
	text := strings.Join(strings.Fields(pdfText(t, pdf)), "")
	for _, want := range []string{"Тайнатаверны", "Автор:МастерШурик", "Создан:04.03.2026", "Правила:dw",
		"Сгенерировано:2026-12-24T10:00:00.000000", "1.Локации", "1.Таверна«Пони»", "Мастеру:Знаетпро", "подвали",
		"Толстый&весёлый", "Игрокам:Шумно", "Вечер", "ночь,толпа", "[шаблон]", "СилаЛовкость129",
		"Ход:торговаться", "1.1.Подвал", "#1Завязка", "NPCбита:", "Видноперсонажам:['a']", "Тревога2—5—Растёт",
		"НазваниеОписаниеигрокамЛук—", "Страница1из"} {
		if want == "📋Вечер" {
			want = "Вечер"
		}
		if want == "Тревога2—5—Растёт" {
			want = "Тревога2—5—Растёт"
		}
		if !strings.Contains(text, want) {
			t.Errorf("нет %q в тексте PDF", want)
		}
	}
	if strings.Contains(text, "{nb}") {
		t.Error("число страниц не подставилось")
	}
	without, err := renderScenarioPDF(p, false, []string{"['a']"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if text := pdfText(t, without); strings.Contains(text, "Мастеру:") || strings.Contains(text, "Ульф врёт") {
		t.Error("тайны мастера попали в PDF для игроков")
	}
}
