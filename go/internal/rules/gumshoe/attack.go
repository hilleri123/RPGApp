package gumshoe

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"rpg/internal/rules"
)

// Attack — «Атаковать»: кто, кого и чем, бросок на попадание, бросок урона, решение мастера.
type Attack struct {
	rules.NoDraft
	skills *Skills
}

const (
	attackSetup  = "gumshoe.attack.setup"
	attackRoll   = "gumshoe.attack.roll"
	attackDamage = "gumshoe.attack.damage"
	attackResult = "gumshoe.attack.result"

	done = "completed"
)

type (
	attackContext struct {
		SceneID string `json:"sceneId"`
		// AttackSkills — каким навыком бьют вблизи и стреляют: экран показывает его очки.
		AttackSkills map[string]string `json:"attack_skills"`
		Entry        attackEntry       `json:"entry"`
	}
	attackEntry struct {
		User string `json:"attackerUserId"`
		// Бьёт либо персонаж, либо NPC. AttackerName — имя того из них, кто бьёт.
		Character    string `json:"attackerCharacterId"`
		NPC          string `json:"attackerNpcId"`
		AttackerName string `json:"attackerCharacterName"`

		TargetNPC           string `json:"targetNpcId"`
		TargetNPCName       string `json:"targetNpcName"`
		TargetCharacter     string `json:"targetCharacterId"`
		TargetCharacterName string `json:"targetCharacterName"`

		// У персонажа — оружие из сумки, у NPC — одна из его атак.
		Weapon     string `json:"weaponItemId"`
		WeaponName string `json:"weaponName"`
		Attack     string `json:"attackName"`
		Mode       string `json:"weaponMode"`
		Skill      string `json:"skill_id"`
		Points     int    `json:"skill_points"`

		Seed string `json:"canvas_seed"`
		Dice []int  `json:"dice"`
		Hit  *bool  `json:"result_hit"`
		Text string `json:"result_text"`

		DamageSeed  string `json:"damage_seed"`
		DamageDice  []int  `json:"damage_rolls"`
		DamageFlat  int    `json:"damage_modifier"`
		DamageTotal int    `json:"damage_total"`
		DamageText  string `json:"damage_text"`
	}
)

func (Attack) Key() string { return "gumshoe.attack" }

// Visible: пока атака идёт, её видит бросающий, итог — ещё и мастер.
func (Attack) Visible(t *rules.Turn) []string {
	var c attackContext
	_ = t.LoadContext(&c)
	if t.Workflow.StageKey == attackResult || t.Workflow.Status == rules.Completed || c.Entry.User == "" {
		return rules.Uniq(t.Participants.GM, c.Entry.User)
	}
	return []string{c.Entry.User}
}

func (a Attack) Start(t *rules.Turn) error {
	c := attackContext{SceneID: t.Scene.ID, AttackSkills: a.skills.Attack, Entry: attackEntry{User: t.Actor}}
	// Мастер выберет нападающего сам, игрок бьёт своим персонажем.
	if !t.IsGM() {
		hero := t.CharacterOf(t.Actor)
		if hero == nil {
			return rules.Refuse("scene", "В этой сцене нет вашего персонажа")
		}
		c.Entry.Character = hero.ID
	}
	t.Begin(attackSetup, c)
	return nil
}

func (a Attack) Submit(t *rules.Turn) error {
	var c attackContext
	if err := t.LoadContext(&c); err != nil {
		return err
	}
	if t.Actor != c.Entry.User && !t.IsGM() {
		return rules.Refuse("", "Это чужая атака")
	}
	var err error
	switch t.Workflow.StageKey {
	case attackSetup:
		err = a.setup(t, &c.Entry)
	case attackRoll:
		err = a.roll(t, &c.Entry)
	case attackDamage:
		err = a.damage(t, &c.Entry)
	case attackResult:
		if err = t.OnlyGM("Закрыть атаку"); err == nil {
			a.apply(t, &c.Entry)
			t.Finish(done)
		}
	default:
		err = rules.ErrStage
	}
	if err == nil {
		t.SaveContext(c)
	}
	return err
}

