package dungeonworld

import (
	"encoding/json"
	"maps"
	"slices"

	"rpg/internal/rules"
)

// «Совершить ход» идёт по стадиям. До броска и после него человек работает с шагами внутри стадии.
const (
	moveSetup  = "perform_move.setup"
	moveBefore = "perform_move.pre_roll"
	moveRoll   = "perform_move.roll"
	moveAfter  = "perform_move.post_roll"
	moveResult = "perform_move.result"

	stepDeclare = "perform_move.declare"
	stepAid     = "perform_move.aid"
	stepChanges = "perform_move.change_manifest"
)

const (
	fullHit    = "hit_10_plus"
	partialHit = "hit_7_9"
	miss       = "miss_6_minus"
)

// ref — чей-то id. Пустой уходит экрану как null.
type ref string

func (r ref) MarshalJSON() ([]byte, error) {
	if r == "" {
		return []byte("null"), nil
	}
	return json.Marshal(string(r))
}

type (
	moveContext struct {
		SceneID string    `json:"scene_id"`
		Entry   moveEntry `json:"entry"`
	}
	moveEntry struct {
		User      string `json:"actor_user_id"`
		ActorKind string `json:"actor_kind"`
		Hero      ref    `json:"actor_character_id"`

		TargetKind string `json:"target_kind"`
		TargetHero ref    `json:"target_character_id"`
		TargetNPC  ref    `json:"target_npc_id"`

		// Сам NPC ходов не делает, но бывает их поводом: его атака заставляет персонажа уклоняться.
		SourceNPC  ref        `json:"source_npc_id"`
		SourceName string     `json:"source_npc_name"`
		Attack     *npcAttack `json:"npc_attack"`

		Moves   []moveRef `json:"moves"`
		Roll    moveDice  `json:"roll"`
		Aid     moveAid   `json:"aid"`
		Resolve struct {
			Effects []moveEffect `json:"effects"`
			Lines   []string     `json:"log_lines"`
		} `json:"resolve"`
		Skills []Skill `json:"skills"`

		// Bonus — сумма выбранных forward и ongoing.
		Bonus int `json:"resource_bonus_total"`

		SpellEntry   string `json:"cast_spell_entry_id"`
		Spell        string `json:"cast_spell_id"`
		SpellTitle   string `json:"cast_spell_title"`
		ForgetsSpell bool   `json:"unprepare_cast_spell"`

		// Complication — «косяк»: что пошло не так, словами мастера.
		Complication string `json:"gm_complication"`
	}
	moveRef struct {
		ID    string `json:"id"`
		Title string `json:"title"`
		Kind  string `json:"kind"`
	}
	moveDice struct {
		Required bool     `json:"required"`
		Stat     string   `json:"stat_id"`
		Value    int      `json:"stat_value"`
		Modifier int      `json:"base_modifier"`
		Local    int      `json:"local_bonus"`
		Aid      int      `json:"aid_bonus"`
		Spend    []string `json:"temp_bonus_ids"`

		Seed     string `json:"roll_seed"`
		Dice     []int  `json:"dice"`
		Sides    []int  `json:"dice_sides"`
		Appetite bool   `json:"appetite_complication"`
		Total    int    `json:"total"`
		Outcome  ref    `json:"outcome"`
		Text     string `json:"result_text"`
	}
	moveAid struct {
		Requested bool  `json:"requested"`
		User      ref   `json:"helper_user_id"`
		Hero      ref   `json:"helper_character_id"`
		Accepted  *bool `json:"accepted"`
		Bonus     int   `json:"bonus_amount"`
	}
	moveEffect struct {
		Kind    string         `json:"kind"`
		Payload map[string]any `json:"payload"`
		Applied bool           `json:"applied"`
		Text    string         `json:"text"`
	}
)

func (r moveDice) done() bool { return len(r.Dice) >= 2 }

// moveTurn — шаг хода вместе с его памятью.
type moveTurn struct {
	*rules.Turn
	c moveContext
	e *moveEntry
}

func newMove(t *rules.Turn) *moveTurn {
	m := &moveTurn{Turn: t}
	m.e = &m.c.Entry
	m.c.SceneID = t.Scene.ID
	m.e.User, m.e.ActorKind, m.e.TargetKind = t.Actor, "character", "none"
	m.e.Roll.Required, m.e.ForgetsSpell = true, true
	return m
}

