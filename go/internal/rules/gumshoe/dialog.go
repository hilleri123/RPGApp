package gumshoe

import (
	"slices"

	"rpg/internal/rules"
)

// Dialog — «Разговор с НПС»: мастер просит у персонажей очки навыков за сведения, игроки соглашаются или нет.
type Dialog struct {
	rules.NoDraft
	skills *Skills
}

const (
	dialogSelect  = "gumshoe.npc_dialog.select_participants"
	dialogTalk    = "gumshoe.npc_dialog.dialog_loop"
	dialogConfirm = "gumshoe.npc_dialog.gm_confirm_spend"
	dialogResult  = "gumshoe.npc_dialog.result"
)

type (
	dialogContext struct {
		SceneID string         `json:"sceneId"`
		Entry   dialogEntry    `json:"entry"`
		Skills  map[string]any `json:"skills"`
	}
	dialogEntry struct {
		Characters []string `json:"character_ids"`
		NPCs       []string `json:"npc_ids"`
		Users      []string `json:"player_user_ids"`
		Spent      []paid   `json:"spend_records"`
		Finished   bool     `json:"finished"`
	}
	// paid — очки, которые персонаж отдал или которые у него просят.
	paid struct {
		Character string `json:"character_id"`
		Skill     string `json:"skill_name"`
		Cost      int    `json:"cost"`
		Note      string `json:"note"`
		Confirmed bool   `json:"confirmed"`
	}
)

func (Dialog) Key() string { return "gumshoe.npc_dialog" }

// Visible: пока игрок решает, мастеру смотреть не на что.
func (Dialog) Visible(t *rules.Turn) []string {
	var c dialogContext
	_ = t.LoadContext(&c)
	if t.Workflow.StageKey == dialogConfirm {
		return rules.Uniq(c.Entry.Users...)
	}
	return rules.Uniq(append([]string{t.Participants.GM}, c.Entry.Users...)...)
}

func (d Dialog) Start(t *rules.Turn) error {
	if err := t.OnlyGM("Начать разговор"); err != nil {
		return err
	}
	t.Begin(dialogSelect, dialogContext{SceneID: t.Scene.ID, Skills: d.skills.config()})
	return nil
}

func (d Dialog) Submit(t *rules.Turn) error {
	var c dialogContext
	if err := t.LoadContext(&c); err != nil {
		return err
	}
	e, err := &c.Entry, error(nil)
	switch t.Workflow.StageKey {
	case dialogSelect:
		err = d.choose(t, e)
	case dialogTalk:
		err = d.ask(t, e)
	case dialogConfirm:
		err = confirmSpend(t, e)
	case dialogResult:
		if err = t.OnlyGM("Закончить разговор"); err == nil {
			for _, p := range e.Spent {
				spend(t, rules.Character, t.Character(p.Character), p.Skill, p.Cost)
			}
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

func (d Dialog) choose(t *rules.Turn, e *dialogEntry) error {
	if err := t.OnlyGM("Выбрать участников"); err != nil {
		return err
	}
	*e = dialogEntry{}
	for _, id := range rules.IDs(t.Input["character_ids"]) {
		if t.Character(id) != nil {
			e.Characters = append(e.Characters, id)
			e.Users = append(e.Users, t.PlayerOf(id))
		}
	}
	for _, id := range rules.IDs(t.Input["npc_ids"]) {
		if t.NPC(id) != nil {
			e.NPCs = append(e.NPCs, id)
		}
	}
	e.Users = rules.Uniq(e.Users...)
	if len(e.Characters) == 0 || len(e.NPCs) == 0 {
		return rules.Refuse("", "Нужны хотя бы один персонаж и один NPC")
	}
	t.Workflow.StageKey = dialogTalk
	return nil
}

func (d Dialog) ask(t *rules.Turn, e *dialogEntry) error {
	if err := t.OnlyGM("Вести разговор"); err != nil {
		return err
	}
	var in struct {
		Action    string       `json:"action"`
		Skill     string       `json:"skill_name"`
		Cost      rules.Number `json:"cost"`
		Note      string       `json:"note"`
		Character string       `json:"character_id"`
	}
	if err := t.ReadInput(&in); err != nil {
		return err
	}
	switch in.Action {
	case "finish":
		e.Finished = true
		t.Workflow.StageKey = dialogResult
		return nil
	case "request_spend":
	default:
		return rules.Refuse("action", "Попросите очки навыка или закончите разговор")
	}
	if in.Skill == "" {
		return rules.Refuse("skill_name", "Выберите навык")
	}
	want := paid{Skill: in.Skill, Cost: max(1, int(in.Cost)), Note: in.Note}
	from := e.Characters
	if in.Character != "" {
		if !slices.Contains(e.Characters, in.Character) {
			return rules.Refuse("character_id", "Этот персонаж в разговоре не участвует")
		}
		from = []string{in.Character}
	}
	for _, id := range from {
		if want.Character == "" && e.left(t, id, in.Skill) >= want.Cost {
			want.Character = id
		}
	}
	if want.Character == "" {
		return rules.Refuse("skill_name", "%s: столько очков нет", d.skills.title(in.Skill))
	}
	// За персонажа без игрока решает сам мастер, спрашивать больше некого.
	if want.Confirmed = t.PlayerOf(want.Character) == ""; !want.Confirmed {
		t.Workflow.StageKey = dialogConfirm
	}
	e.Spent = append(slices.Clone(e.Spent), want)
	return nil
}

// left — сколько очков навыка у персонажа останется после этого разговора.
func (e *dialogEntry) left(t *rules.Turn, character, skill string) int {
	have := points(t.Character(character), skill)
	for _, p := range e.Spent {
		if p.Character == character && p.Skill == skill {
			have -= p.Cost
		}
	}
	return have
}

func confirmSpend(t *rules.Turn, e *dialogEntry) error {
	last := len(e.Spent) - 1
	if last < 0 || e.Spent[last].Confirmed {
		return rules.Refuse("", "Подтверждать нечего")
	}
	if t.Actor != t.PlayerOf(e.Spent[last].Character) {
		return rules.Refuse("", "Решает игрок этого персонажа")
	}
	e.Spent = slices.Clone(e.Spent)
	switch rules.Text(t.Input["decision"]) {
	case "approve":
		e.Spent[last].Confirmed = true
	case "reject":
		e.Spent = e.Spent[:last]
	default:
		return errDecision
	}
	t.Workflow.StageKey = dialogTalk
	return nil
}
