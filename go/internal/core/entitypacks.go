package core

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Наборы шаблонов — app/routes/entity_packs/routes.py и подбор шаблонов из
// app/services/template_entities.py. Список шаблонов сценария с пометками (/scenarios/{id}/template_*)
// пока отдаёт Python: он выгружает все колонки строки как есть.

type packOut struct {
	ID        uuid.UUID `json:"id"`
	RuleIDStr string    `json:"rule_id_str"`
	Name      string    `json:"name"`
	Tags      []string  `json:"tags"`
}

type templateBrowseItem struct {
	ID               uuid.UUID  `json:"id"`
	Name             string     `json:"name"`
	Tags             []string   `json:"tags"`
	TemplatePackID   *uuid.UUID `json:"template_pack_id"`
	TemplatePackName *string    `json:"template_pack_name"`
}

// Таблицы шаблонов по entity_kind (ENTITY_KIND_MODEL у Python).
var templateTables = map[string]string{"npc": "npc", "game_item": "game_item", "player_character": "player_character"}

func templateTable(kind string) (string, error) {
	if t, ok := templateTables[kind]; ok {
		return t, nil
	}
	return "", errBadRequest("Unknown entity_kind: " + kind)
}

func scanPack(row pgx.Row) (packOut, error) {
	var p packOut
	var tags *string
	err := row.Scan(&p.ID, &p.RuleIDStr, &p.Name, &tags)
	p.Tags = []string{}
	if tags != nil {
		p.Tags = orEmpty(tagList(*tags))
	}
	if errors.Is(err, pgx.ErrNoRows) {
		err = packNotFound
	}
	return p, err
}

func (s *Server) entityPackRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /rules/{rule_id_str}/entity_packs", s.listPacks)
	mux.HandleFunc("POST /rules/{rule_id_str}/entity_packs", s.createPack)
	mux.HandleFunc("GET /entity_packs/{pack_id}", s.getPack)
	mux.HandleFunc("PATCH /entity_packs/{pack_id}", s.updatePack)
	mux.HandleFunc("GET /rules/{rule_id_str}/template_entities/{entity_kind}", s.browseForRule)
	mux.HandleFunc("GET /entity_packs/{pack_id}/browse_template_entities/{entity_kind}", s.browseForPack)
	mux.HandleFunc("POST /entity_packs/{pack_id}/members", s.addPackMember)
	mux.HandleFunc("GET /scenarios/{scenario_id}/browse_template_entities/{entity_kind}", s.browseForScenario)
	mux.HandleFunc("POST /scenarios/{scenario_id}/template_entities", s.linkTemplateEntity)
	mux.HandleFunc("DELETE /scenarios/{scenario_id}/template_entities/{entity_kind}/{entity_id}", s.unlinkTemplateEntity)
}

func (s *Server) listPacks(w http.ResponseWriter, r *http.Request) {
	if _, err := s.master(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	rows, err := s.DB.Query(r.Context(), `SELECT id, rule_id_str, name, tags::text FROM entity_pack
		WHERE rule_id_str = $1 ORDER BY name`, r.PathValue("rule_id_str"))
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (packOut, error) { return scanPack(r) })
	s.answer(w, r, orEmpty(out), err)
}

// packTags — теги набора без пустых (normalize_pack_tags).
func packTags(tags []string) []string {
	out := []string{}
	for _, t := range tags {
		if t != "" {
			out = append(out, t)
		}
	}
	return out
}

