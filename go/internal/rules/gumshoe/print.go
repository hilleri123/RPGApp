package gumshoe

import (
	"cmp"
	"fmt"
	"html"
	"slices"
	"strings"

	"rpg/internal/rules"
)

// printer — карточки в PDF сценария. Что не разобрать, того в PDF нет.
type printer struct{ skills *Skills }

const wide = "<table style='width:100%;border-collapse:collapse;font-size:10pt'>"

func (p printer) hero(data map[string]any) string {
	h := heroSheet{TaskList: &TaskList{}}
	c := &rules.Check{Data: data}
	if !c.Read(&h) {
		return ""
	}
	spent := map[string]int{}
	for id, n := range h.Skills {
		kind := p.skills.kind(id)
		if kind == "both" {
			kind = general
		}
		spent[kind] += int(n)
	}
	out := fmt.Sprintf("<p style='font-size:9pt;color:#555'>Исследование: %d/%d &nbsp;|&nbsp; Общие: %d/%d</p>",
		spent[investigative], h.Points.Investigative, spent[general], h.Points.General)
	rows := ""
	for _, group := range p.skills.Groups {
		part := p.rows(h.Skills, func(id string) bool { return p.skills.find(id).Group == group.ID })
		if part != "" {
			rows += "<tr><td colspan=\"2\" style=\"background:#eef;font-weight:bold;font-size:9pt\">" + html.EscapeString(group.Title) + "</td></tr>" + part
		}
	}
	if rows == "" {
		return out + "<p style='color:#aaa;font-style:italic'>Навыки не заданы</p>"
	}
	return out + wide + "<tr><th>Навык</th><th>Очки</th></tr>" + rows + "</table>"
}

// rows — навыки с очками, больше очков — выше.
func (p printer) rows(levels levels, fits func(id string) bool) string {
	ids := sortedKeys(levels)
	slices.SortStableFunc(ids, func(a, b string) int { return cmp.Compare(levels[b], levels[a]) })
	out := ""
	for _, id := range ids {
		if levels[id] != 0 && p.skills.find(id) != nil && fits(id) {
			out += fmt.Sprintf("<tr><td>%s</td><td>%d</td></tr>", html.EscapeString(p.skills.title(id)), levels[id])
		}
	}
	return out
}

func (p printer) npc(data map[string]any) string {
	n, ok := readNPC(&rules.Check{Data: data})
	if !ok {
		return ""
	}
	out := ""
	if rows := p.rows(n.Skills, func(string) bool { return true }); rows != "" {
		out += wide + "<tr><th>Навык</th><th>Очки</th></tr>" + rows + "</table>"
	}
	fight := []string{}
	if n.Armor != nil {
		fight = append(fight, fmt.Sprintf("Броня: %d", *n.Armor))
	}
	if n.Threshold != nil {
		fight = append(fight, fmt.Sprintf("Порог попадания: %d", *n.Threshold))
	}
	if len(fight) > 0 {
		out += "<p style='font-size:9pt'>" + strings.Join(fight, " &nbsp;|&nbsp; ") + "</p>"
	}
	if len(n.Attacks) > 0 {
		out += wide + "<tr><th>Атака</th><th>Навык</th><th>Урон</th></tr>"
		for _, a := range n.Attacks {
			out += "<tr>"
			for _, cell := range []string{deref(a.Name), p.skills.title(deref(a.Skill)), deref(a.Damage)} {
				out += "<td>" + html.EscapeString(cell) + "</td>"
			}
			out += "</tr>"
		}
		out += "</table>"
	}
	return out
}

func (p printer) item(data map[string]any) string {
	var item itemSheet
	if c := (&rules.Check{Data: data}); !c.Read(&item) {
		return ""
	}
	kinds := map[string]string{melee: "ближний бой", ranged: "дальний бой", all: "всего"}
	out := ""
	if len(item.Tags) > 0 {
		out += "<div>"
		for _, tag := range item.Tags {
			out += "<span style='background:#e8e8e8;border-radius:3px;padding:1px 5px;font-size:9pt'>" + html.EscapeString(tag) + "</span> "
		}
		out += "</div>"
	}
	if w := item.Weapon; w != nil {
		out += "<p style='font-size:9pt'>⚔️ Оружие: " + kinds[w.Type] + ", урон: " + html.EscapeString(w.Damage) + "</p>"
	}
	if a := item.Armor; a != nil {
		against := []string{}
		for _, kind := range a.Against {
			against = append(against, kinds[kind])
		}
		out += fmt.Sprintf("<p style='font-size:9pt'>🛡 Броня: %d (против: %s)</p>", a.Rating, strings.Join(against, ", "))
	}
	return out
}

func (p printer) obstacle(data map[string]any) string {
	var o obstacleSheet
	if c := (&rules.Check{Data: data}); !c.Read(&o) {
		return ""
	}
	out := ""
	if o.Text != "" {
		out += "<p style='font-size:10pt; margin:4px 0'>" + html.EscapeString(o.Text) + "</p>"
	}
	if len(o.Skills) > 0 {
		names := []string{}
		for _, id := range o.Skills {
			names = append(names, html.EscapeString(p.skills.title(id)))
		}
		out += "<p style='font-size:9pt; color:#555; margin:4px 0'><strong>Расследовательские навыки:</strong> " + strings.Join(names, ", ") + "</p>"
	}
	if len(o.Clues) > 0 {
		out += "<table style='width:100%;border-collapse:collapse;font-size:9pt;margin-top:4px'><tr>" +
			"<th style='border:1px solid #ddd;padding:4px 6px;text-align:left'>Улика</th>" +
			"<th style='border:1px solid #ddd;padding:4px 6px;width:40px;text-align:center'>Стоимость</th>" +
			"<th style='border:1px solid #ddd;padding:4px 6px;text-align:left'>Информация</th></tr>"
		for _, found := range o.Clues {
			out += fmt.Sprintf("<tr><td>%s</td><td style='text-align:center'>%d</td><td>%s</td></tr>",
				html.EscapeString(found.name()), found.cost(), html.EscapeString(found.Info))
		}
		out += "</table>"
	}
	if out == "" {
		return "<p style='font-size:9pt;color:#aaa;font-style:italic'>Данные препятствия не заданы</p>"
	}
	return out
}
