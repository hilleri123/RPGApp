package dungeonworld

import "rpg/internal/rules"

// PerformMove — «Совершить ход»: кто и какой ход делает, помощь, бросок и заявка на изменения.
type PerformMove struct{}

func (PerformMove) Key() string { return "perform_move" }

func (PerformMove) Visible(t *rules.Turn) []string { return moveVisible(t) }

// moveVisible: до выбора персонажа ход видит мастер, дальше — ещё тот, кто ходит, его помощник
// и те, кому бросать урон.
func moveVisible(t *rules.Turn) []string {
	m, err := loadMove(t)
	if err != nil || t.Workflow.StageKey == moveSetup {
		return rules.Uniq(t.Participants.GM)
	}
	ids := []string{t.Participants.GM, m.e.User, string(m.e.Aid.User)}
	for _, line := range m.changes().Lines {
		if line.Kind == lineDamage && line.Status != lineSkipped {
			ids = append(ids, line.roller())
		}
	}
	return rules.Uniq(ids...)
}

func (PerformMove) Start(t *rules.Turn) error {
	m := newMove(t)
	m.e.Skills = skills
	if t.IsGM() {
		t.Begin(moveSetup, m.c)
		return nil
	}
	hero := t.CharacterOf(t.Actor)
	if hero == nil {
		return rules.Refuse("", "Персонаж игрока не найден в сцене")
	}
	t.Begin(moveBefore, m.c)
	m.choose(hero)
	m.save()
	return nil
}

func (PerformMove) Patch(t *rules.Turn) error {
	m, err := loadMove(t)
	if err != nil {
		return err
	}
	step := m.step()
	if !m.drives() && !(step == stepChanges && m.rollsHere()) {
		return rules.Refuse("", "Нет прав на редактирование этой стадии")
	}
	if !m.reached(step) {
		return rules.Refuse("", "Эта стадия уже пройдена или ещё не наступила")
	}
	switch step {
	case stepDeclare:
		err = m.editDeclaration()
	case stepChanges:
		err = m.editChanges()
	default:
		return rules.Refuse("", "У этой стадии нет черновика")
	}
	m.save()
	return err
}

func (PerformMove) Submit(t *rules.Turn) error {
	m, err := loadMove(t)
	if err != nil {
		return err
	}
	step := m.step()
	switch {
	case t.Workflow.StageKey == moveSetup:
		err = m.setup()
	case !m.drives():
		return rules.Refuse("", "Нет прав на завершение этой стадии")
	case !m.reached(step):
		return rules.Refuse("", "Эта стадия уже пройдена или ещё не наступила")
	case step == stepDeclare:
		err = m.submitDeclaration()
	case step == stepAid:
		err = m.submitAid()
	case step == moveRoll:
		err = m.roll()
	default:
		err = m.finish()
	}
	m.save()
	return err
}

// IssueChanges — «Заявки на изменение»: мастер сразу объявляет урон, лечение и травмы, без хода.
type IssueChanges struct{ PerformMove }

func (IssueChanges) Key() string { return "issue_changes" }

func (IssueChanges) Start(t *rules.Turn) error {
	if !t.IsGM() {
		return rules.Refuse("", "Заявки объявляет только мастер")
	}
	m := newMove(t)
	t.Begin(moveAfter, m.c)
	m.saveChanges(changes{Mode: "edit"})
	m.open(moveAfter, stepChanges)
	return nil
}
