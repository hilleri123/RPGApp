package gumshoe

import (
	"slices"
	"time"

	"rpg/internal/rules"
)

// TaskBonus — «Выполнить задание»: игрок просит бонус за личное задание, мастер подтверждает.
// Задания тайные, поэтому в итоги игры ход не попадает.
type TaskBonus struct{ rules.NoDraft }

const (
	taskRequest = "gumshoe.task_bonus.request"
	taskConfirm = "gumshoe.task_bonus.gm_confirm"
)

type (
	taskContext struct {
		Entry taskEntry `json:"entry"`
	}
	taskEntry struct {
		User        string `json:"playerUserId"`
		Character   string `json:"characterId"`
		Task        string `json:"task_id"`
		Description string `json:"task_description"`
		Bonus       int    `json:"task_bonus"`
		Decision    string `json:"decision"`
		Comment     string `json:"comment"`
	}
)

func (TaskBonus) Key() string { return "gumshoe.task_bonus" }

func (TaskBonus) Visible(t *rules.Turn) []string {
	var c taskContext
	_ = t.LoadContext(&c)
	if t.Workflow.StageKey == taskRequest {
		return rules.Uniq(c.Entry.User)
	}
	return rules.Uniq(t.Participants.GM, c.Entry.User)
}

func (TaskBonus) Start(t *rules.Turn) error {
	if t.IsGM() {
		return rules.Refuse("", "Бонус за задание просит игрок")
	}
	hero := t.CharacterOf(t.Actor)
	if hero == nil {
		return rules.Refuse("scene", "В этой сцене нет вашего персонажа")
	}
	t.Begin(taskRequest, taskContext{Entry: taskEntry{User: t.Actor, Character: hero.ID}})
	t.Workflow.Tags = []string{"hidden"}
	return nil
}

func (TaskBonus) Submit(t *rules.Turn) error {
	var c taskContext
	if err := t.LoadContext(&c); err != nil {
		return err
	}
	e := &c.Entry
	if t.Actor != e.User && !t.IsGM() {
		return rules.Refuse("", "Это чужое задание")
	}
	if rules.Text(t.Input["action"]) == "close" {
		t.Finish(done)
		return nil
	}
	var err error
	switch t.Workflow.StageKey {
	case taskRequest:
		err = e.request(t)
	case taskConfirm:
		err = e.confirm(t)
	default:
		err = rules.ErrStage
	}
	if err == nil {
		t.SaveContext(c)
	}
	return err
}

func (e *taskEntry) request(t *rules.Turn) error {
	if t.Actor != e.User {
		return rules.Refuse("", "Бонус за задание просит игрок")
	}
	hero, id := t.Character(e.Character), rules.Text(t.Input["task_id"])
	if hero == nil {
		return rules.Refuse("scene", "Вашего персонажа больше нет в этой сцене")
	}
	for _, item := range rules.List(hero.Data["tasks"]) {
		if task := rules.Map(item); id != "" && rules.Text(task["id"]) == id {
			description, _ := task["description"].(string)
			e.Task, e.Description, e.Bonus = id, description, rules.Int(task["bonus"])
			t.Workflow.StageKey = taskConfirm
			return nil
		}
	}
	return rules.Refuse("task_id", "Выберите задание")
}

func (e *taskEntry) confirm(t *rules.Turn) error {
	if err := t.OnlyGM("Подтвердить задание"); err != nil {
		return err
	}
	decision := rules.Text(t.Input["decision"])
	if decision != "approve" && decision != "reject" {
		return errDecision
	}
	e.Decision = decision
	e.Comment, _ = t.Input["comment"].(string)
	if hero := t.Character(e.Character); decision == "approve" && hero != nil {
		t.Set(rules.Character, hero.ID, append(slices.Clone(rules.List(hero.Data["bonuses"])), map[string]any{
			"task_id": e.Task, "description": e.Description, "bonus": e.Bonus,
			"confirmed_at": time.Now().UTC().Format(time.RFC3339),
		}), "bonuses")
	}
	t.Workflow.StageKey = taskRequest
	return nil
}
