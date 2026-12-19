package dungeonworld

import (
	"crypto/rand"
	"fmt"
	"maps"
	"slices"
	"strings"

	"rpg/internal/rules"
)

// Заявка на изменения: урон, лечение, ресурсы и травмы. Строки добавляют мастер и игроки,
// бросает связанный игрок, а применяет всё разом мастер, когда завершает ход.

const (
	lineDamage  = "damage"
	lineDraft   = "resource_draft" // ресурс выдал сам ход
	lineGrant   = "resource_grant"
	lineWounds  = "debility"
	linePending = "pending" // игрок объявил, мастер ещё не подтвердил
	lineWaiting = "needs_roll"
	lineRolled  = "rolled"
	lineSkipped = "skipped"
)

type (
	changes struct {
		Mode  string       `json:"mode"`
		Lines []changeLine `json:"lines"`
	}
	changeTarget struct {
		Kind string `json:"kind"`
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	changeLine struct {
		ID      string         `json:"id"`
		Kind    string         `json:"kind"`
		Target  changeTarget   `json:"target"`
		Payload map[string]any `json:"payload"`
		Status  string         `json:"status"`
		Label   string         `json:"label"`
	}
)

func (l changeLine) text(key string) string { return rules.Text(l.Payload[key]) }
func (l changeLine) roller() string         { return l.text("roller_user_id") }

func (m *moveTurn) changes() changes {
	c := changes{Mode: "edit"}
	_ = m.draft(stepChanges, &c)
	return c
}

func (m *moveTurn) saveChanges(c changes) {
	m.saveDraft(stepChanges, c)
	m.Stage("damageQuickOptions", damageOptions(&m.Scene))
}

// rollsHere — человеку бросать одну из строк.
func (m *moveTurn) rollsHere() bool {
	return slices.ContainsFunc(m.changes().Lines, func(l changeLine) bool {
		return l.Kind == lineDamage && l.Status != lineSkipped && l.roller() == m.Actor
	})
}

func (m *moveTurn) editChanges() error {
	if err := m.readChanges(); err != nil {
		return err
	}
	if ask := rules.Map(m.Input["commit_roll"]); ask != nil {
		seed, _ := ask["roll_seed"].(string)
		return m.rollLine(rules.Text(ask["id"]), seed)
	}
	return nil
}

// readChanges принимает правки экрана: строки, косяк и судьбу заклинания.
func (m *moveTurn) readChanges() error {
	var sent struct {
		Lines        *[]changeLine `json:"lines"`
		Complication *string       `json:"gm_complication"`
		Forgets      *bool         `json:"unprepare_cast_spell"`
	}
	if err := m.ReadInput(&sent); err != nil {
		return err
	}
	if sent.Complication != nil {
		switch {
		case !m.IsGM():
			return rules.Refuse("gm_complication", "Косяк вписывает только мастер")
		case len(m.mishaps()) == 0:
			return rules.Refuse("gm_complication", "Косяк бывает только на результате 7–9 или когда к6 выше к8")
		}
		text := []rune(strings.Join(strings.Fields(*sent.Complication), " "))
		m.e.Complication = string(text[:min(len(text), 500)])
	}
	if sent.Forgets != nil {
		m.e.ForgetsSpell = *sent.Forgets
	}
	if sent.Lines != nil {
		c := m.changes()
		lines, err := m.merge(c.Lines, *sent.Lines)
		if err != nil {
			return err
		}
		c.Lines = lines
		m.saveChanges(c)
	}
	return nil
}

// mishaps — поводы для косяка.
func (m *moveTurn) mishaps() (why []string) {
	if m.e.Roll.Outcome == partialHit {
		why = append(why, "7–9")
	}
	if m.e.Roll.Appetite {
		why = append(why, "к6 выше к8")
	}
	return why
}

// merge сводит присланные строки с сохранёнными. Игрок правит только свои строки, пока их не
// подтвердил мастер. Выпавшее на кубиках не переписывает никто: оно берётся из сохранённого.
func (m *moveTurn) merge(had, sent []changeLine) ([]changeLine, error) {
	was := map[string]changeLine{}
	for _, l := range had {
		was[l.ID] = l
	}
	mine := func(l changeLine) bool { return l.text("declared_by") == m.Actor }
	settled := func(l changeLine) bool {
		return slices.Contains([]string{lineWaiting, lineRolled, lineSkipped}, l.Status)
	}

	out, seen := []changeLine{}, map[string]bool{}
	for _, l := range sent {
		if l.ID == "" || seen[l.ID] {
			return nil, rules.Refuse("lines", "У строк заявки должны быть разные id")
		}
		seen[l.ID] = true
		old, known := was[l.ID]
		if known && !m.IsGM() && (settled(old) || !mine(old)) {
			out = append(out, old)
			continue
		}
		skipped := l.Status == lineSkipped
		if rules.Bool(old.Payload["rolled"]) {
			// Брошенную строку можно только пропустить или вернуть.
			sentPayload := l.Payload
			l = old
			l.Payload = maps.Clone(old.Payload)
			for _, key := range []string{"skipped", "confirmed"} {
				if value, ok := sentPayload[key]; ok {
					l.Payload[key] = value
				}
			}
			l.Status = lineRolled
		} else {
			l.Payload = maps.Clone(l.Payload)
			if l.Payload == nil {
				l.Payload = map[string]any{}
			}
			for _, key := range []string{"rolled", "dice", "total_raw", "total_final", "armor_applied", "roll_seed"} {
				delete(l.Payload, key)
			}
			l.Payload["declared_by"] = m.Actor
			if author := old.text("declared_by"); author != "" {
				l.Payload["declared_by"] = author
			}
			switch {
			case l.Kind != lineDamage:
				l.Status = "draft"
			case !m.IsGM() || old.Status == linePending && l.Status == linePending:
				l.Status = linePending
			default:
				l.Status = lineWaiting
			}
		}
		if skipped { // игрок доходит сюда только со своей заявкой, которую мастер ещё не подтвердил
			l.Status = lineSkipped
		} else if err := m.check(l); err != nil {
			return nil, err
		}
		m.addressRoll(&l)
		out = append(out, l)
	}
	if !m.IsGM() {
		// Чужие и подтверждённые строки игрок не удаляет: части из них он и не видит.
		for _, l := range had {
			if !seen[l.ID] && (!mine(l) || l.Status == lineWaiting || l.Status == lineRolled) {
				out = append(out, l)
			}
		}
	}
	return out, nil
}

// check не пускает в заявку то, что потом нельзя применить.
func (m *moveTurn) check(l changeLine) error {
	hero := l.Target.Kind == "character"
	switch {
	case l.Target.ID == "" || !hero && l.Target.Kind != "npc":
		return rules.Refuse("lines", "Выберите, к кому относится заявка")
	case l.Kind == lineDamage:
		if kind := l.text("source_kind"); kind != "world" && l.text("source_id") == "" {
			return rules.Refuse("lines", "Выберите источник урона или лечения")
		}
		_, err := parseDamage(l.text("damage_expr"))
		return err
	case l.Kind == lineDraft || l.Kind == lineGrant:
		if !hero {
			return rules.Refuse("lines", "Forward и ongoing можно выдать только персонажу")
		}
	case l.Kind == lineWounds:
		if !hero {
			return rules.Refuse("lines", "Травмы бывают только у персонажей")
		}
	default:
		return rules.Refuse("lines", "Неизвестная строка заявки: %s", l.Kind)
	}
	return nil
}

// addressRoll: бросает игрок, чей персонаж бьёт или лечит, иначе тот, кому достаётся. Нет игрока — мастер.
func (m *moveTurn) addressRoll(l *changeLine) {
	if l.Kind != lineDamage {
		return
	}
	user := ""
	if l.text("source_kind") == "character" {
		user = m.PlayerOf(l.text("source_id"))
	}
	if user == "" && l.Target.Kind == "character" {
		user = m.PlayerOf(l.Target.ID)
	}
	if user == "" {
		delete(l.Payload, "roller_user_id")
	} else {
		l.Payload["roller_user_id"] = user
	}
}

// ── завершение хода ─────────────────────────────────────────────────────────

func (m *moveTurn) finish() error {
	if !m.IsGM() {
		return rules.Refuse("", "Завершает заявку мастер")
	}
	if err := m.readChanges(); err != nil {
		return err
	}
	lines := slices.DeleteFunc(m.changes().Lines, func(l changeLine) bool { return l.Status == lineSkipped })
	for _, l := range lines {
		switch l.Status {
		case linePending:
			return rules.Refuse("", "Есть заявка, которую мастер ещё не подтвердил")
		case lineWaiting:
			return rules.Refuse("", "Сначала бросок игрока")
		}
	}
	of := func(kind string) []changeLine {
		return slices.DeleteFunc(slices.Clone(lines), func(l changeLine) bool { return l.Kind != kind })
	}

	if why := m.mishaps(); m.e.Complication != "" && len(why) > 0 {
		m.e.Resolve.Effects = append(m.e.Resolve.Effects, moveEffect{
			Kind: "gm_directive", Applied: true, Text: m.e.Complication,
			Payload: map[string]any{"text": m.e.Complication, "complication": true},
		})
		m.tell("Косяк (%s): %s", strings.Join(why, ", "), m.e.Complication)
	}
	if m.e.SourceNPC != "" {
		name := m.e.SourceName
		if name == "" {
			name = "NPC"
		}
		if m.e.Attack != nil {
			m.tell("%s: %s", name, m.e.Attack.Description)
		} else {
			m.tell("%s провоцирует ход", name)
		}
	}
	m.applyWounds(of(lineWounds))
	m.applyDamage(of(lineDamage))
	m.applyResources(append(of(lineGrant), of(lineDraft)...))
	m.forgetSpell()
	m.passTurn()
	m.open(moveResult, moveResult)
	m.Finish(moveResult)
	return nil
}

// tell — строка в итоге хода.
func (m *moveTurn) tell(format string, args ...any) {
	m.e.Resolve.Lines = append(m.e.Resolve.Lines, fmt.Sprintf(format, args...))
}

// applyWounds: строка называет все травмы, которые остаются у персонажа.
func (m *moveTurn) applyWounds(lines []changeLine) {
	for i, l := range lines {
		hero := m.Character(l.Target.ID)
		again := slices.ContainsFunc(lines[i+1:], func(next changeLine) bool { return next.Target.ID == l.Target.ID })
		if hero == nil || again {
			continue
		}
		named, left, titles := rules.IDs(l.Payload["debilities"]), []string{}, []string{}
		for _, id := range named {
			for _, d := range debilities {
				if d.ID == id {
					left, titles = append(left, id), append(titles, d.Title)
				}
			}
		}
		if len(titles) == 0 {
			titles = []string{"нет"}
		}
		m.tell("%s: травмы — %s", hero.Name, strings.Join(titles, ", "))
		m.Set(rules.Character, hero.ID, left, "debilities")
		m.Set(rules.Character, hero.ID, modifiers(rules.Map(hero.Data["stats"]), left), "stat_modifiers")
	}
}

// applyResources выдаёт forward и ongoing отдельными записями: у каждой свой повод, и тратят их по одной.
// Отрицательное число забирает то, что уже есть.
func (m *moveTurn) applyResources(lines []changeLine) {
	now, order := map[string][]any{}, []string{}
	for _, l := range lines {
		hero, spec, amount := m.Character(l.Target.ID), l.text("spec_id"), rules.Int(l.Payload["amount"])
		if hero == nil || spec == "" || amount == 0 {
			continue
		}
		if _, ok := now[hero.ID]; !ok {
			now[hero.ID] = slices.Clone(rules.List(rules.Map(hero.Data["state"])["resources"]))
			order = append(order, hero.ID)
		}
		if amount < 0 {
			now[hero.ID] = takeResource(now[hero.ID], spec, -amount)
			continue
		}
		from := l.text("move_id")
		if from == "" && len(m.e.Moves) > 0 {
			from = m.e.Moves[0].ID
		}
		now[hero.ID] = append(now[hero.ID], map[string]any{
			"id": rand.Text(), "spec_id": spec, "amount": amount, "source_move_id": from, "description": l.text("description"),
		})
	}
	for _, id := range order {
		m.Set(rules.Character, id, now[id], "state", "resources")
	}
}

func takeResource(had []any, spec string, amount int) []any {
	left := []any{}
	for _, item := range had {
		raw := rules.Map(item)
		if n := rules.Int(raw["amount"]); rules.Text(raw["spec_id"]) == spec && n > 0 && amount > 0 {
			taken := min(n, amount)
			amount -= taken
			if n == taken {
				continue
			}
			raw = maps.Clone(raw)
			raw["amount"] = n - taken
			item = raw
		}
		left = append(left, item)
	}
	return left
}

// forgetSpell снимает подготовку с потраченного заклинания. Бесплатные подготовлены всегда.
func (m *moveTurn) forgetSpell() {
	hero := m.hero()
	if hero == nil || m.e.SpellEntry == "" || !m.e.ForgetsSpell {
		return
	}
	all := slices.Clone(rules.List(rules.Map(hero.Data["spellcasting"])["spells"]))
	for i, item := range all {
		raw := maps.Clone(rules.Map(item))
		if rules.Text(raw["id"]) == m.e.SpellEntry && !rules.Bool(raw["free"]) {
			raw["prepared"] = false
			all[i] = raw
			m.Set(rules.Character, hero.ID, all, "spellcasting", "spells")
			return
		}
	}
}

// passTurn передаёт очередь, если сейчас ходил тот, чья она: персонаж или NPC, который стал поводом.
func (m *moveTurn) passTurn() {
	q := queueOf(&m.Scene)
	now := q.active()
	if now == "" || !queueAllowed(&m.Scene) || now != string(m.e.Hero) && now != string(m.e.SourceNPC) {
		return
	}
	if q.move(present(&m.Scene), 1) {
		q.save(m.Turn)
	}
}
