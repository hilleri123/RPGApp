package core

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Шаблоны, подключённые к сценарию, — app/routes/template_sets/scenatio_scoped.py и
// enrich_template_entities_for_scenario: строка шаблона как есть (все колонки модели) плюс то,
// откуда она в сценарии — из набора или прямой привязкой. Права, как у Python, — только роль мастера.

type templateListKind struct {
	entity, table string
	cols          []string // колонки модели, в том же виде, как их отдаёт Python
	alone         string   // шаблон вне сценария
	exposures     string   // таблица и колонка связей с заготовками сцен; "" — нет
}

var templateLists = map[string]templateListKind{
	"template_npcs": {"npc", "npc",
		[]string{"id", "source_entity_id", "copied_from", "name", "description_for_master", "description_for_players",
			"data", "tags", "icon_url", "img_url", "scenario_id"},
		"scenario_id IS NULL", "scene_exposure_template_npc.template_npc_id"},
	"template_items": {"game_item", "game_item",
		[]string{"id", "source_entity_id", "copied_from", "name", "description_for_master", "description_for_players",
			"icon_url", "img_url", "data", "tags", "quest_html_mark", "scenario_id"},
		"scenario_id IS NULL", "scene_exposure_template_item.template_item_id"},
	"template_characters": {"player_character", "player_character",
		[]string{"id", "source_entity_id", "copied_from", "name", "short_desc", "story", "data", "tags", "icon_url",
			"icon_path", "img_url", "img_path", "location_id", "bound_user_id"},
		"NOT EXISTS (SELECT 1 FROM character_scenario WHERE character_id = player_character.id)", ""},
}

var jsonCols = map[string]bool{"data": true, "tags": true}

func (s *Server) templateListRoutes(mux *http.ServeMux) {
	for path, k := range templateLists {
		mux.HandleFunc("GET /scenarios/{scenario_id}/"+path, s.scenarioTemplateList(k))
	}
}

// pySlice — rows[skip : skip + limit] у Python, с отрицательными границами.
func pySlice(n, start, stop int) (int, int) {
	clamp := func(i int) int {
		if i < 0 {
			i += n
			if i < 0 {
				i = 0
			}
		}
		if i > n {
			i = n
		}
		return i
	}
	start, stop = clamp(start), clamp(stop)
	if stop < start {
		stop = start
	}
	return start, stop
}

func (s *Server) scenarioTemplateList(k templateListKind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, err := s.master(w, r); err != nil {
			s.answer(w, r, nil, err)
			return
		}
		scenario, err := PathID(r, "scenario_id")
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		q := &query{r: r}
		skip, limit := q.Int("skip", 0), q.Int("limit", 100)
		if err := q.Err(); err != nil {
			s.answer(w, r, nil, err)
			return
		}
		out, err := s.scenarioTemplates(r.Context(), scenario, k, skip, limit)
		s.answer(w, r, out, err)
	}
}

