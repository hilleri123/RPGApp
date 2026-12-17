package dungeonworld

import (
	"cmp"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"rpg/internal/rules"
)

// Всё, что решают до броска: кто ходит, какой ход, чем усилить и кто поможет.

// setup — мастер выбирает персонажа, NPC-повод и цель.
func (m *moveTurn) setup() error {
	if !m.IsGM() {
		return rules.Refuse("", "Выбор персонажа делает мастер")
	}
	id := func(key string) string { return rules.Text(m.Input[key]) }
	if id("actor_npc_id") != "" {
		return rules.Refuse("actor_npc_id", "NPC не выполняет ход: выберите персонажа, а NPC укажите источником")
	}
	if npc := m.NPC(id("source_npc_id")); npc != nil {
		m.e.SourceNPC, m.e.SourceName = ref(npc.ID), npc.Name
		if wanted := id("source_attack_id"); wanted != "" {
			attacks := attacksOf(npc)
			i := slices.IndexFunc(attacks, func(a npcAttack) bool { return a.ID == wanted })
			if i < 0 {
				return rules.Refuse("source_attack_id", "У этого NPC нет такой атаки")
			}
			m.e.Attack = &attacks[i]
		}
	} else if id("source_npc_id") != "" {
		return rules.Refuse("source_npc_id", "NPC не найден в сцене")
	}

	hero := m.Character(id("actor_character_id"))
	if hero == nil {
		return rules.Refuse("actor_character_id", "Выберите персонажа из этой сцены")
	}
	if m.PlayerOf(hero.ID) == "" {
		return rules.Refuse("actor_character_id", "За персонажа %s никто не играет", hero.Name)
	}
	if target := id("target_character_id"); target != "" {
		if m.Character(target) == nil {
			return rules.Refuse("target_character_id", "Цели нет в этой сцене")
		}
		m.e.TargetKind, m.e.TargetHero = "character", ref(target)
	} else if target := id("target_npc_id"); target != "" {
		if m.NPC(target) == nil {
			return rules.Refuse("target_npc_id", "Цели нет в этой сцене")
		}
		m.e.TargetKind, m.e.TargetNPC = "npc", ref(target)
	}
	m.choose(hero)
	return nil
}

// choose отдаёт ход персонажу и открывает выбор хода.
func (m *moveTurn) choose(hero *rules.Object) {
	m.e.Hero, m.e.User = ref(hero.ID), m.PlayerOf(hero.ID)
	m.saveDraft(stepDeclare, declaration{})
	m.Stage("moves", offeredMoves(hero.Data, sceneMode(&m.Scene)))
	m.Stage("sceneContextTags", []string{sceneMode(&m.Scene)})
	m.Stage("preparedSpells", spellsToCast(hero.Data))
	m.open(moveBefore, stepDeclare)
}

// ── какие ходы доступны ─────────────────────────────────────────────────────

// movesOf — ходы персонажа вместе с базовыми: тексты, переписанные на листе, уже на месте.
func movesOf(data map[string]any) []Move {
	taken := rules.IDs(data["moves"])
	if class := playbookOf(data); class != nil {
		taken = append(taken, class.Starting...)
	}
	for _, m := range moveList {
		if m.Kind == "basic" {
			taken = append(taken, m.ID)
		}
	}
	own := map[string]Move{}
	for _, item := range rules.List(data["custom_moves"]) {
		var c CustomMove
		if rules.Decode(item, &c) == nil && c.ID != "" {
			own[c.ID] = c.move()
		}
	}
	overrides := rules.Map(data["move_overrides"])
	out := []Move{}
	for _, id := range rules.Uniq(taken...) {
		if move, ok := own[id]; ok {
			out = append(out, move)
		} else if book := moveByID[id]; book != nil {
			out = append(out, book.rewritten(rules.Map(overrides[id])))
		}
	}
	slices.SortStableFunc(out, func(a, b Move) int {
		rank := map[string]int{"basic": -1}
		return cmp.Or(rank[a.Kind]-rank[b.Kind], strings.Compare(a.Title, b.Title))
	})
	return out
}

func (c CustomMove) move() Move {
	return Move{
		ID: c.ID, Title: c.Title, Kind: "custom", Tags: append([]string{"custom"}, c.Tags...), Stats: c.Stats,
		Summary: c.Summary, Trigger: c.Trigger, Effect: c.Effect,
		Effect10: c.Effect10, Effect7: c.Effect7, Effect6: c.Effect6, Grants: c.Grants,
	}
}