func (a Attack) setup(t *rules.Turn, e *attackEntry) error {
	var in struct {
		Character       string `json:"attacker_character_id"`
		NPC             string `json:"attacker_npc_id"`
		TargetNPC       string `json:"target_npc_id"`
		TargetCharacter string `json:"target_character_id"`
		Weapon          string `json:"weapon_item_id"`
		Attack          string `json:"attack_name"`
		Mode            string `json:"weapon_mode"`
		Points          int    `json:"skill_points"`
	}
	if err := t.ReadInput(&in); err != nil {
		return err
	}
	if in.Mode != melee && in.Mode != ranged {
		return rules.Refuse("weapon_mode", "Выберите, ближний это бой или дальний")
	}
	if in.Points < 0 {
		return rules.Refuse("skill_points", "Нельзя потратить меньше нуля очков")
	}

	if t.IsGM() {
		if in.NPC == "" && in.Character == "" {
			return rules.Refuse("attacker_character_id", "Выберите, кто атакует")
		}
		e.NPC, e.Character = in.NPC, ""
		if in.NPC == "" {
			e.Character = in.Character
		}
	}
	by := e.attacker(t)
	if by == nil {
		return rules.Refuse("attacker_character_id", "Нападающего нет в этой сцене")
	}
	e.AttackerName = by.Name

	if in.TargetNPC == "" && in.TargetCharacter == "" {
		return rules.Refuse("target_npc_id", "Выберите цель")
	}
	if in.TargetNPC == "" && !t.IsGM() {
		return rules.Refuse("target_character_id", "Игрок может атаковать только NPC")
	}
	e.TargetNPC, e.TargetNPCName, e.TargetCharacter, e.TargetCharacterName = in.TargetNPC, "", "", ""
	if in.TargetNPC == "" {
		e.TargetCharacter = in.TargetCharacter
	}
	_, to := e.target(t)
	switch {
	case to == nil:
		return rules.Refuse("target_npc_id", "Цели нет в этой сцене")
	case e.TargetNPC != "":
		e.TargetNPCName = to.Name
	default:
		e.TargetCharacterName = to.Name
	}

	e.Weapon, e.WeaponName, e.Attack, e.Mode = "", "", "", in.Mode
	if e.NPC != "" {
		e.Attack = in.Attack
	} else {
		e.Weapon = in.Weapon
	}
	with, err := e.weapon(t)
	if err != nil {
		return err
	}
	e.Skill = with.skill
	if e.NPC == "" {
		e.WeaponName, e.Skill = with.name, a.skills.Attack[e.Mode]
	}
	if have := max(0, points(by, e.Skill)); in.Points > have {
		return rules.Refuse("skill_points", "%s: осталось %d, а потратить хотят %d", a.skills.title(e.Skill), have, in.Points)
	}
	e.Points = in.Points
	t.Workflow.StageKey = attackRoll
	return nil
}

// attacker — кто бьёт.
func (e *attackEntry) attacker(t *rules.Turn) *rules.Object {
	if e.NPC != "" {
		return t.NPC(e.NPC)
	}
	return t.Character(e.Character)
}

func (e *attackEntry) target(t *rules.Turn) (rules.Kind, *rules.Object) {
	if e.TargetNPC != "" {
		return rules.NPC, t.NPC(e.TargetNPC)
	}
	return rules.Character, t.Character(e.TargetCharacter)
}

func (e *attackEntry) targetName() string {
	return cmp.Or(e.TargetNPCName, e.TargetCharacterName, "цель")
}

type hitting struct {
	name, skill string
	damage      rules.Formula
}

// weapon — чем бьют: вещь персонажа или атака NPC.
func (e *attackEntry) weapon(t *rules.Turn) (with hitting, err error) {
	by, formula := e.attacker(t), ""
	if by == nil {
		return with, rules.Refuse("attacker_character_id", "Нападающего нет в этой сцене")
	}
	if e.NPC != "" {
		for _, item := range rules.List(by.Data["attacks"]) {
			if attack := rules.Map(item); e.Attack != "" && attack["name"] == e.Attack {
				with.name, with.skill, formula = e.Attack, rules.Text(attack["attack_skill"]), rules.Text(attack["attack_dmg"])
			}
		}
		if with.name == "" {
			return with, rules.Refuse("attack_name", "Выберите атаку NPC")
		}
	} else {
		item := carried(by, e.Weapon)
		if item == nil {
			return with, rules.Refuse("weapon_item_id", "Этого оружия у персонажа нет")
		}
		blade := rules.Map(item.Data["weapon"])
		if blade == nil {
			return with, rules.Refuse("weapon_item_id", "«%s» — не оружие", item.Name)
		}
		with.name, formula = item.Name, rules.Text(blade["damage"])
	}
	damage, ok := rules.ParseFormula(formula)
	if !ok {
		return with, rules.Refuse("weapon_item_id", "Не понимаю урон «%s». Поправьте его в карточке, например 1d6+1", formula)
	}
	with.damage = damage
	return with, nil
}

func carried(who *rules.Object, id string) *rules.Object {
	for _, box := range who.Containers {
		for i := range box.Items {
			if box.Items[i].ID == id {
				return &box.Items[i]
			}
		}
	}
	return nil
}