func loadMove(t *rules.Turn) (*moveTurn, error) {
	m := newMove(t)
	return m, t.LoadContext(&m.c)
}

func (m *moveTurn) save() { m.SaveContext(m.c) }

func (m *moveTurn) hero() *rules.Object { return m.Character(string(m.e.Hero)) }

// drives — ход ведут тот, кто его делает, и мастер.
func (m *moveTurn) drives() bool { return m.IsGM() || m.Actor == m.e.User }

// ── черновики шагов ─────────────────────────────────────────────────────────

func (m *moveTurn) draft(step string, into any) error {
	saved := rules.Map(m.Workflow.StageData["stages"])[step]
	if saved == nil {
		return nil
	}
	return rules.Decode(saved, into)
}

func (m *moveTurn) saveDraft(step string, value any) {
	stages := maps.Clone(rules.Map(m.Workflow.StageData["stages"]))
	if stages == nil {
		stages = map[string]any{}
	}
	stages[step] = value
	m.Stage("stages", stages)
}

// ── шаги внутри стадии ──────────────────────────────────────────────────────

type moveStep struct{ Key, Title string }

var moveSteps = []moveStep{
	{stepDeclare, "Ход"}, {stepAid, "Помощь"}, {moveRoll, "Бросок"}, {stepChanges, "Заявка"}, {moveResult, "Итог"},
}

func stepIndex(key string) int {
	return slices.IndexFunc(moveSteps, func(s moveStep) bool { return s.Key == key })
}

// stepsOf — шаги одной стадии.
func stepsOf(stage string) []string {
	switch stage {
	case moveBefore:
		return []string{stepDeclare, stepAid}
	case moveAfter:
		return []string{stepChanges}
	}
	return []string{stage}
}

type wizardStep struct {
	Key      string `json:"key"`
	Title    string `json:"label"`
	Status   string `json:"status"`
	ReadOnly bool   `json:"readonly"`
	Disabled bool   `json:"disabled"`
	Frozen   bool   `json:"frozen"`
	Editable bool   `json:"editable"`
}

func (m *moveTurn) wizard() (current, furthest string) {
	saved := rules.Map(m.Workflow.StageData["wizard"])
	return rules.Text(saved["currentKey"]), rules.Text(saved["furthestKey"])
}

// open ставит человека на шаг. До пройденных раньше шагов той же стадии он может вернуться.
func (m *moveTurn) open(stage, step string) {
	_, furthest := m.wizard()
	if stepIndex(step) > stepIndex(furthest) {
		furthest = step
	}
	steps := []wizardStep{}
	for _, key := range stepsOf(stage) {
		s := wizardStep{Key: key, Title: moveSteps[stepIndex(key)].Title, Status: "done", Editable: stage != moveResult}
		if stepIndex(key) > stepIndex(furthest) {
			s.Status, s.ReadOnly, s.Disabled, s.Editable = "pending", true, true, false
		} else if key == step {
			s.Status = "current"
		}
		steps = append(steps, s)
	}
	frozen := ref("")
	if m.e.Roll.done() {
		frozen = stepAid
	}
	m.Workflow.StageKey = stage
	m.Stage("wizard", map[string]any{
		"phase": stage, "steps": steps, "currentKey": step, "furthestKey": furthest,
		"frozenThrough": frozen, "rollFrozen": m.e.Roll.done(),
	})
}

// step — с каким шагом работает человек. Экран присылает его сам, иначе это текущий.
func (m *moveTurn) step() string {
	current, _ := m.wizard()
	if sent := rules.Text(m.Input["_stageKey"]); sent != "" && sent != m.Workflow.StageKey {
		return sent
	}
	if current == "" {
		return m.Workflow.StageKey
	}
	return current
}

// reached — шаг относится к нынешней стадии, и до него уже дошли.
func (m *moveTurn) reached(step string) bool {
	_, furthest := m.wizard()
	return slices.Contains(stepsOf(m.Workflow.StageKey), step) && stepIndex(step) <= stepIndex(furthest)
}
