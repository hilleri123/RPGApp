package dungeonworld

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"rpg/internal/rules"
)

// damageFormula — «d8+2+2к4»: отдельно кубики, отдельно прибавка. Игроки пишут и «к», и «d».
type damageFormula struct {
	Dice string // как просить у ядра: 1d8+2d4
	Flat int
}

var (
	damageShape = regexp.MustCompile(`^[+-]?(\d*d\d+|\d+)([+-](\d*d\d+|\d+))*$`)
	damageTerm  = regexp.MustCompile(`([+-]?)(?:(\d*)d(\d+)|(\d+))`)
)

func parseDamage(text string) (damageFormula, error) {
	plain := strings.NewReplacer("к", "d", "К", "d", "D", "d", "−", "-", "–", "-").Replace(strings.Join(strings.Fields(text), ""))
	bad := rules.Refuse("lines", "Не понимаю формулу «%s». Напишите, например, к8+2 или 2к6", text)
	if !damageShape.MatchString(plain) {
		return damageFormula{}, bad
	}
	f, dice := damageFormula{}, []string{}
	for _, term := range damageTerm.FindAllStringSubmatch(plain, -1) {
		minus, sides, flat := term[1] == "-", term[3], term[4]
		if sides == "" {
			n, err := strconv.Atoi(flat)
			if err != nil || n > 1000 {
				return damageFormula{}, bad
			}
			if minus {
				n = -n
			}
			f.Flat += n
			continue
		}
		count, _ := strconv.Atoi(cmp.Or(term[2], "1"))
		faces, _ := strconv.Atoi(sides)
		if minus || count < 1 || count > 50 || faces < 2 || faces > 1000 {
			return damageFormula{}, bad
		}
		dice = append(dice, fmt.Sprintf("%dd%d", count, faces))
	}
	f.Dice = strings.Join(dice, "+")
	return f, nil
}

// rollLine — бросок строки урона или лечения. Броня цели учитывается сразу, чтобы итог был виден до применения.
func (m *moveTurn) rollLine(id, seed string) error {
	if id == "" || seed == "" {
		return rules.Refuse("commit_roll", "Нарисуйте бросок")
	}
	c := m.changes()
	i := slices.IndexFunc(c.Lines, func(l changeLine) bool { return l.ID == id })
	if i < 0 || c.Lines[i].Kind != lineDamage || c.Lines[i].Status != lineWaiting {
		return rules.Refuse("commit_roll", "Эту заявку сейчас нельзя бросить")
	}
	l := &c.Lines[i]
	if roller := l.roller(); roller != m.Actor && (roller != "" || !m.IsGM()) {
		return rules.Refuse("commit_roll", "Бросает игрок, связанный с заявкой")
	}
	f, err := parseDamage(l.text("damage_expr"))
	if err != nil {
		return err
	}
	roll := rules.Roll{Dice: []int{}}
	if f.Dice != "" {
		if roll, err = m.Roll("damage", seed, f.Dice); err != nil {
			return err
		}
	}
	total := roll.Total + f.Flat
	armor, final := 0, max(0, total)
	if l.text("hp_effect") != "heal" {
		if !rules.Bool(l.Payload["ignore_armor"]) {
			armor = max(0, m.armor(l.Target)-rules.Int(l.Payload["piercing"]))
		}
		final = max(0, total-armor)
		if rules.Bool(l.Payload["half_damage"]) {
			final /= 2
		}
	}
	l.Status = lineRolled
	for key, value := range map[string]any{
		"rolled": true, "dice": roll.Dice, "total_raw": total, "total_final": final, "armor_applied": armor, "roll_seed": seed,
	} {
		l.Payload[key] = value
	}
	m.saveChanges(c)
	return nil
}

func (m *moveTurn) armor(to changeTarget) int {
	if hero := m.Character(to.ID); hero != nil {
		return max(0, hero.Int("armor_cache"))
	}
	if npc := m.NPC(to.ID); npc != nil {
		return max(0, npc.Int("armor"))
	}
	return 0
}

// health — сколько здоровья осталось и сколько бывает. У NPC без hp_current оно полное.
func (m *moveTurn) health(id string) (now, most int, found bool) {
	if hero := m.Character(id); hero != nil {
		return hero.Int("hp"), hero.Int("max_hp"), true
	}
	npc := m.NPC(id)
	if npc == nil {
		return 0, 0, false
	}
	now, most = npc.Int("hp"), npc.Int("hp")
	if left, ok := rules.ParseInt(npc.Data["hp_current"]); ok {
		now = left
	}
	return max(0, now), most, true
}

func (m *moveTurn) applyDamage(lines []changeLine) {
	// Несколько ударов по одной цели складываются: каждый следующий видит, что оставил прежний.
	left, order := map[string]int{}, []string{}
	for _, l := range lines {
		id, final := l.Target.ID, rules.Int(l.Payload["total_final"])
		heals := l.text("hp_effect") == "heal"
		m.describeDamage(l, heals, final)
		now, most, found := m.health(id)
		if !found || final == 0 {
			continue
		}
		if before, hit := left[id]; hit {
			now = before
		} else {
			order = append(order, id)
		}
		if heals {
			now += final
			if most > 0 {
				now = min(now, most)
			}
		} else {
			now = max(0, now-final)
		}
		left[id] = now
	}
	for _, id := range order {
		now := left[id]
		if m.Character(id) != nil {
			m.Set(rules.Character, id, now, "hp")
			continue
		}
		npc := m.NPC(id)
		was, _, _ := m.health(id)
		m.Set(rules.NPC, id, now, "hp_current")
		dead := slices.Contains(npc.Tags, "dead")
		if now == 0 && !dead {
			m.AddTag(rules.NPC, id, "dead")
		} else if now > was && dead {
			m.RemoveTag(rules.NPC, id, "dead")
		}
	}
}