func (a Attack) roll(t *rules.Turn, e *attackEntry) error {
	seed := rules.Text(t.Input["canvas_seed"])
	if seed == "" {
		return rules.Refuse("canvas_seed", "Нарисуйте бросок")
	}
	_, to := e.target(t)
	if to == nil {
		return rules.Refuse("target_npc_id", "Цели больше нет в этой сцене")
	}
	roll, err := t.Roll("attack", seed, "1d6")
	if err != nil {
		return err
	}
	need := cmp.Or(to.Int("hitThreshold"), usualDifficulty)
	if e.TargetNPC == "" {
		need = usualDifficulty
		if own, ok := rules.ParseInt(to.Data["hit_difficulty"]); ok {
			need = own
		}
	}
	total := roll.Total + e.Points
	hit := total >= need
	e.Seed, e.Dice, e.Hit = seed, roll.Dice, &hit
	outcome := "попадание"
	if hit {
		e.Text = fmt.Sprintf("Попадание по %s: %d (≥ %d)", e.targetName(), total, need)
		t.Workflow.StageKey = attackDamage
	} else {
		outcome = "промах"
		e.Text = fmt.Sprintf("Промах по %s: %d (< %d)", e.targetName(), total, need)
		t.Workflow.StageKey = attackResult
	}
	e.log(t, roll, "Атака", "1d6", seed, outcome, total)
	return nil
}

func (a Attack) damage(t *rules.Turn, e *attackEntry) error {
	seed := rules.Text(t.Input["damage_seed"])
	if seed == "" {
		return rules.Refuse("damage_seed", "Нарисуйте бросок")
	}
	with, err := e.weapon(t)
	if err != nil {
		return err
	}
	_, to := e.target(t)
	if to == nil {
		return rules.Refuse("target_npc_id", "Цели больше нет в этой сцене")
	}
	var roll rules.Roll
	if with.damage.Dice != "" {
		if roll, err = t.Roll("damage", seed, with.damage.Dice); err != nil {
			return err
		}
	}
	raw := max(0, roll.Total+with.damage.Flat)
	armor := e.armor(to)
	e.DamageSeed, e.DamageDice, e.DamageFlat, e.DamageTotal = seed, roll.Dice, 0, max(0, raw-armor)

	shown := []string{}
	for _, d := range roll.Dice {
		shown = append(shown, fmt.Sprint(d))
	}
	text := ""
	if len(shown) > 0 {
		text = "[" + strings.Join(shown, ", ") + "]"
		if e.DamageFlat = with.damage.Flat; e.DamageFlat != 0 {
			text += fmt.Sprintf(" %+d", e.DamageFlat)
		}
	}
	text = fmt.Sprintf("Урон: %s = %d", text, raw)
	if armor > 0 {
		text += fmt.Sprintf(" − броня %d", armor)
	}
	before := points(to, health)
	after := before - e.DamageTotal
	text += fmt.Sprintf(" → %d | HP %s: %d → %d", e.DamageTotal, e.targetName(), before, after)
	if after <= 0 {
		text += " — цель повержена!"
	}
	e.DamageText = text
	if with.damage.Dice != "" {
		e.log(t, roll, "Урон", with.damage.Dice, seed, "", e.DamageTotal)
	}
	t.Workflow.StageKey = attackResult
	return nil
}

// armor — сколько урона примет на себя броня цели. Персонажу помогает лучшая из тех, что от такого удара спасают.
func (e *attackEntry) armor(to *rules.Object) int {
	if e.TargetNPC != "" {
		return max(0, to.Int("armor"))
	}
	best := 0
	for _, box := range to.Containers {
		for _, item := range box.Items {
			worn := rules.Map(item.Data["armor"])
			against := rules.IDs(worn["vs"])
			if slices.Contains(against, all) || slices.Contains(against, e.Mode) {
				best = max(best, rules.Int(worn["rating"]))
			}
		}
	}
	return best
}

func (e *attackEntry) log(t *rules.Turn, roll rules.Roll, what, expression, seed, outcome string, total int) {
	meta := map[string]any{"expression": expression, "seed_hash": cmp.Or(roll.Gesture, roll.SeedHash)}
	if e.Character != "" {
		meta["character_id"] = e.Character
	}
	t.LogRoll(roll, rules.RollLog{
		Title: fmt.Sprintf("%s: %s → %s", what, e.AttackerName, e.targetName()), Kind: "gumshoe.attack",
		Seed: seed, Outcome: outcome, Total: total, Meta: meta,
	})
}

// apply тратит очки навыка и снимает здоровье. Делается в конце: до этого мастер может отменить ход.
func (a Attack) apply(t *rules.Turn, e *attackEntry) {
	by := rules.Character
	if e.NPC != "" {
		by = rules.NPC
	}
	spend(t, by, e.attacker(t), e.Skill, e.Points)
	kind, to := e.target(t)
	if to == nil || e.Hit == nil || !*e.Hit {
		return
	}
	add(t, kind, to, health, -e.DamageTotal)
	if kind == rules.NPC && points(to, health) <= 0 && !slices.Contains(to.Tags, "dead") {
		t.AddTag(kind, to.ID, "dead")
	}
}
