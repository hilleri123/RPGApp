// Package blades — правила Blades in the Dark: бросок действия, сопротивление, стресс и травмы.
package blades

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"html"
	"slices"
	"strings"

	"rpg/internal/rules"
)

// Действия, плейбуки и травмы. Правятся прямо в JSON.
//
//go:embed book/blades.json
var file []byte

type (
	entry struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	}
	deed struct {
		entry
		Attribute string `json:"attribute"`
	}
	load struct {
		entry
		Value int `json:"value"`
	}
	ability struct {
		entry
		Description string `json:"description"`
	}
	playbook struct {
		entry
		Starting  map[string]int `json:"startingActions"`
		Abilities []ability      `json:"abilities"`
	}
	handbook struct {
		Attributes []entry    `json:"attributes"`
		Actions    []deed     `json:"actions"`
		Traumas    []entry    `json:"traumas"`
		Loads      []load     `json:"loads"`
		Playbooks  []playbook `json:"playbooks"`
	}
)

var book = func() (b handbook) {
	if err := json.Unmarshal(file, &b); err != nil {
		panic(err) // книга лежит внутри программы: без неё не запуститься
	}
	return b
}()

const (
	stressMax     = 9
	traumaMax     = 4
	abilitiesNew  = 1 // у нового персонажа
	ratingMax     = 4
	modeTravel    = "travel"
	modeRest      = "rest"
	defaultHarm1  = 2
	defaultHarm2  = 2
	pushStress    = 2
	helpStress    = 1
	resistStress  = 6
	worstOfNoDice = 2 // без кубиков бросают два и берут худший
)

type named interface{ key() (string, string) }

func (e entry) key() (string, string) { return e.ID, e.Title }

// titleOf — название по id. Нет такого — пусто.
func titleOf[T named](list []T, id string) string {
	for _, item := range list {
		if other, title := item.key(); other == id {
			return title
		}
	}
	return ""
}

func (b *handbook) playbook(id string) *playbook {
	if i := slices.IndexFunc(b.Playbooks, func(p playbook) bool { return p.ID == id }); i >= 0 {
		return &b.Playbooks[i]
	}
	return nil
}

// ── карточки ────────────────────────────────────────────────────────────────

type (
	heroSheet struct {
		Playbook  *string                 `json:"playbookId"`
		Abilities []string                `json:"abilities"`
		Actions   map[string]rules.Number `json:"actions"`
		Stress    rules.Number            `json:"stress"`
		Traumas   []string                `json:"traumas"`
		Load      *string                 `json:"load"`
		Harm      harm                    `json:"harm"`
		Items     []itemSheet             `json:"items"`
		// Derived считается при каждом сохранении.
		Derived *derived `json:"derived,omitempty"`
	}
	// harm — раны: две лёгкие, две средние, одна тяжёлая.
	harm struct {
		Severe   *string   `json:"l3"`
		Moderate []*string `json:"l2"`
		Lesser   []*string `json:"l1"`
	}
	derived struct {
		// Attributes — сколько действий атрибута хоть немного освоено: столько кубиков у сопротивления.
		Attributes map[string]int `json:"attributes"`
		LoadValue  *int           `json:"loadValue"`
		Traumas    int            `json:"traumaCount"`
	}
	itemSheet struct {
		Tags    []string      `json:"tags"`
		Quality *rules.Number `json:"quality"`
	}
	sceneSheet struct {
		Mode string `json:"mode"`
	}
)

func blankHero() heroSheet {
	h := heroSheet{Actions: map[string]rules.Number{}, Harm: harm{Moderate: make([]*string, defaultHarm2), Lesser: make([]*string, defaultHarm1)}}
	for _, a := range book.Actions {
		h.Actions[a.ID] = 0
	}
	return h
}

func System() rules.System {
	return rules.System{
		ID:      "blades_in_the_dark",
		Actions: []rules.Action{Deed{}},
		Sheets: map[string]rules.Sheet{
			"character": {
				Fields: rules.Fields(struct {
					handbook
					Constraints map[string]int `json:"constraints"`
					Initial     heroSheet      `json:"initialData"`
				}{book, map[string]int{"stressMax": stressMax, "traumaMax": traumaMax, "abilitiesMaxAtStart": abilitiesNew, "ratingMax": ratingMax}, blankHero()}),
				Blank: rules.Fields(blankHero()),
				Check: checkHero,
				HTML:  printHero,
			},
			"item": {
				Fields: rules.Fields(map[string]any{
					"tags":        []string{"gear", "weapon", "tool", "arcane", "misc"},
					"constraints": map[string]any{"qualityMin": 0},
					"initialData": itemSheet{},
				}),
				Blank: rules.Fields(itemSheet{}),
				Check: checkItem,
				HTML:  printItem,
			},
			"scene": {
				Fields: rules.Fields(map[string]any{"sceneModes": []string{modeTravel, modeRest}, "initialData": sceneSheet{modeTravel}}),
				Blank:  rules.Fields(sceneSheet{modeTravel}),
				Check:  checkScene,
			},
			"wallet": rules.Wallet(),
		},
		TellAction: tellAction, TellCharacter: tellHero,
	}
}

