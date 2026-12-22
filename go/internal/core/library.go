package core

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Библиотека локаций — app/routes/location_library.py и app/services/location_library.py.
// Своих наборов нет: любой сценарий — набор локаций, а локация с тегом template — готовая заготовка.

type kindTitle struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

var locationKindTitles = []kindTitle{
	{"world", "Мир"}, {"region", "Регион"}, {"city", "Город / поселение"}, {"wilds", "Дикие земли"},
	{"dungeon", "Подземелье"}, {"district", "Район / улица"}, {"building", "Здание"}, {"room", "Комната"},
}

type libraryHit struct {
	ID                 uuid.UUID `json:"id"`
	Name               string    `json:"name"`
	Kind               *string   `json:"kind"`
	Tags               []string  `json:"tags"`
	IsTemplate         bool      `json:"is_template"`
	ScenarioID         uuid.UUID `json:"scenario_id"`
	ScenarioName       string    `json:"scenario_name"`
	ParentLocationName *string   `json:"parent_location_name"`
	ChildrenCount      int       `json:"children_count"`
	IconURL            *string   `json:"icon_url"`
	MapURL             *string   `json:"map_url"`
	Snippet            string    `json:"snippet"`
}

// Теги, которые остаются в исходном сценарии: «старт» и «шаблон» — про место там.
var notCarriedTags = []string{"start", templateTag}

// Поля локации и полигона, которые копируются как есть (_copy_scalar_columns по колонкам модели).
// Как у SQLAlchemy: пустой адрес (ValidatedURL) пишется NULL, а пустое JSON-поле — JSON null.
const (
	locationCopyCols = `name, description_for_master, description_for_players, is_shown, icon_url, icon_path, map_url,
		image_map_path, map_width, map_height, excalidraw_map_json, sh3d_map_path, extra_images`
	polygonCopyCols = `name, name_is_manual, internal_id, is_shown, is_filled, is_line, alpha, color, polygon_list,
		icon, icon_url`
)

var (
	locationCopyVals = `name, description_for_master, description_for_players, is_shown, ` + blankURL("icon_url") + `,
		icon_path, ` + blankURL("map_url") + `, image_map_path, map_width, map_height,
		coalesce(excalidraw_map_json, 'null'::json), sh3d_map_path, coalesce(extra_images, 'null'::json)`
	polygonCopyVals = `name, name_is_manual, internal_id, is_shown, is_filled, is_line, alpha, color,
		coalesce(polygon_list, 'null'::json), icon, ` + blankURL("icon_url")
)

func blankURL(col string) string {
	return `CASE WHEN btrim(` + col + `, E' \t\n\r\f\v') = '' THEN NULL ELSE ` + col + ` END`
}

func (s *Server) libraryRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /location_library/kinds", s.libraryKinds)
	mux.HandleFunc("GET /location_library", s.searchLibrary)
	mux.HandleFunc("POST /scenarios/{scenario_id}/locations/import", s.importLocation)
}

func (s *Server) libraryKinds(w http.ResponseWriter, r *http.Request) {
	_, err := s.master(w, r)
	s.answer(w, r, locationKindTitles, err)
}

// librarySnippet — начало описания без разметки (у Python здесь без раскрытия &-сущностей).
func librarySnippet(master, players *string) string {
	raw := ""
	if master != nil && *master != "" {
		raw = *master
	} else if players != nil {
		raw = *players
	}
	text := htmlTag.ReplaceAllString(raw, " ")
	text = strings.Join(strings.FieldsFunc(text, pySpace), " ")
	runes := []rune(text)
	return string(runes[:min(len(runes), 160)])
}

