package gumshoe

import (
	"fmt"
	"slices"

	"rpg/internal/rules"
)

// Contest — «Состязание»: двое бросают один навык раунд за раундом, пока мастер не назовёт победителя.
type Contest struct {
	rules.NoDraft
	skills *Skills
}

const (
	contestSetup  = "gumshoe.contest.setup"
	contestSpend  = "gumshoe.contest.spend"
	contestRoll   = "gumshoe.contest.roll"
	contestResult = "gumshoe.contest.result"
)

type (
	contestContext struct {
		SceneID string       `json:"sceneId"`
		Entry   contestEntry `json:"entry"`
		Skills  []Skill      `json:"skills"`
		Groups  []Group      `json:"skillGroups"`
	}
	contestEntry struct {
		Skill  string  `json:"skill_id"`
		A      side    `json:"side_a"`
		B      side    `json:"side_b"`
		Round  int     `json:"current_round"`
		Rounds []round `json:"rounds"`
		// Winner — a, b или draw.
		Winner string `json:"final_winner"`
	}
	// side — сторона: персонаж, NPC или никто. За никого и за NPC бросает мастер.
	side struct {
		Character string `json:"characterId"`
		NPC       string `json:"npcId"`
		Name      string `json:"name"`
		// User — кто за неё решает. Пусто — мастер.
		User       string `json:"userId"`
		Points     int    `json:"skill_points"`
		Ready      bool   `json:"points_set"`
		Seed       string `json:"canvas_seed"`
		Dice       []int  `json:"dice"`
		Total      *int   `json:"roll_total"`
		Difficulty int    `json:"difficulty"`
		Passed     *bool  `json:"passed"`
	}
	round struct {
		Number int    `json:"round_num"`
		Skill  string `json:"skill_id"`
		A      side   `json:"side_a"`
		B      side   `json:"side_b"`
		Winner string `json:"winner"`
		Text   string `json:"result_text"`
	}
)

func (Contest) Key() string { return "gumshoe.contest" }

func (Contest) Visible(t *rules.Turn) []string {
	var c contestContext
	_ = t.LoadContext(&c)
	return rules.Uniq(t.Participants.GM, c.Entry.A.User, c.Entry.B.User)
}

func (c Contest) Start(t *rules.Turn) error {
	if err := t.OnlyGM("Начать состязание"); err != nil {
		return err
	}
	t.Begin(contestSetup, contestContext{
		SceneID: t.Scene.ID, Skills: c.skills.List, Groups: c.skills.Groups,
		Entry: contestEntry{Round: 1, A: side{Difficulty: usualDifficulty}, B: side{Difficulty: usualDifficulty}},
	})
	return nil
}

func (c Contest) Submit(t *rules.Turn) error {
	var context contestContext
	if err := t.LoadContext(&context); err != nil {
		return err
	}
	e, err := &context.Entry, error(nil)
	switch t.Workflow.StageKey {
	case contestSetup:
		err = c.setup(t, e)
	case contestSpend:
		err = c.spend(t, e)
	case contestRoll:
		err = c.roll(t, e)
	case contestResult:
		err = c.result(t, e)
	default:
		err = rules.ErrStage
	}
	if err == nil {
		t.SaveContext(context)
	}
	return err
}

func (c Contest) setup(t *rules.Turn, e *contestEntry) error {
	if err := t.OnlyGM("Настроить состязание"); err != nil {
		return err
	}
	var in struct {
		Skill       string       `json:"skill_id"`
		CharacterA  string       `json:"side_a_character_id"`
		NPCA        string       `json:"side_a_npc_id"`
		DifficultyA rules.Number `json:"side_a_difficulty"`
		CharacterB  string       `json:"side_b_character_id"`
		NPCB        string       `json:"side_b_npc_id"`
		DifficultyB rules.Number `json:"side_b_difficulty"`
		Alone       bool         `json:"side_b_none"`
	}
	in.DifficultyA, in.DifficultyB = usualDifficulty, usualDifficulty
	if err := t.ReadInput(&in); err != nil {
		return err
	}
	if in.Skill == "" {
		return rules.Refuse("skill_id", "Выберите навык состязания")
	}
	*e = contestEntry{Skill: in.Skill, Round: 1, A: newSide(t, in.CharacterA, in.NPCA, int(in.DifficultyA))}
	if e.A.Name == "" {
		return rules.Refuse("side_a", "Выберите, кто на стороне A")
	}
	if in.Alone {
		e.B = side{Name: "—", Ready: true, Difficulty: int(in.DifficultyB)}
	} else if e.B = newSide(t, in.CharacterB, in.NPCB, int(in.DifficultyB)); e.B.Name == "" {
		return rules.Refuse("side_b", "Выберите, кто на стороне B, или «Никого»")
	}
	t.Workflow.StageKey = contestSpend
	return nil
}

// newSide — сторона состязания. Без имени — такого участника в сцене нет.
func newSide(t *rules.Turn, character, npc string, difficulty int) side {
	if character != "" {
		if hero := t.Character(character); hero != nil {
			return side{Character: hero.ID, Name: hero.Name, User: t.PlayerOf(hero.ID), Difficulty: difficulty}
		}
	} else if enemy := t.NPC(npc); enemy != nil {
		return side{NPC: enemy.ID, Name: enemy.Name, Difficulty: difficulty}
	}
	return side{}
}