func checkHero(c *rules.Check) any {
	h := blankHero()
	if !c.Read(&h) {
		return c.Data
	}
	if h.Actions == nil {
		h.Actions = blankHero().Actions
	}
	for id, rating := range h.Actions {
		if titleOf(book.Actions, id) == "" {
			c.Error("actions."+id, "Неизвестное действие")
		} else if rating < 0 || rating > ratingMax {
			c.Error("actions."+id, "%s: от 0 до %d", titleOf(book.Actions, id), ratingMax)
		}
	}
	h.Playbook, h.Load = filled(h.Playbook), filled(h.Load)
	h.checkPlaybook(c)
	if h.Stress < 0 {
		c.Error("stress", "Стресс не бывает меньше нуля")
	} else if h.Stress > stressMax {
		c.Warn("stress", "Стресс больше %d: персонаж должен получить травму", stressMax)
	}
	if len(h.Traumas) > traumaMax {
		c.Error("traumas", "Травм не больше %d", traumaMax)
	}
	for i, id := range h.Traumas {
		if titleOf(book.Traumas, id) == "" {
			c.Error("traumas", "Неизвестная травма: %s", id)
		} else if slices.Contains(h.Traumas[:i], id) {
			c.Error("traumas", "Травма записана дважды: %s", titleOf(book.Traumas, id))
		}
	}
	if h.Load != nil && titleOf(book.Loads, *h.Load) == "" {
		c.Error("load", "Неизвестная нагрузка: %s", *h.Load)
	}
	h.Harm.Severe = filled(h.Harm.Severe)
	h.Harm.Moderate = cells(c, "harm.l2", h.Harm.Moderate, defaultHarm2)
	h.Harm.Lesser = cells(c, "harm.l1", h.Harm.Lesser, defaultHarm1)
	for i := range h.Items {
		h.Items[i].check(c, fmt.Sprintf("items.%d.", i))
	}
	if c.Failed() {
		return c.Data
	}

	h.Derived = &derived{Attributes: map[string]int{}, Traumas: len(h.Traumas)}
	for _, a := range book.Attributes {
		h.Derived.Attributes[a.ID] = h.attribute(a.ID)
	}
	for _, l := range book.Loads {
		if h.Load != nil && l.ID == *h.Load {
			h.Derived.LoadValue = &l.Value
		}
	}
	return h
}

func (h *heroSheet) checkPlaybook(c *rules.Check) {
	for i, id := range h.Abilities {
		if slices.Contains(h.Abilities[:i], id) {
			c.Error("abilities", "Способность записана дважды: %s", id)
		}
	}
	if len(h.Abilities) > abilitiesNew {
		c.Warn("abilities", "У нового персонажа способностей не больше %d", abilitiesNew)
	}
	if h.Playbook == nil {
		return
	}
	p := book.playbook(*h.Playbook)
	if p == nil {
		c.Error("playbookId", "Неизвестный плейбук: %s", *h.Playbook)
		return
	}
	for _, id := range h.Abilities {
		if titleOf(p.Abilities, id) == "" {
			c.Error("abilities", "У плейбука «%s» нет способности «%s»", p.Title, id)
		}
	}
}

// attribute — сколько действий атрибута освоено.
func (h *heroSheet) attribute(id string) int {
	n := 0
	for _, a := range book.Actions {
		if a.Attribute == id && h.Actions[a.ID] > 0 {
			n++
		}
	}
	return n
}

func readHero(o *rules.Object) heroSheet {
	h := blankHero()
	_ = rules.Decode(o.Data, &h)
	return h
}

// filled — непустая строка без пробелов по краям или nil.
func filled(s *string) *string {
	if s == nil || strings.TrimSpace(*s) == "" {
		return nil
	}
	text := strings.TrimSpace(*s)
	return &text
}