func (m *moveTurn) describeDamage(l changeLine, heals bool, final int) {
	from, all := l.text("source_label"), names(&m.Scene)
	if l.text("source_kind") == "world" {
		from = cmp.Or(from, "Окружение")
	} else {
		from = cmp.Or(all[l.text("source_id")], from)
	}
	to := cmp.Or(all[l.Target.ID], l.Target.Name)
	if heals {
		m.tell("%s → %s: исцеление %d", from, to, final)
		return
	}
	part, note := "1.0", ""
	if rules.Bool(l.Payload["half_damage"]) {
		part, note = "0.5", " (половина)"
	}
	m.tell("%s → %s: %d − броня %d × %s = %d%s", from, to,
		rules.Int(l.Payload["total_raw"]), rules.Int(l.Payload["armor_applied"]), part, final, note)
}

// ── готовые кубики ──────────────────────────────────────────────────────────

// damageOptions — кубик урона и оружие каждого персонажа, чтобы не вписывать их руками.
func damageOptions(scene *rules.Scene) []map[string]any {
	out := []map[string]any{}
	for _, hero := range scene.Characters {
		die := damageDie(hero.Data)
		out = append(out, map[string]any{
			"kind": "character", "id": hero.ID, "name": hero.Name, "damage_expr": die, "label": hero.Name + " · " + die,
		})
		for _, box := range hero.Containers {
			for _, item := range box.Items {
				if w, ok := weaponOf(item, die); ok {
					out = append(out, map[string]any{
						"kind": "character_weapon", "id": hero.ID, "name": hero.Name, "weapon_id": item.ID, "weapon_name": item.Name,
						"damage_expr": w.expr, "piercing": w.piercing, "ignores_armor": w.ignoresArmor,
						"label": strings.Join([]string{hero.Name, item.Name, w.expr}, " · "),
					})
				}
			}
		}
	}
	return out
}

// damageDie — кубик урона: свой с листа, иначе кубик класса.
func damageDie(data map[string]any) string {
	own := cmp.Or(rules.Text(rules.Map(data["derived"])["damage_die"]), rules.Text(data["damage_die"]))
	if class := playbookOf(data); own == "" && class != nil {
		own = class.DamageDie
	}
	return cmp.Or(own, "d6")
}

type weapon struct {
	expr         string
	piercing     int
	ignoresArmor bool
}

// weaponOf: посчитанное в карточке (derived) важнее вписанного.
func weaponOf(item rules.Object, die string) (weapon, bool) {
	own, counted := rules.Map(item.Data["weapon"]), rules.Map(rules.Map(item.Data["derived"])["weapon"])
	if own == nil && counted == nil {
		return weapon{}, false
	}
	number := func(key string) int {
		value := counted[key]
		if value == nil {
			value = own[key]
		}
		if inner := rules.Map(value); inner != nil {
			value = cmp.Or[any](inner["bonus"], inner["value"])
		}
		return rules.Int(value)
	}
	w := weapon{
		expr:         cmp.Or(rules.Text(counted["damage_dice"]), rules.Text(own["damage_dice"]), die),
		piercing:     number("piercing"),
		ignoresArmor: rules.Bool(counted["ignores_armor"]) || slices.Contains(rules.IDs(own["mechanic_tags"]), "ignores-armor"),
	}
	if bonus := number("damage_bonus"); bonus != 0 {
		w.expr += fmt.Sprintf("%+d", bonus)
	}
	return w, true
}

// npcAttack — атака NPC. Без формулы урона бросать по ней нечего, такие пропускаются.
type npcAttack struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Damage      string   `json:"damage"`
	Range       []string `json:"range_tags"`
	Tags        []string `json:"attack_tags"`
	Description string   `json:"description"`
}

func attacksOf(npc *rules.Object) (out []npcAttack) {
	for i, item := range rules.List(npc.Data["attacks"]) {
		raw := rules.Map(item)
		a := npcAttack{
			Name: rules.Text(raw["name"]), Damage: cmp.Or(rules.Text(raw["damage_expr"]), rules.Text(raw["damage"])),
			Range: texts(raw["range_tags"]), Tags: texts(raw["attack_tags"]),
		}
		if a.Damage == "" {
			continue
		}
		a.ID = cmp.Or(rules.Text(raw["id"]), a.Name, fmt.Sprintf("atk_%d", i))
		a.Name = cmp.Or(a.Name, fmt.Sprintf("Атака %d", i+1))
		a.Description = a.Name + " — " + a.Damage
		if tags := append(slices.Clone(a.Range), a.Tags...); len(tags) > 0 {
			a.Description += " · " + strings.Join(tags, ", ")
		}
		out = append(out, a)
	}
	return out
}