func (s *Server) createPack(w http.ResponseWriter, r *http.Request) {
	if _, err := s.master(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := ReadBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b.Required("name")
	b.Required("rule_id_str")
	name := b.Str("name", false)
	b.Str("rule_id_str", false)
	tags := b.List("tags")
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	p, err := scanPack(s.DB.QueryRow(r.Context(), `INSERT INTO entity_pack (id, rule_id_str, name, tags)
		VALUES ($1, $2, $3, $4) RETURNING id, rule_id_str, name, tags::text`,
		uuid.New(), r.PathValue("rule_id_str"), *name, jsonText(packTags(tags))))
	s.answer(w, r, p, err)
}

func (s *Server) packByID(ctx context.Context, r *http.Request) (packOut, error) {
	id, err := PathID(r, "pack_id")
	if err != nil {
		return packOut{}, err
	}
	return scanPack(s.DB.QueryRow(ctx, `SELECT id, rule_id_str, name, tags::text FROM entity_pack WHERE id = $1`, id))
}

func (s *Server) getPack(w http.ResponseWriter, r *http.Request) {
	if _, err := s.master(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	p, err := s.packByID(r.Context(), r)
	s.answer(w, r, p, err)
}

func (s *Server) updatePack(w http.ResponseWriter, r *http.Request) {
	if _, err := s.master(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	id, err := PathID(r, "pack_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := ReadBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	name := b.Str("name", true)
	tags := b.Strs("tags")
	hasTags := b.Raw("tags") != nil
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	p, err := scanPack(s.DB.QueryRow(ctx, `SELECT id, rule_id_str, name, tags::text FROM entity_pack WHERE id = $1`, id))
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if name != nil {
		if p.Name = strings.TrimSpace(*name); p.Name == "" {
			s.answer(w, r, nil, errBadRequest("Pack name is required"))
			return
		}
	}
	if hasTags {
		p.Tags = packTags(tags)
	}
	p, err = scanPack(s.DB.QueryRow(ctx, `UPDATE entity_pack SET name = $2, tags = $3 WHERE id = $1
		RETURNING id, rule_id_str, name, tags::text`, id, p.Name, jsonText(p.Tags)))
	s.answer(w, r, p, err)
}

// browse — шаблоны правил (свои по rule_id_str в data или из наборов этих правил), кроме exclude.
func (s *Server) browse(ctx context.Context, r *http.Request, rule, kind string, exclude []uuid.UUID) ([]templateBrowseItem, error) {
	table, err := templateTable(kind)
	if err != nil {
		return nil, err
	}
	q := &query{r: r}
	skip, limit := q.Int("skip", 0), q.Int("limit", 100)
	if err := q.Err(); err != nil {
		return nil, err
	}
	search := strings.TrimSpace(r.URL.Query().Get("search"))
	// У персонажа нет колонки scenario_id: Python здесь падает, Go берёт персонажей вне сценариев.
	alone := table + ".scenario_id IS NULL"
	if table == "player_character" {
		alone = "NOT EXISTS (SELECT 1 FROM character_scenario WHERE character_id = player_character.id)"
	}
	rows, err := s.DB.Query(ctx, `SELECT id, name, coalesce(tags::text, '[]') FROM `+table+`
		WHERE `+alone+` AND tags::jsonb @> '["template"]'
		  AND (id IN (SELECT m.entity_id FROM entity_pack_member m JOIN entity_pack p ON p.id = m.pack_id
		              WHERE p.rule_id_str = $1 AND m.entity_kind = $2) OR data->>'rule_id_str' = $1)
		  AND ($3 = '' OR name ILIKE '%' || $3 || '%') AND NOT (id = ANY($4))
		ORDER BY name OFFSET $5 LIMIT $6`, rule, kind, search, keepList(exclude), skip, limit)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (templateBrowseItem, error) {
		var it templateBrowseItem
		var tags string
		err := r.Scan(&it.ID, &it.Name, &tags)
		it.Tags = orEmpty(tagList(tags))
		return it, err
	})
	if err != nil || len(out) == 0 {
		return orEmpty(out), err
	}
	ids := make([]uuid.UUID, len(out))
	for i, it := range out {
		ids[i] = it.ID
	}
	// Python берёт первый набор в том порядке, в каком строки лежат в таблице.
	packs, err := s.DB.Query(ctx, `SELECT m.entity_id, p.id, p.name
		FROM entity_pack_member m JOIN entity_pack p ON p.id = m.pack_id
		WHERE m.entity_kind = $1 AND m.entity_id = ANY($2)`, kind, ids)
	if err != nil {
		return nil, err
	}
	defer packs.Close()
	first := map[uuid.UUID]templateBrowseItem{}
	for packs.Next() {
		var entity, pack uuid.UUID
		var name string
		if err := packs.Scan(&entity, &pack, &name); err != nil {
			return nil, err
		}
		if _, seen := first[entity]; !seen {
			first[entity] = templateBrowseItem{TemplatePackID: &pack, TemplatePackName: &name}
		}
	}
	for i := range out {
		if p, ok := first[out[i].ID]; ok {
			out[i].TemplatePackID, out[i].TemplatePackName = p.TemplatePackID, p.TemplatePackName
		}
	}
	return out, packs.Err()
}

func (s *Server) browseForRule(w http.ResponseWriter, r *http.Request) {
	if _, err := s.master(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := s.browse(r.Context(), r, r.PathValue("rule_id_str"), r.PathValue("entity_kind"), nil)
	s.answer(w, r, out, err)
}

func (s *Server) packMembers(ctx context.Context, pack uuid.UUID, kind string) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	err := s.DB.QueryRow(ctx, `SELECT coalesce(array_agg(entity_id), '{}') FROM entity_pack_member
		WHERE pack_id = $1 AND entity_kind = $2`, pack, kind).Scan(&ids)
	return ids, err
}

func (s *Server) browseForPack(w http.ResponseWriter, r *http.Request) {
	if _, err := s.master(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	p, err := s.packByID(ctx, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	kind := r.PathValue("entity_kind")
	members, err := s.packMembers(ctx, p.ID, kind)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := s.browse(ctx, r, p.RuleIDStr, kind, members)
	s.answer(w, r, out, err)
}

// templateEntity — шаблон по id для привязки: есть, без сценария, с тегом template. Возвращает его правила.
func (s *Server) templateEntity(ctx context.Context, kind string, id uuid.UUID) (string, error) {
	table, err := templateTable(kind)
	if err != nil {
		return "", err
	}
	var bound bool
	var tags, rule *string
	boundSQL := "scenario_id IS NOT NULL"
	if table == "player_character" {
		boundSQL = "false" // у персонажа нет scenario_id: Python его не проверяет
	}
	err = s.DB.QueryRow(ctx, `SELECT `+boundSQL+`, tags::text, data->>'rule_id_str' FROM `+table+` WHERE id = $1`, id).
		Scan(&bound, &tags, &rule)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", failure{status: http.StatusNotFound, detail: "Template entity not found"}
	}
	if err != nil {
		return "", err
	}
	if bound {
		return "", errBadRequest("Entity is bound to a scenario, not a template")
	}
	if tags == nil || !containsStr(tagList(*tags), templateTag) {
		return "", errBadRequest("Entity is not marked as template")
	}
	if rule == nil {
		return "", nil
	}
	return strings.TrimSpace(*rule), nil
}

func containsStr(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// inRulePacks — шаблон без своих правил входит в какой-нибудь набор правил rule.
func (s *Server) inRulePacks(ctx context.Context, rule, kind string, id uuid.UUID) (bool, error) {
	var found bool
	err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM entity_pack_member m JOIN entity_pack p ON p.id = m.pack_id
		WHERE p.rule_id_str = $1 AND m.entity_kind = $2 AND m.entity_id = $3)`, rule, kind, id).Scan(&found)
	return found, err
}

type templateLinkIn struct {
	kind    string
	id      uuid.UUID
	enabled bool
	order   int
}

func readTemplateLink(r *http.Request, withOrder bool) (templateLinkIn, error) {
	b, err := ReadBody(r)
	if err != nil {
		return templateLinkIn{}, err
	}
	b.Required("entity_kind")
	b.Required("entity_id")
	in := templateLinkIn{enabled: true}
	if k := b.Str("entity_kind", false); k != nil {
		in.kind = *k
	}
	if id := b.UUID("entity_id"); id != nil {
		in.id = *id
	}
	if withOrder {
		in.enabled = b.Bool("enabled", true)
		in.order = b.Int("order_num", 0)
	}
	return in, b.Err()
}

func (s *Server) addPackMember(w http.ResponseWriter, r *http.Request) {
	if _, err := s.master(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	id, err := PathID(r, "pack_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	in, err := readTemplateLink(r, false)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	p, err := scanPack(s.DB.QueryRow(ctx, `SELECT id, rule_id_str, name, tags::text FROM entity_pack WHERE id = $1`, id))
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	rule, err := s.templateEntity(ctx, in.kind, in.id)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if rule != "" && rule != p.RuleIDStr {
		s.answer(w, r, nil, errBadRequest("Template belongs to another ruleset"))
		return
	}
	if rule == "" {
		ok, err := s.inRulePacks(ctx, p.RuleIDStr, in.kind, in.id)
		if err == nil && !ok {
			err = errBadRequest("Template is not available for this ruleset")
		}
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
	}
	members, err := s.packMembers(ctx, p.ID, in.kind)
	if err == nil && containsID(members, in.id) {
		err = errBadRequest("Template is already in this pack")
	}
	if err == nil {
		_, err = s.DB.Exec(ctx, `INSERT INTO entity_pack_member (id, pack_id, entity_kind, entity_id) VALUES ($1, $2, $3, $4)`,
			uuid.New(), p.ID, in.kind, in.id)
	}
	s.answer(w, r, map[string]bool{"ok": true}, err)
}

// scenarioWithPerm — сценарий из пути и право на него (без поправок для запущенных копий).
func (s *Server) scenarioWithPerm(ctx context.Context, r *http.Request, u User) (Scenario, string, error) {
	id, err := PathID(r, "scenario_id")
	if err != nil {
		return Scenario{}, "", err
	}
	sc, err := s.scenario(ctx, s.DB, id)
	if err != nil {
		return sc, "", err
	}
	perm, err := s.permission(ctx, s.DB, u, sc)
	return sc, perm, err
}

func (s *Server) browseForScenario(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	sc, perm, err := s.scenarioWithPerm(ctx, r, u)
	if err == nil && !atLeast(perm, PermRead) {
		err = noAccess
	}
	if err == nil && (sc.RuleID == nil || *sc.RuleID == "") {
		err = errBadRequest("Scenario has no rule_id_str")
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	kind := r.PathValue("entity_kind")
	var linked []uuid.UUID
	if err := s.DB.QueryRow(ctx, `SELECT coalesce(array_agg(DISTINCT id), '{}') FROM (
			SELECT m.entity_id AS id FROM entity_pack_member m
			JOIN scenario_entity_pack_link p ON p.pack_id = m.pack_id AND p.enabled
			WHERE p.scenario_id = $1 AND m.entity_kind = $2
			UNION SELECT entity_id FROM scenario_template_entity_link
			WHERE scenario_id = $1 AND entity_kind = $2 AND enabled) t`, sc.ID, kind).Scan(&linked); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := s.browse(ctx, r, *sc.RuleID, kind, linked)
	s.answer(w, r, out, err)
}

var notEnoughRights = failure{status: http.StatusForbidden, detail: "Недостаточно прав"}

func (s *Server) linkTemplateEntity(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	id, err := PathID(r, "scenario_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	in, err := readTemplateLink(r, true)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	sc, err := s.scenario(ctx, s.DB, id)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	perm, err := s.permission(ctx, s.DB, u, sc)
	if err == nil && !atLeast(perm, PermEditPartial) {
		err = notEnoughRights
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	rule, err := s.templateEntity(ctx, in.kind, in.id)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	scRule := ""
	if sc.RuleID != nil {
		scRule = *sc.RuleID
	}
	if rule != "" && scRule != "" && rule != scRule {
		s.answer(w, r, nil, errBadRequest("Template belongs to another ruleset"))
		return
	}
	if scRule != "" && rule == "" {
		ok, err := s.inRulePacks(ctx, scRule, in.kind, in.id)
		if err == nil && !ok {
			err = errBadRequest("Template is not available for this scenario ruleset")
		}
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
	}
	tag, err := s.DB.Exec(ctx, `UPDATE scenario_template_entity_link SET enabled = $4, order_num = $5
		WHERE scenario_id = $1 AND entity_kind = $2 AND entity_id = $3`, id, in.kind, in.id, in.enabled, in.order)
	if err == nil && tag.RowsAffected() == 0 {
		_, err = s.DB.Exec(ctx, `INSERT INTO scenario_template_entity_link (id, scenario_id, entity_kind, entity_id, enabled,
			order_num) VALUES ($1, $2, $3, $4, $5, $6)`, uuid.New(), id, in.kind, in.id, in.enabled, in.order)
	}
	s.answer(w, r, map[string]bool{"ok": true}, err)
}

func (s *Server) unlinkTemplateEntity(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	entity, err := PathID(r, "entity_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	sc, perm, err := s.scenarioWithPerm(ctx, r, u)
	if err == nil && !atLeast(perm, PermEditPartial) {
		err = notEnoughRights
	}
	if err == nil {
		_, err = s.DB.Exec(ctx, `DELETE FROM scenario_template_entity_link WHERE scenario_id = $1 AND entity_kind = $2
			AND entity_id = $3`, sc.ID, r.PathValue("entity_kind"), entity)
	}
	s.answer(w, r, map[string]bool{"ok": true}, err)
}