// cells — ровно столько клеток, сколько есть на листе.
func cells(c *rules.Check, path string, list []*string, n int) []*string {
	out := make([]*string, n)
	for i, cell := range list {
		if cell = filled(cell); cell == nil {
			continue
		}
		if i >= n {
			c.Error(path, "Здесь помещается ран: %d", n)
			break
		}
		out[i] = cell
	}
	return out
}

func checkItem(c *rules.Check) any {
	var item itemSheet
	if !c.Read(&item) {
		return c.Data
	}
	if item.check(c, ""); c.Failed() {
		return c.Data
	}
	return item
}

func (i *itemSheet) check(c *rules.Check, at string) {
	tags := []string{}
	for _, tag := range i.Tags {
		tags = append(tags, strings.TrimSpace(tag))
	}
	i.Tags = rules.Uniq(tags...)
	if i.Quality != nil && *i.Quality < 0 {
		c.Error(at+"quality", "Качество не бывает меньше нуля")
	}
}

func checkScene(c *rules.Check) any {
	s := sceneSheet{modeTravel}
	if !c.Read(&s) {
		return c.Data
	}
	if s.Mode != modeTravel && s.Mode != modeRest {
		c.Error("mode", "Сцена — либо дело, либо передышка")
		return c.Data
	}
	return s
}

// ── итоги игры и PDF ────────────────────────────────────────────────────────

func (h *heroSheet) traumaTitles() []string {
	out := []string{}
	for _, id := range h.Traumas {
		out = append(out, titleOf(book.Traumas, id))
	}
	return out
}

func (h *heroSheet) wounds() []string {
	out := []string{}
	for _, cell := range slices.Concat([]*string{h.Harm.Severe}, h.Harm.Moderate, h.Harm.Lesser) {
		if cell = filled(cell); cell != nil {
			out = append(out, *cell)
		}
	}
	return out
}

func tellHero(o rules.Object) []rules.Row {
	h := readHero(&o)
	rows := []rules.Row{}
	if h.Playbook != nil && book.playbook(*h.Playbook) != nil {
		rows = append(rows, rules.Row{"Плейбук", book.playbook(*h.Playbook).Title})
	}
	rows = append(rows, rules.Row{"Стресс", fmt.Sprintf("%d из %d", h.Stress, stressMax)})
	if list := h.traumaTitles(); len(list) > 0 {
		rows = append(rows, rules.Row{"Травмы", strings.Join(list, ", ")})
	}
	if list := h.wounds(); len(list) > 0 {
		rows = append(rows, rules.Row{"Раны", strings.Join(list, ", ")})
	}
	return rows
}

func printHero(data map[string]any) string {
	h := blankHero()
	if c := (&rules.Check{Data: data}); !c.Read(&h) {
		return ""
	}
	line := func(title, text string) string {
		return "<p style='font-size:10pt; margin:4px 0'><strong>" + title + ":</strong> " + html.EscapeString(text) + "</p>"
	}
	out := ""
	if h.Playbook != nil && book.playbook(*h.Playbook) != nil {
		p := book.playbook(*h.Playbook)
		out += line("Плейбук", p.Title)
		for _, a := range p.Abilities {
			if slices.Contains(h.Abilities, a.ID) {
				out += line(html.EscapeString(a.Title), a.Description)
			}
		}
	}
	for _, attribute := range book.Attributes {
		known := []string{}
		for _, a := range book.Actions {
			if a.Attribute == attribute.ID && h.Actions[a.ID] > 0 {
				known = append(known, fmt.Sprintf("%s %d", a.Title, h.Actions[a.ID]))
			}
		}
		if len(known) > 0 {
			out += line(attribute.Title, strings.Join(known, ", "))
		}
	}
	if h.Stress > 0 {
		out += line("Стресс", fmt.Sprintf("%d из %d", h.Stress, stressMax))
	}
	if list := h.traumaTitles(); len(list) > 0 {
		out += line("Травмы", strings.Join(list, ", "))
	}
	if list := h.wounds(); len(list) > 0 {
		out += line("Раны", strings.Join(list, ", "))
	}
	return out
}

func printItem(data map[string]any) string {
	var item itemSheet
	if c := (&rules.Check{Data: data}); !c.Read(&item) {
		return ""
	}
	parts := []string{}
	if item.Quality != nil {
		parts = append(parts, fmt.Sprintf("Качество: %d", *item.Quality))
	}
	for _, tag := range item.Tags {
		parts = append(parts, html.EscapeString(tag))
	}
	if len(parts) == 0 {
		return ""
	}
	return "<p style='font-size:9pt'>" + strings.Join(parts, " &nbsp;|&nbsp; ") + "</p>"
}