func (s *side) nobody() bool { return s.Character == "" && s.NPC == "" }

func (s *side) object(t *rules.Turn) (rules.Kind, *rules.Object) {
	if s.NPC != "" {
		return rules.NPC, t.NPC(s.NPC)
	}
	return rules.Character, t.Character(s.Character)
}

// mine — сторона, которой сейчас распоряжается этот человек.
func (e *contestEntry) mine(t *rules.Turn, waiting func(*side) bool) *side {
	for _, s := range []*side{&e.A, &e.B} {
		if waiting(s) && (s.User == t.Actor || s.User == "" && t.IsGM()) {
			return s
		}
	}
	return nil
}

// spent — сколько очков сторона потратила в сыгранных раундах.
func (e *contestEntry) spent(s *side) int {
	total := 0
	for _, r := range e.Rounds {
		if s == &e.A {
			total += r.A.Points
		} else {
			total += r.B.Points
		}
	}
	return total
}

func (c Contest) spend(t *rules.Turn, e *contestEntry) error {
	s := e.mine(t, func(s *side) bool { return !s.Ready })
	if s == nil {
		return rules.Refuse("", "Вы в этом состязании не участвуете или уже указали очки")
	}
	n := rules.Int(t.Input["skill_points"])
	_, who := s.object(t)
	if have := max(0, points(who, e.Skill)-e.spent(s)); n < 0 || n > have {
		return rules.Refuse("skill_points", "%s: осталось %d", c.skills.title(e.Skill), have)
	}
	s.Points, s.Ready = n, true
	if e.A.Ready && e.B.Ready {
		t.Workflow.StageKey = contestRoll
	}
	return nil
}

func (c Contest) roll(t *rules.Turn, e *contestEntry) error {
	s := e.mine(t, func(s *side) bool { return s.Total == nil })
	if s == nil {
		return rules.Refuse("", "Сейчас бросаете не вы")
	}
	seed := rules.Text(t.Input["canvas_seed"])
	if seed == "" {
		return rules.Refuse("canvas_seed", "Нарисуйте бросок")
	}
	roll, err := t.Roll("contest", seed, "1d6")
	if err != nil {
		return err
	}
	total := roll.Total + s.Points
	passed := total >= s.Difficulty
	s.Seed, s.Dice, s.Total, s.Passed = seed, roll.Dice, &total, &passed
	if e.A.Total != nil && e.B.Total != nil {
		t.Workflow.StageKey = contestResult
	}
	return nil
}

func (c Contest) result(t *rules.Turn, e *contestEntry) error {
	if err := t.OnlyGM("Подвести итог состязания"); err != nil {
		return err
	}
	verdicts := map[string]string{"a": e.A.Name, "b": e.B.Name, "draw": "Ничья"}
	winner, final := rules.Text(t.Input["round_winner"]), rules.Text(t.Input["final_winner"])
	if verdicts[winner] == "" {
		return rules.Refuse("round_winner", "Выберите победителя раунда")
	}
	if final != "" && verdicts[final] == "" {
		return rules.Refuse("final_winner", "Выберите победителя состязания")
	}
	next := rules.Text(t.Input["action"])
	if next != "finish" && next != "next_round" {
		return rules.Refuse("action", "Выберите, что дальше: ещё раунд или конец")
	}

	played := round{Number: e.Round, Skill: e.Skill, A: e.A, B: e.B}
	if winner != "draw" {
		played.Winner = winner
	}
	played.Text = fmt.Sprintf("Раунд %d: %s vs %s — победитель: %s", e.Round, e.A.score(), e.B.score(), verdicts[winner])
	e.Rounds = append(slices.Clone(e.Rounds), played)
	// Броски скрыты, пока не бросят оба, поэтому в журнал раунд попадает целиком.
	t.Log(c.skills.title(e.Skill)+". "+played.Text, "contest")

	if next == "next_round" {
		e.A, e.B = e.A.fresh(), e.B.fresh()
		e.Round++
		t.Workflow.StageKey = contestSpend
		return nil
	}
	if e.Winner = final; final == "" {
		e.Winner = played.Winner
	}
	for _, s := range []*side{&e.A, &e.B} {
		kind, who := s.object(t)
		spend(t, kind, who, e.Skill, e.spent(s))
	}
	t.Finish(done)
	return nil
}

func (s *side) score() string {
	die, total := 0, 0
	if len(s.Dice) > 0 {
		die = s.Dice[0]
	}
	if s.Total != nil {
		total = *s.Total
	}
	return fmt.Sprintf("%s %d (%d pts + %d)", s.Name, total, s.Points, die)
}

// fresh — та же сторона перед новым раундом.
func (s *side) fresh() side {
	return side{Character: s.Character, NPC: s.NPC, Name: s.Name, User: s.User, Difficulty: s.Difficulty, Ready: s.nobody()}
}