// rewritten — ход с текстами, которые переписали на листе персонажа.
func (m Move) rewritten(texts map[string]any) Move {
	for key, field := range map[string]*string{
		"title": &m.Title, "summary": &m.Summary, "trigger": &m.Trigger, "effect": &m.Effect,
		"effect_10_plus": &m.Effect10, "effect_7_9": &m.Effect7, "effect_6_minus": &m.Effect6,
	} {
		if own, _ := texts[key].(string); own != "" {
			*field = own
		}
	}
	return m
}

// offeredMoves — ходы, которые персонаж может сделать сейчас. Расовые работают сами, их не объявляют.
func offeredMoves(data map[string]any, mode string) []Move {
	all := movesOf(data)
	has := func(id string) bool { return slices.ContainsFunc(all, func(m Move) bool { return m.ID == id }) }
	return slices.DeleteFunc(slices.Clone(all), func(m Move) bool {
		where := m.Condition.Context
		if len(where) == 0 && m.Kind == "class" && len(m.Stats) > 0 {
			where = []string{"action"}
		}
		return m.Kind == "race" ||
			len(where) > 0 && !slices.Contains(where, mode) ||
			slices.Contains(m.Condition.Forbidden, mode) ||
			slices.ContainsFunc(m.Condition.Moves, func(id string) bool { return !has(id) }) ||
			slices.ContainsFunc(m.Condition.Resource, func(spec string) bool { return resourceSum(data, spec) <= 0 })
	})
}

// castable — подготовленное заклинание в списке «что колдуем».
type castable struct {
	spellEntry
	Notes string `json:"notes"`
}

func spellsToCast(data map[string]any) []castable {
	notes := map[string]string{}
	for _, item := range rules.List(rules.Map(data["spellcasting"])["spells"]) {
		raw := rules.Map(item)
		notes[rules.Text(raw["id"])], _ = raw["notes"].(string)
	}
	out := []castable{}
	for _, s := range spellsOf(data) {
		if s.Prepared || s.Free {
			s.Prepared = true
			out = append(out, castable{s, notes[s.ID]})
		}
	}
	slices.SortStableFunc(out, func(a, b castable) int {
		rank := func(s castable) int {
			if s.IsCantrip {
				return 0
			}
			return 1
		}
		return cmp.Or(rank(a)-rank(b), a.Level-b.Level, strings.Compare(a.Title, b.Title))
	})
	return out
}

// ── объявление хода ─────────────────────────────────────────────────────────

type declaration struct {
	Moves      []string `json:"move_ids"`
	First      string   `json:"move_id"`
	Stat       string   `json:"stat_id"`
	Local      int      `json:"local_bonus"`
	Spend      []string `json:"consume_bonus_ids"`
	SpellEntry string   `json:"cast_spell_entry_id"`
	Spell      string   `json:"cast_spell_id"`
	SpellTitle string   `json:"cast_spell_title"`
}

// editDeclaration сохраняет черновик. Присылают только то, что поменяли.
func (m *moveTurn) editDeclaration() error {
	var was, now declaration
	if err := cmp.Or(m.draft(stepDeclare, &was), m.draft(stepDeclare, &now)); err != nil {
		return err
	}
	if err := m.ReadInput(&now); err != nil {
		return err
	}
	if m.Input["move_ids"] != nil && m.Input["stat_id"] == nil {
		// Другой ход — другая характеристика.
		now.Stat = ""
	}
	if err := m.declare(&now); err != nil {
		return err
	}
	m.saveDraft(stepDeclare, now)
	if !reflect.DeepEqual(was, now) {
		// Помощь предлагали к прежнему ходу.
		m.e.Aid, m.e.Roll.Aid = moveAid{}, 0
		m.saveDraft(stepAid, map[string]any{})
		m.open(moveBefore, stepDeclare)
	}
	return nil
}

func (m *moveTurn) submitDeclaration() error {
	var d declaration
	if err := m.ReadInput(&d); err != nil {
		return err
	}
	if len(d.Moves) == 0 {
		return rules.Refuse("move_ids", "Выберите ход")
	}
	asked := d.Stat
	if err := m.declare(&d); err != nil {
		return err
	}
	if m.e.Roll.Required && d.Stat == "" {
		if asked == "" {
			return rules.Refuse("stat_id", "Выберите характеристику для броска")
		}
		return rules.Refuse("stat_id", "Этот ход не бросают от характеристики «%s»", asked)
	}
	m.saveDraft(stepDeclare, d)
	m.open(moveBefore, stepAid)
	return nil
}