func (s *Server) scenarioTemplates(ctx context.Context, scenario uuid.UUID, k templateListKind, skip, limit int) ([]map[string]any, error) {
	var packs []uuid.UUID
	if err := s.DB.QueryRow(ctx, `SELECT coalesce(array_agg(pack_id ORDER BY order_num), '{}') FROM scenario_entity_pack_link
		WHERE scenario_id = $1 AND enabled`, scenario).Scan(&packs); err != nil {
		return nil, err
	}
	var direct []uuid.UUID
	if err := s.DB.QueryRow(ctx, `SELECT coalesce(array_agg(entity_id), '{}') FROM scenario_template_entity_link
		WHERE scenario_id = $1 AND entity_kind = $2 AND enabled`, scenario, k.entity).Scan(&direct); err != nil {
		return nil, err
	}
	sel := make([]string, len(k.cols))
	for i, c := range k.cols {
		if jsonCols[c] {
			sel[i] = c + "::text"
		} else {
			sel[i] = c
		}
	}
	rows, err := s.DB.Query(ctx, `SELECT `+strings.Join(sel, ", ")+` FROM `+k.table+`
		WHERE (id IN (SELECT entity_id FROM entity_pack_member WHERE pack_id = ANY($1) AND entity_kind = $2)
		       OR id = ANY($3))
		  AND `+k.alone+` AND tags::jsonb @> '["template"]'
		ORDER BY name`, keepList(packs), k.entity, keepList(direct))
	if err != nil {
		return nil, err
	}
	all, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (map[string]any, error) {
		vals, err := r.Values()
		if err != nil {
			return nil, err
		}
		m := make(map[string]any, len(k.cols))
		for i, c := range k.cols {
			v := vals[i]
			if b, ok := v.([16]byte); ok {
				v = uuid.UUID(b)
			}
			if jsonCols[c] && v != nil {
				if str, ok := v.(string); ok {
					v = json.RawMessage(str)
				}
			}
			m[c] = v
		}
		return m, nil
	})
	if err != nil {
		return nil, err
	}
	from, to := pySlice(len(all), skip, skip+limit)
	list := all[from:to]
	if len(list) == 0 {
		return []map[string]any{}, nil
	}
	ids := make([]uuid.UUID, len(list))
	for i, m := range list {
		ids[i] = m["id"].(uuid.UUID)
	}
	// Наборы шаблона: среди включённых в сценарии, а если их нет — среди всех.
	memberSQL := `SELECT m.entity_id, m.pack_id FROM entity_pack_member m WHERE m.entity_kind = $1 AND m.entity_id = ANY($2)`
	args := []any{k.entity, ids}
	if len(packs) > 0 {
		memberSQL += ` AND m.pack_id = ANY($3)`
		args = append(args, packs)
	}
	mrows, err := s.DB.Query(ctx, memberSQL, args...)
	if err != nil {
		return nil, err
	}
	memberships := map[uuid.UUID][]uuid.UUID{}
	for mrows.Next() {
		var e, p uuid.UUID
		if err := mrows.Scan(&e, &p); err != nil {
			mrows.Close()
			return nil, err
		}
		memberships[e] = append(memberships[e], p)
	}
	mrows.Close()
	if err := mrows.Err(); err != nil {
		return nil, err
	}
	names := map[uuid.UUID]string{}
	nrows, err := s.DB.Query(ctx, `SELECT id, name FROM entity_pack WHERE id IN (
		SELECT pack_id FROM entity_pack_member WHERE entity_kind = $1 AND entity_id = ANY($2))`, k.entity, ids)
	if err != nil {
		return nil, err
	}
	for nrows.Next() {
		var id uuid.UUID
		var name string
		if err := nrows.Scan(&id, &name); err != nil {
			nrows.Close()
			return nil, err
		}
		names[id] = name
	}
	nrows.Close()
	exposureNames := map[uuid.UUID][]string{}
	if k.exposures != "" {
		table, col, _ := strings.Cut(k.exposures, ".")
		erows, err := s.DB.Query(ctx, `SELECT l.`+col+`, e.name FROM `+table+` l
			JOIN scene_exposure e ON e.id = l.scene_exposure_id WHERE l.`+col+` = ANY($1)`, ids)
		if err != nil {
			return nil, err
		}
		for erows.Next() {
			var id uuid.UUID
			var name string
			if err := erows.Scan(&id, &name); err != nil {
				erows.Close()
				return nil, err
			}
			exposureNames[id] = append(exposureNames[id], name)
		}
		erows.Close()
	}
	var primary *uuid.UUID
	if len(packs) > 0 {
		primary = &packs[0]
	}
	for _, m := range list {
		id := m["id"].(uuid.UUID)
		if k.exposures != "" {
			m["exposure_names"] = orEmpty(exposureNames[id])
		}
		in := memberships[id]
		var pack *uuid.UUID
		var packName *string
		if len(in) > 0 {
			pack = &in[0]
			if n, ok := names[in[0]]; ok {
				packName = &n
			}
		}
		isPrimary := primary != nil && containsID(in, *primary)
		isDirect := containsID(direct, id)
		m["template_pack_id"] = pack
		m["template_pack_name"] = packName
		m["is_direct_link"] = isDirect
		m["is_primary_pack"] = isPrimary
		m["can_delete"] = isPrimary
		m["can_unlink"] = isDirect
	}
	return list, nil
}
