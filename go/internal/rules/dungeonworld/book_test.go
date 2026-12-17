package dungeonworld

import (
	"slices"
	"strings"
	"testing"
)

// Книга правится руками в JSON: ход без описания или забытый в классе виден здесь, а не за столом.
func TestBookHoldsTogether(t *testing.T) {
	placed := map[string]string{}
	for _, class := range playbooks {
		lists := append(slices.Clone(class.Choices), class.Starting, class.Advanced, class.AdvancedFrom6)
		for _, list := range lists {
			if len(list) == 0 {
				t.Errorf("%s: пустой список ходов", class.ID)
			}
			for _, id := range list {
				if moveByID[id] == nil {
					t.Errorf("%s: нет описания хода %s", class.ID, id)
				}
				if placed[id] != "" {
					t.Errorf("ход %s стоит дважды: %s и %s", id, placed[id], class.ID)
				}
				placed[id] = class.ID
			}
		}
		for _, race := range class.Races {
			if moveByID[race.MoveID] == nil {
				t.Errorf("%s: нет описания хода расы %s", class.ID, race.ID)
			}
			placed[race.MoveID] = class.ID // у варвара один ход на все расы
		}
	}
	for _, move := range moveList {
		if move.Kind != "basic" && placed[move.ID] == "" {
			t.Errorf("ход %s не взять ни одному классу", move.ID)
		}
		for _, stat := range move.Stats {
			if !slices.ContainsFunc(skills, func(s Skill) bool { return s.ID == stat }) {
				t.Errorf("ход %s бросают от неизвестной характеристики %s", move.ID, stat)
			}
		}
		for _, grant := range move.Grants {
			if !slices.ContainsFunc(resources, func(r ResourceSpec) bool { return r.ID == grant.SpecID }) {
				t.Errorf("ход %s выдаёт неизвестный ресурс %s", move.ID, grant.SpecID)
			}
		}
	}
	if len(moveByID) != len(moveList) || len(spellByID) != len(spells) || len(playbookByID) != len(playbooks) {
		t.Error("в книге повторяются id")
	}
	for _, book := range spellBooks {
		if playbookByID[book.ClassID] == nil {
			t.Errorf("книга заклинаний неизвестного класса %s", book.ClassID)
		}
	}
}

// Места, где данные расходились с русским изданием правил (indw01, 2019).
func TestBookFollowsTheRules(t *testing.T) {
	if playbookByID["barbarian"].BaseLoad != 8 {
		t.Error("нагрузка варвара — 8 и сила")
	}
	for _, id := range []string{"bard_bardic_lore", "bard_charming_and_open", "bard_healing_song", "bard_healing_choir", "bard_monstrous_cacophony",
		"bard_monstrous_chord", "bard_outfox", "bard_outcheat", "bard_magic_listening", "wizard_reflection_field"} {
		if len(moveByID[id].Stats) > 0 {
			t.Errorf("ход %s не бросают", id)
		}
	}
	for id, stat := range map[string]string{"wizard_logic": "int", "wizard_iron_logic": "int", "fighter_interrogation": "str", "ranger_familiar_prey": "wis"} {
		if !slices.Equal(moveByID[id].Stats, []string{stat}) {
			t.Errorf("ход %s бросают от %s, а не %v", id, stat, moveByID[id].Stats)
		}
	}
	if slices.Equal(moveByID["bard_a_safe_place"].Condition.Context, []string{"action"}) {
		t.Error("«Безопасное место» нужно не в бою")
	}
	for id, want := range map[string]struct {
		level   int
		ongoing bool
	}{
		"detect_magic": {1, false}, "charm_person": {1, true}, "telepathy": {1, true}, "contact_spirits": {1, false}, "mirror_image": {3, false},
		"mirror_double": {3, true}, "dominate": {7, true}, "pass_through_shadows": {7, false}, "cause_fear": {1, true}, "sanctuary": {1, true},
		"detect_alignment": {1, true}, "word_of_recall": {7, false}, "harm": {7, false}, "control_weather": {7, false}, "curse": {9, true},
	} {
		if s := spellByID[id]; s.Level != want.level || slices.Contains(s.Tags, "длительное") != want.ongoing || s.School == "длительное" {
			t.Errorf("заклинание %s: %+v", id, s)
		}
	}
	dabbles := func(ids []string) bool {
		return slices.ContainsFunc(ids, func(id string) bool {
			return strings.HasPrefix(moveByID[id].Title, "Мультикласс: дилетант")
		})
	}
	for id, want := range map[string][2]bool{"cleric": {false, true}, "bard": {true, false}, "fighter": {true, false}, "wizard": {}, "thief": {}, "druid": {}, "paladin": {}, "ranger": {}} {
		if class := playbookByID[id]; [2]bool{dabbles(class.Advanced), dabbles(class.AdvancedFrom6)} != want {
			t.Errorf("«Мультикласс: дилетант» у класса %s стоит не там", id)
		}
	}
	for _, check := range [][2]string{
		{moveByID["read_situation"].Effect10, "Что здесь не то, чем кажется?"}, {moveByID["read_situation"].Effect7, "Кто здесь на самом деле главный?"},
		{moveByID["shoot_at"].Effect7, "боезапас падает на 1"}, {moveByID["defend"].Effect, "Нанести атакующему урон, равный вашему уровню."},
		{moveByID["act_under_fire"].Effect, "...силы духа — бросьте+МДР."}, {moveByID["carouse"].Effect7, "многообещающие слухи"},
		{moveByID["recruit"].Trigger, "доля найденной добычи"}, {moveByID["undertake_journey"].Effect10, "разведчик замечает опасность"},
		{moveByID["outstanding_warrants"].Effect7, "награду за вашу голову"}, {moveByID["last_breath"].Effect6, "Метка Смерти"},
	} {
		if !strings.Contains(check[0], check[1]) {
			t.Errorf("в тексте хода нет «%s»", check[1])
		}
	}
}
