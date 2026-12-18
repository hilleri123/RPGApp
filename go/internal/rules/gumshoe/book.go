// Package gumshoe — правила GUMSHOE и игр на них: Ezoterrorists, Trail of Cthulhu и своя «с заданиями».
//
// Ходы у всех общие. Различаются навыки, запас очков нового персонажа и пара прибавок.
package gumshoe

import (
	"embed"
	"encoding/json"
	"slices"

	"rpg/internal/rules"
)

// Навыки каждой игры. Правятся прямо в JSON.
//
//go:embed book/*.json
var files embed.FS

type (
	Group struct {
		ID    string `json:"id"`
		Title string `json:"title"`
		Color string `json:"color"`
		// Kind — investigative, general или both: навык годится и для улик, и для бросков.
		Kind string `json:"kind"`
	}
	Skill struct {
		ID          string  `json:"id"`
		Title       string  `json:"title"`
		Group       string  `json:"group"`
		Description *string `json:"description"` // подсказка на экране, пока ни у кого её нет
	}
	// Skills — навыки одной игры.
	Skills struct {
		Groups []Group `json:"skillGroups"`
		List   []Skill `json:"skills"`
		// Attack — каким навыком бьют вблизи и стреляют: melee и ranged.
		Attack map[string]string `json:"attack_skills"`
	}
)

const (
	health    = "health"
	stability = "stability"

	investigative = "investigative"
	general       = "general"
)

func load(system string) *Skills {
	raw, err := files.ReadFile("book/" + system + ".json")
	s := &Skills{}
	if err == nil {
		err = json.Unmarshal(raw, s)
	}
	if err != nil {
		panic(err) // книга лежит внутри программы: без неё не запуститься
	}
	return s
}

// config — навыки в том виде, в каком их ждут экраны.
func (s *Skills) config() map[string]any {
	return map[string]any{
		"skillGroups": s.Groups, "skills": s.List, "attack_skills": s.Attack,
		"health_skill": health, "stability_skill": stability,
	}
}

func (s *Skills) find(id string) *Skill {
	if i := slices.IndexFunc(s.List, func(skill Skill) bool { return skill.ID == id }); i >= 0 {
		return &s.List[i]
	}
	return nil
}

// kind — вид навыка по его группе. Пусто — такого навыка нет.
func (s *Skills) kind(id string) string {
	skill := s.find(id)
	if skill == nil {
		return ""
	}
	i := slices.IndexFunc(s.Groups, func(g Group) bool { return g.ID == skill.Group })
	return s.Groups[i].Kind
}

// title — имя навыка для людей.
func (s *Skills) title(id string) string {
	if skill := s.find(id); skill != nil {
		return skill.Title
	}
	return id
}

// ── очки навыков ────────────────────────────────────────────────────────────

// points — сколько очков навыка осталось.
func points(who *rules.Object, skill string) int {
	if who == nil {
		return 0
	}
	return rules.Int(rules.Map(who.Data["skills"])[skill])
}

// add меняет очки навыка. Следующая правка того же хода видит предыдущую.
func add(t *rules.Turn, kind rules.Kind, who *rules.Object, skill string, by int) {
	if who == nil || skill == "" || by == 0 {
		return
	}
	skills := rules.Map(who.Data["skills"])
	if skills == nil {
		skills = map[string]any{}
		if who.Data == nil {
			who.Data = map[string]any{}
		}
		who.Data["skills"] = skills
	}
	skills[skill] = points(who, skill) + by
	t.Add(kind, who.ID, by, "skills", skill)
}

// spend тратит очки навыка: больше, чем осталось, не потратить.
func spend(t *rules.Turn, kind rules.Kind, who *rules.Object, skill string, n int) {
	add(t, kind, who, skill, -min(n, max(0, points(who, skill))))
}

// noDraft — у ходов Gumshoe черновиков нет: экран присылает решение целиком.
type noDraft struct{}

func (noDraft) Patch(*rules.Turn) error {
	return rules.Refuse("", "У этого хода черновик не сохраняется")
}

func onlyGM(t *rules.Turn, what string) error {
	if !t.IsGM() {
		return rules.Refuse("", "%s может только мастер", what)
	}
	return nil
}

var errStage = rules.Refuse("", "Неизвестная стадия хода")
