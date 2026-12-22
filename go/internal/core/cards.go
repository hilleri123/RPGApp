package core

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/google/uuid"
)

// Общее у карточек объектов с полями правил (NPC, предметы, персонажи, локации):
// поля из формы, проверка правилами и ответ UpsertResult.

type issue struct {
	Path    string  `json:"path"`
	Message string  `json:"message"`
	Icon    *string `json:"icon"`
	Level   string  `json:"level"`
}

// upsertResult — ответ сохранения карточки; объект кладётся рядом под своим ключом.
type upsertResult struct {
	OK          bool           `json:"ok"`
	Issues      []issue        `json:"issues"`
	Result      *EntityPayload `json:"result"`
	CardVersion *string        `json:"card_version"`
}

func issuesOf(raw []json.RawMessage) []issue {
	out := []issue{}
	for _, r := range raw {
		var x struct {
			Path    *string `json:"path"`
			Message *string `json:"message"`
			Icon    *string `json:"icon"`
			Level   *string `json:"level"`
		}
		_ = json.Unmarshal(r, &x)
		it := issue{Path: deref(x.Path), Message: deref(x.Message), Icon: x.Icon, Level: "error"}
		if x.Level != nil {
			it.Level = *x.Level
		}
		out = append(out, it)
	}
	return out
}

// withObject — ответ сохранения с объектом под ключом key (npc, item, character…).
func withObject(res upsertResult, key string, object any) map[string]any {
	raw, _ := json.Marshal(res)
	var out map[string]any
	_ = decodeNumbers(raw, &out)
	out[key] = object
	return out
}

// cardFields — общие поля карточки: имя, теги, тексты, картинки, поля правил, force и версия.
type cardFields struct {
	b                     *Body
	Name                  string
	Tags                  []string
	DescriptionForMaster  *string
	DescriptionForPlayers *string
	IconURL               *string
	ImgURL                *string
	Force                 bool
	CardVersion           *string
	Data                  map[string]any
}

func readCardFields(b *Body) cardFields {
	f := cardFields{b: b}
	b.Required("name")
	if name := b.Str("name", false); name != nil {
		f.Name = *name
	}
	f.Tags = b.Strs("tags")
	f.DescriptionForMaster = b.Str("description_for_master", true)
	f.DescriptionForPlayers = b.Str("description_for_players", true)
	f.IconURL = b.URL("icon_url")
	f.ImgURL = b.URL("img_url")
	f.Force = b.Bool("force", false)
	f.CardVersion = b.Str("card_version", true)
	f.Data = b.Object("data")
	return f
}

// check — проверка карточки правилами сценария.
func (s *Server) check(ctx context.Context, sc Scenario, entity string, f cardFields) (upsertResult, error) {
	rule, err := checkedRule(sc.RuleID)
	if err != nil {
		return upsertResult{}, err
	}
	tags := f.Tags
	if tags == nil {
		tags = []string{}
	}
	res, err := s.Rules.CheckCard(ctx, rule, entity, EntityPayload{Data: f.Data, Tags: tags})
	if err != nil {
		return upsertResult{}, err
	}
	return upsertResult{OK: res.OK, Issues: issuesOf(res.Issues), Result: res.Result}, nil
}

// validateRoute — POST …/validate: только проверка правилами, без записи.
func (s *Server) validateRoute(entity string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		e, err := s.ScenarioEdit(w, r, PermEditPartial)
		defer e.Release()
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		b, err := ReadBody(r)
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		f := readCardFields(b)
		if err := b.Err(); err != nil {
			s.answer(w, r, nil, err)
			return
		}
		res, err := s.check(r.Context(), e.Scenario, entity, f)
		s.answer(w, r, res, err)
	}
}

// jsonText — JSON для колонки json.
func jsonText(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

// notify — после правки запущенного сценария идущие столы узнают о ней.
func (s *Server) notify(ctx context.Context, sc Scenario, fields []string, deleted *uuid.UUID) {
	if sc.IsSnapshot {
		s.Changed(ctx, sc.ID, fields, deleted)
	}
}