func (s *Server) searchLibrary(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	q := &query{r: r}
	scenario := q.UUID("scenario_id")
	templatesOnly := q.Bool("templates_only")
	limit := q.Int("limit", 40)
	if err := q.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	params := r.URL.Query()
	ctx := r.Context()
	limit = max(1, min(limit, 100))

	where := []string{"NOT coalesce(s.is_session_snapshot, false)"}
	args := []any{}
	arg := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}
	if !u.IsAdmin {
		me := arg(u.ID)
		where = append(where, `(s.user_id = `+me+` OR s.id IN (SELECT a.scenario_id FROM master_group_scenario_access a
			JOIN user_master_group m ON m.master_group_id = a.master_group_id
			WHERE m.user_id = `+me+` AND a.permission != 'none' AND m.permission != 'none'))`)
	}
	if scenario != nil {
		where = append(where, `l.scenario_id = `+arg(*scenario))
	}
	if rule := params.Get("rule_id_str"); rule != "" {
		where = append(where, `s.rule_id_str = `+arg(rule))
	}
	if needle := pyStrip(params.Get("q")); needle != "" {
		p := arg("%" + escapeLike(needle) + "%")
		where = append(where, `(l.name ILIKE `+p+` ESCAPE '\' OR l.description_for_master ILIKE `+p+
			` ESCAPE '\' OR l.description_for_players ILIKE `+p+` ESCAPE '\')`)
	}
	rows, err := s.DB.Query(ctx, `SELECT l.id, l.name, coalesce(l.tags::text, '[]'), l.scenario_id, s.name, p.name,
			(SELECT count(*) FROM location c WHERE c.parent_location_id = l.id), l.icon_url, l.map_url,
			l.description_for_master, l.description_for_players
		FROM location l JOIN scenario s ON s.id = l.scenario_id LEFT JOIN location p ON p.id = l.parent_location_id
		WHERE `+strings.Join(where, " AND ")+` ORDER BY l.name LIMIT 2000`, args...)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	wantedKinds := map[string]bool{}
	for _, k := range commaList(params.Get("kinds"), false) {
		if c := canonicalKind(k); c != "" {
			wantedKinds[c] = true
		}
	}
	wantedTags := commaList(params.Get("tags"), false)
	hits := []libraryHit{}
	for rows.Next() {
		var h libraryHit
		var tags string
		var master, players *string
		if err := rows.Scan(&h.ID, &h.Name, &tags, &h.ScenarioID, &h.ScenarioName, &h.ParentLocationName,
			&h.ChildrenCount, &h.IconURL, &h.MapURL, &master, &players); err != nil {
			rows.Close()
			s.answer(w, r, nil, err)
			return
		}
		all := tagList(tags)
		h.IsTemplate = slices.Contains(all, templateTag)
		h.Kind = kindOf(all)
		if templatesOnly != nil && *templatesOnly && !h.IsTemplate {
			continue
		}
		if len(wantedKinds) > 0 && (h.Kind == nil || !wantedKinds[*h.Kind]) {
			continue
		}
		missing := false
		for _, t := range wantedTags {
			missing = missing || !slices.Contains(all, t)
		}
		if missing {
			continue
		}
		h.Tags = []string{}
		for _, t := range all {
			if !strings.HasPrefix(t, kindPrefix) {
				h.Tags = append(h.Tags, t)
			}
		}
		if h.IconURL != nil && *h.IconURL == "" {
			h.IconURL = nil
		}
		if h.MapURL != nil && *h.MapURL == "" {
			h.MapURL = nil
		}
		h.Snippet = librarySnippet(master, players)
		hits = append(hits, h)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].IsTemplate != hits[j].IsTemplate {
			return hits[i].IsTemplate
		}
		return strings.ToLower(hits[i].Name) < strings.ToLower(hits[j].Name)
	})
	s.answer(w, r, hits[:min(len(hits), limit)], nil)
}

type libraryLoc struct {
	id     uuid.UUID
	parent *uuid.UUID
	name   string
	tags   string
	data   []byte
}

// descendantsOf — корень, затем потомки в ширину, дети по имени; циклы не страшны.
func descendantsOf(root uuid.UUID, all []libraryLoc) []libraryLoc {
	byParent := map[uuid.UUID][]libraryLoc{}
	var first *libraryLoc
	for i, l := range all {
		if l.parent != nil {
			byParent[*l.parent] = append(byParent[*l.parent], l)
		}
		if l.id == root {
			first = &all[i]
		}
	}
	if first == nil {
		return nil
	}
	ordered := []libraryLoc{*first}
	seen := map[uuid.UUID]bool{root: true}
	queue := []uuid.UUID{root}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		children := slices.Clone(byParent[current])
		sort.SliceStable(children, func(i, j int) bool { return children[i].name < children[j].name })
		for _, c := range children {
			if seen[c.id] {
				continue
			}
			seen[c.id] = true
			ordered = append(ordered, c)
			queue = append(queue, c.id)
		}
	}
	return ordered
}

// stampData — data с правилами цели (stamp_entity_data); пустая — JSON null, как у Python.
func stampData(raw []byte, rule *string) (any, error) {
	var data map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &data) != nil || len(data) == 0 {
		return "null", nil
	}
	if rule != nil && *rule != "" {
		v, _ := json.Marshal(*rule)
		data["rule_id_str"] = v
	}
	out, err := json.Marshal(data)
	return string(out), err
}