// declare переносит объявленное в ход. Характеристику, которая ходу не подходит, снимает.
func (m *moveTurn) declare(d *declaration) error {
	hero := m.hero()
	if hero == nil {
		return rules.Refuse("actor", "Персонажа нет в этой сцене")
	}
	offered := offeredMoves(hero.Data, sceneMode(&m.Scene))
	d.Moves, d.First = rules.Uniq(d.Moves...), ""
	m.e.Moves = []moveRef{}
	stats, casts := []string{}, false
	for _, id := range d.Moves {
		i := slices.IndexFunc(offered, func(o Move) bool { return o.ID == id })
		if i < 0 {
			return rules.Refuse("move_ids", "Этот ход персонажу сейчас недоступен: %s", id)
		}
		move := offered[i]
		m.e.Moves = append(m.e.Moves, moveRef{move.ID, move.Title, move.Kind})
		stats, casts = append(stats, move.Stats...), casts || move.CastsSpell
	}
	if len(d.Moves) > 0 {
		d.First = d.Moves[0]
	}
	stats = rules.Uniq(stats...)
	if len(stats) == 1 && d.Stat == "" {
		d.Stat = stats[0]
	} else if !slices.Contains(stats, d.Stat) {
		d.Stat = ""
	}

	r := &m.e.Roll
	r.Required, r.Local, r.Spend = len(stats) > 0, d.Local, d.Spend
	r.Stat, r.Value, r.Modifier = d.Stat, 0, 0
	if d.Stat != "" {
		r.Value = rules.Int(rules.Map(hero.Data["stats"])[d.Stat])
		r.Modifier = rules.Int(rules.Map(hero.Data["stat_modifiers"])[d.Stat])
	}
	m.e.Bonus = 0
	for _, b := range rollBonuses(hero.Data) {
		if slices.Contains(d.Spend, b.ID) {
			m.e.Bonus += b.Amount
		}
	}
	if !casts {
		d.SpellEntry, d.Spell, d.SpellTitle = "", "", ""
	}
	m.e.SpellEntry, m.e.Spell, m.e.SpellTitle = d.SpellEntry, d.Spell, d.SpellTitle
	return nil
}

// ── помощь ──────────────────────────────────────────────────────────────────

func (m *moveTurn) submitAid() error {
	if len(m.e.Moves) == 0 {
		return rules.Refuse("move_ids", "Сначала выберите ход")
	}
	var asked struct {
		Wanted bool  `json:"request_aid"`
		Helper ref   `json:"helper_character_id"`
		Accept *bool `json:"accept"`
	}
	if err := m.ReadInput(&asked); err != nil {
		return err
	}
	m.e.Aid = moveAid{Requested: asked.Wanted}
	if !asked.Wanted {
		asked.Helper, asked.Accept = "", nil
	} else {
		helper := m.Character(string(asked.Helper))
		if helper == nil {
			return rules.Refuse("helper_character_id", "Выберите помощника")
		}
		user := m.PlayerOf(helper.ID)
		if user == "" {
			return rules.Refuse("helper_character_id", "За персонажа %s никто не играет", helper.Name)
		}
		agreed := asked.Accept != nil && *asked.Accept
		asked.Accept = &agreed
		m.e.Aid.User, m.e.Aid.Hero, m.e.Aid.Accepted = ref(user), ref(helper.ID), &agreed
		if agreed {
			m.e.Aid.Bonus = 1
		}
	}
	m.e.Roll.Aid = m.e.Aid.Bonus
	m.saveDraft(stepAid, asked)
	if !m.e.Roll.Required {
		return m.openChanges()
	}
	m.Stage("rollSpec", m.rollSpec())
	m.open(moveRoll, moveRoll)
	return nil
}

// rollSpec — что показать над кубиками.
func (m *moveTurn) rollSpec() map[string]any {
	r, modifiers := m.e.Roll, []map[string]any{}
	add := func(id, label string, value int) {
		modifiers = append(modifiers, map[string]any{"id": id, "label": label, "value": value})
	}
	add("stat", fmt.Sprintf("%s (%d)", strings.ToUpper(r.Stat), r.Value), r.Modifier)
	if r.Local != 0 {
		add("local", "Местный бонус", r.Local)
	}
	if r.Aid != 0 {
		add("aid", "Помощь", r.Aid)
	}
	if m.e.Bonus != 0 {
		add("resources", "Бонусы", m.e.Bonus)
	}
	return map[string]any{"expression": "2d6", "modifiers": modifiers, "interpreter": "pbta_2d6", "layout": "combined"}
}