func (s *Server) importLocation(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	b, err := ReadBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b.Required("source_location_id")
	sourceID := b.UUID("source_location_id")
	withChildren := b.Bool("include_children", true)
	parent := b.UUID("parent_location_id")
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	var sourceScenario *uuid.UUID
	err = s.DB.QueryRow(ctx, `SELECT scenario_id FROM location WHERE id = $1`, *sourceID).Scan(&sourceScenario)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && sourceScenario == nil) {
		err = locationNotFound
	}
	var src Scenario
	if err == nil {
		src, err = s.scenario(ctx, s.DB, *sourceScenario)
	}
	if err == nil {
		_, err = s.RequireScenario(ctx, e.User, src, PermRead, true)
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	target := e.Scenario
	type result struct {
		LocationID uuid.UUID   `json:"location_id"`
		CreatedIDs []uuid.UUID `json:"created_ids"`
	}
	out, err := inTx(ctx, s, func(tx pgx.Tx) (result, error) {
		rows, err := tx.Query(ctx, `SELECT id, parent_location_id, name, coalesce(tags::text, '[]'), data::text
			FROM location WHERE scenario_id = $1`, src.ID)
		if err != nil {
			return result{}, err
		}
		all, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (libraryLoc, error) {
			var l libraryLoc
			var data *string
			err := r.Scan(&l.id, &l.parent, &l.name, &l.tags, &data)
			if data != nil {
				l.data = []byte(*data)
			}
			return l, err
		})
		if err != nil {
			return result{}, err
		}
		var chain []libraryLoc
		if withChildren {
			chain = descendantsOf(*sourceID, all)
		} else {
			for _, l := range all {
				if l.id == *sourceID {
					chain = append(chain, l)
				}
			}
		}
		if parent != nil {
			var owner *uuid.UUID
			err := tx.QueryRow(ctx, `SELECT scenario_id FROM location WHERE id = $1`, *parent).Scan(&owner)
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && (owner == nil || *owner != target.ID)) {
				return result{}, errBadRequest("parent location does not belong to the target scenario")
			}
			if err != nil {
				return result{}, err
			}
		}
		sameRule := ptrEq(src.RuleID, target.RuleID)
		ids := map[uuid.UUID]uuid.UUID{}
		res := result{CreatedIDs: []uuid.UUID{}}
		for _, l := range chain {
			ids[l.id] = uuid.New()
		}
		for _, l := range chain {
			newID := ids[l.id]
			var newParent *uuid.UUID
			if l.id == *sourceID {
				newParent = parent
			} else if l.parent != nil {
				if p, ok := ids[*l.parent]; ok {
					newParent = &p
				}
			}
			var tags []string
			for _, t := range tagList(l.tags) {
				if !slices.Contains(notCarriedTags, t) {
					tags = append(tags, t)
				}
			}
			tags, err := NewTags(ctx, tx, r, target.ID, tags)
			if err != nil {
				return result{}, err
			}
			tags = orEmpty(tags)
			var data any = "null"
			if sameRule {
				if data, err = stampData(l.data, target.RuleID); err != nil {
					return result{}, err
				}
			}
			if _, err := tx.Exec(ctx, `INSERT INTO location (id, scenario_id, parent_location_id, tags, is_start, data,
					`+locationCopyCols+`)
				SELECT $1, $2, $3, $4, false, $5, `+locationCopyVals+` FROM location WHERE id = $6`,
				newID, target.ID, newParent, jsonText(tags), data, l.id); err != nil {
				return result{}, err
			}
			if err := FrontTags(ctx, tx, target.ID, FrontLocation, newID, nil, tags); err != nil {
				return result{}, err
			}
			res.CreatedIDs = append(res.CreatedIDs, newID)
		}
		// Полигоны: переход за пределы скопированного поддерева вести некуда — его не переносим.
		for _, l := range chain {
			polys, err := tx.Query(ctx, `SELECT id, target_location_id FROM map_object_polygon WHERE source_location_id = $1`, l.id)
			if err != nil {
				return result{}, err
			}
			type poly struct {
				id     uuid.UUID
				target *uuid.UUID
			}
			list, err := pgx.CollectRows(polys, func(r pgx.CollectableRow) (poly, error) {
				var p poly
				return p, r.Scan(&p.id, &p.target)
			})
			if err != nil {
				return result{}, err
			}
			for _, p := range list {
				var newTarget *uuid.UUID
				if p.target != nil {
					t, ok := ids[*p.target]
					if !ok {
						continue
					}
					newTarget = &t
				}
				if _, err := tx.Exec(ctx, `INSERT INTO map_object_polygon (id, source_location_id, target_location_id,
						`+polygonCopyCols+`)
					SELECT $1, $2, $3, `+polygonCopyVals+` FROM map_object_polygon WHERE id = $4`,
					uuid.New(), ids[l.id], newTarget, p.id); err != nil {
					return result{}, err
				}
			}
		}
		res.LocationID = ids[*sourceID]
		return res, TouchEdited(ctx, tx, target.ID)
	})
	e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.notify(ctx, target, []string{"locations", "scenes"}, nil)
	write(w, http.StatusCreated, out)
}

func ptrEq(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
