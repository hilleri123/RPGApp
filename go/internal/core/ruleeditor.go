package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Редактор карточки — app/routes/rules/config_editor.py: описание полей (schema), чистый лист (init),
// варианты выбора (options) и устаревший config. Считает их сервис правил, ядро только подставляет,
// чьи это правила, и дописывает в схему сценария имена из подключённых наборов.

// Сущности, которые спрашивает клиент (EntityKind). Остальные пути уходят к Python как есть:
// общий шаблон /scenarios/{id}/{entity}/schema пересекался бы с ручками карточек.
var editorEntities = []string{"character", "npc", "item", "location", "obstacle", "scene", "scenario"}

var packMissing = failure{status: http.StatusNotFound, detail: "Набор шаблонов не найден"}

func (s *Server) ruleEditorRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /rulesystems", s.ruleSystems)
	for _, e := range editorEntities {
		mux.HandleFunc("GET /scenarios/{scenario_id}/"+e+"/schema", s.scenarioSchema(e))
		mux.HandleFunc("GET /template_sets/{template_set_id}/"+e+"/schema", s.packSchema(e))
		for _, kind := range []string{"init", "options", "config"} {
			mux.HandleFunc("POST /scenarios/{scenario_id}/"+e+"/"+kind, s.scenarioCard(e, kind))
			mux.HandleFunc("POST /template_sets/{template_set_id}/"+e+"/"+kind, s.packCard(e, kind))
		}
	}
	mux.HandleFunc("GET /rules/{rule_id_str}/schema/{entity}", s.ruleCardRoute("schema"))
	mux.HandleFunc("POST /rules/{rule_id_str}/init/{entity}", s.ruleCardRoute("init"))
	mux.HandleFunc("POST /rules/{rule_id_str}/options/{entity}", s.ruleCardRoute("options"))
	mux.HandleFunc("GET /rules/{rule_id_str}/editor-config/{entity}", s.ruleCardRoute("config"))
}

func (s *Server) ruleSystems(w http.ResponseWriter, r *http.Request) {
	type system struct {
		ID       string  `json:"id"`
		Name     string  `json:"name"`
		Version  string  `json:"version"`
		ParentID *string `json:"parent_id"`
	}
	out := make([]system, 0, len(Systems))
	for id, name := range Systems {
		out = append(out, system{ID: id, Name: name, Version: "1"})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	write(w, http.StatusOK, out)
}

// ruleCard — systems.card и rule_card: data ответа помечается правилами.
func (s *Server) ruleCard(ctx context.Context, rule, kind, entity string, options map[string]any) (any, error) {
	if kind == "config" {
		schema, err := s.ruleCard(ctx, rule, "schema", entity, nil)
		if err != nil {
			return nil, err
		}
		init, err := s.ruleCard(ctx, rule, "init", entity, nil)
		if err != nil {
			return nil, err
		}
		m, ok := schema.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("схема %s/%s не объект", rule, entity)
		}
		out := make(map[string]any, len(m)+1)
		for k, v := range m {
			out[k] = v
		}
		out["initialData"] = init
		return out, nil
	}
	ask := map[string]any{"system": rule, "kind": kind, "entity": entity}
	var out any
	var err error
	if kind == "options" {
		if options == nil {
			options = map[string]any{}
		}
		ask["context"] = options
		err = s.Rules.Ask(ctx, "/card", ask, &out)
	} else {
		err = s.Rules.Remembered(ctx, "/card", ask, &out)
	}
	if err != nil {
		return nil, err
	}
	if m, ok := out.(map[string]any); ok && m["data"] != nil {
		stamped := map[string]any{}
		if d, ok := m["data"].(map[string]any); ok {
			for k, v := range d {
				stamped[k] = v
			}
		}
		stamped["rule_id_str"] = rule
		copied := make(map[string]any, len(m))
		for k, v := range m {
			copied[k] = v
		}
		copied["data"] = stamped
		out = copied
	}
	return out, nil
}

// schemaAnswer — схема с ETag: тот же отпечаток, что у Python, и 304 на повторный вопрос.
func schemaAnswer(w http.ResponseWriter, r *http.Request, schema any) {
	raw, err := json.Marshal(schema)
	var v any
	if err == nil {
		err = decodeNumbers(raw, &v)
	}
	var dump bytes.Buffer
	if err == nil {
		err = pyDump(&dump, v)
	}
	if err != nil {
		write(w, http.StatusInternalServerError, map[string]string{"detail": "Internal Server Error"})
		return
	}
	sum := sha256.Sum256(dump.Bytes())
	etag := `"` + hex.EncodeToString(sum[:])[:32] + `"`
	if r.Header.Get("If-None-Match") == etag {
		w.Header().Set("ETag", etag)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	write(w, http.StatusOK, schema)
}

// editorContext — тело запроса: словарь, без тела — пустой (Body(default={})).
func editorContext(r *http.Request) (map[string]any, error) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, nil
	}
	var v any
	if err := decodeNumbers(raw, &v); err != nil {
		return nil, failure{status: http.StatusUnprocessableEntity, problems: []problem{{
			Type: "json_invalid", Loc: []any{"body", 0}, Msg: "JSON decode error"}}}
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, failure{status: http.StatusUnprocessableEntity, problems: []problem{{
			Type: "dict_type", Loc: []any{"body"}, Msg: "Input should be a valid dictionary"}}}
	}
	return m, nil
}

var errBadContext = errors.New("контекст редактора не прошёл проверку")

// optionsContext — EditorOptionsContext.from_raw(...).for_rules(): известные поля проверяются,
// остальное едет как есть; data карточки подсказывает playbook_id и level.
func optionsContext(raw map[string]any, where map[string]uuid.UUID) (map[string]any, error) {
	out := map[string]any{}
	extra := map[string]any{}
	data := map[string]any{}
	if len(raw) > 0 {
		if e, ok := raw["extra"]; ok && e != nil {
			m, ok := e.(map[string]any)
			if !ok {
				return nil, errBadContext
			}
			for k, v := range m {
				extra[k] = v
			}
		}
		if d, ok := raw["data"]; ok && d != nil {
			m, ok := d.(map[string]any)
			if !ok {
				return nil, errBadContext
			}
			data = m
		}
		for k, v := range raw {
			switch k {
			case "extra", "data":
			case "scenario_id", "template_set_id":
				if v == nil {
					continue
				}
				str, ok := v.(string)
				id, err := uuid.Parse(str)
				if !ok || err != nil {
					return nil, errBadContext
				}
				out[k] = id.String()
			case "scene_id", "playbook_id":
				if v == nil {
					continue
				}
				str, ok := v.(string)
				if !ok {
					return nil, errBadContext
				}
				out[k] = str
			case "level":
				if v == nil {
					continue
				}
				n, ok := laxInt(v)
				if !ok {
					return nil, errBadContext
				}
				out[k] = n
			default:
				extra[k] = v
			}
		}
		if _, set := out["playbook_id"]; !set || out["playbook_id"] == "" {
			if p, ok := data["playbook_id"]; ok && p != nil {
				out["playbook_id"] = p
			} else {
				delete(out, "playbook_id")
			}
		}
		if _, set := out["level"]; !set {
			if lv, ok := data["level"]; ok && lv != nil {
				n, ok := pyInt(lv)
				if !ok {
					return nil, errBadContext
				}
				out["level"] = n
			}
		}
	}
	for k, id := range where {
		out[k] = id.String()
	}
	out["data"] = data
	for k, v := range extra {
		out[k] = v
	}
	return out, nil
}

// laxInt — int у pydantic в нестрогом режиме: целое число, 2.0, "3", true.
func laxInt(v any) (int64, bool) {
	switch x := v.(type) {
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n, true
		}
		f, err := x.Float64()
		if err != nil || f != math.Trunc(f) {
			return 0, false
		}
		return int64(f), true
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return n, err == nil
	}
	return 0, false
}

// pyInt — int(x) у Python: дробь отбрасывается.
func pyInt(v any) (int64, bool) {
	if n, ok := v.(json.Number); ok {
		if i, err := n.Int64(); err == nil {
			return i, true
		}
		f, err := n.Float64()
		if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
			return 0, false
		}
		return int64(f), true
	}
	return laxInt(v)
}

func (s *Server) ruleCardRoute(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, err := s.Who(w, r); err != nil {
			s.answer(w, r, nil, err)
			return
		}
		var options map[string]any
		if r.Method == http.MethodPost {
			raw, err := editorContext(r)
			if err == nil && kind == "options" {
				options, err = optionsContext(raw, nil)
			}
			if err != nil {
				s.answer(w, r, nil, err)
				return
			}
		}
		rid := r.PathValue("rule_id_str")
		rule, err := checkedRule(&rid)
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		out, err := s.ruleCard(r.Context(), rule, kind, r.PathValue("entity"), options)
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		if kind == "schema" {
			schemaAnswer(w, r, out)
			return
		}
		s.answer(w, r, out, nil)
	}
}

func (s *Server) scenarioSchema(entity string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		u, err := s.Who(w, r)
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		sc, err := s.scenarioFromPath(r)
		if err == nil {
			_, err = s.RequireScenario(ctx, u, sc, PermRead, true)
		}
		var denied failure
		if errors.As(err, &denied) && denied.status == http.StatusForbidden {
			// Схема — только поля правил. Игроку в лобби она нужна, чтобы показать карточки до игры.
			member, lerr := s.userLobbyHasScenario(ctx, u.ID, sc.ID)
			if lerr != nil {
				err = lerr
			} else if member {
				err = nil
			}
		}
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		rule, err := checkedRule(sc.RuleID)
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		schema, err := s.ruleCard(ctx, rule, "schema", entity, nil)
		if err == nil {
			schema, err = s.withNamePacks(ctx, schema, sc.ID)
		}
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		schemaAnswer(w, r, schema)
	}
}

func (s *Server) scenarioCard(entity, kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		u, err := s.Who(w, r)
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		raw, err := editorContext(r)
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		sc, err := s.scenarioFromPath(r)
		if err == nil {
			_, err = s.RequireScenario(ctx, u, sc, PermRead, true)
		}
		var rule string
		if err == nil {
			rule, err = checkedRule(sc.RuleID)
		}
		var options map[string]any
		if err == nil && kind == "options" {
			options, err = optionsContext(raw, map[string]uuid.UUID{"scenario_id": sc.ID})
		}
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		out, err := s.ruleCard(ctx, rule, kind, entity, options)
		s.answer(w, r, out, err)
	}
}

func (s *Server) packSchema(entity string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if _, err := s.Who(w, r); err != nil {
			s.answer(w, r, nil, err)
			return
		}
		id, err := PathID(r, "template_set_id")
		var rule string
		if err == nil {
			rule, err = s.packRule(ctx, id)
		}
		var schema any
		if err == nil {
			schema, err = s.ruleCard(ctx, rule, "schema", entity, nil)
		}
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		schemaAnswer(w, r, schema)
	}
}

// packRule — rule_of_pack: правил набора уже нет — берутся правила сценария, где он подключён, и
// записываются в набор.
func (s *Server) packRule(ctx context.Context, id uuid.UUID) (string, error) {
	var rule *string
	err := s.DB.QueryRow(ctx, `SELECT rule_id_str FROM entity_pack WHERE id = $1`, id).Scan(&rule)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", packMissing
	}
	if err != nil {
		return "", err
	}
	if rule != nil && *rule != "" {
		if _, known := Systems[*rule]; !known {
			var linked *string
			err := s.DB.QueryRow(ctx, `SELECT s.rule_id_str FROM scenario s
				JOIN scenario_entity_pack_link l ON l.scenario_id = s.id WHERE l.pack_id = $1
				ORDER BY l.order_num LIMIT 1`, id).Scan(&linked)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return "", err
			}
			if linked != nil {
				if _, known := Systems[*linked]; known {
					if _, err := s.DB.Exec(ctx, `UPDATE entity_pack SET rule_id_str = $2 WHERE id = $1`, id, *linked); err != nil {
						return "", err
					}
					rule = linked
				}
			}
		}
	}
	return checkedRule(rule)
}

func (s *Server) packCard(entity, kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if _, err := s.Who(w, r); err != nil {
			s.answer(w, r, nil, err)
			return
		}
		id, err := PathID(r, "template_set_id")
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		raw, err := editorContext(r)
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		var rule *string
		err = s.DB.QueryRow(ctx, `SELECT rule_id_str FROM entity_pack WHERE id = $1`, id).Scan(&rule)
		if errors.Is(err, pgx.ErrNoRows) {
			err = scenarioNotFound // так отвечает rule_of у Python
		}
		var checked string
		if err == nil {
			checked, err = checkedRule(rule)
		}
		var options map[string]any
		if err == nil && kind == "options" {
			options, err = optionsContext(raw, map[string]uuid.UUID{"template_set_id": id})
		}
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		out, err := s.ruleCard(ctx, checked, kind, entity, options)
		s.answer(w, r, out, err)
	}
}

// withNamePacks — enrich_editor_schema_with_name_packs: генератор имён схемы плюс записи наборов,
// подключённых к сценарию.
func (s *Server) withNamePacks(ctx context.Context, schema any, scenario uuid.UUID) (any, error) {
	m, ok := schema.(map[string]any)
	if !ok {
		return schema, nil
	}
	base, _ := m["nameGenerators"].(map[string]any)
	if base == nil {
		base = map[string]any{}
	}
	if pbta, ok := m["pbta"].(map[string]any); ok {
		if png, ok := pbta["nameGenerators"].(map[string]any); ok {
			pbtaEntries, _ := png["entries"].([]any)
			baseEntries, _ := base["entries"].([]any)
			if len(pbtaEntries) > 0 && !truthy(base["entries"]) {
				base = copyMap(png)
			} else if len(pbtaEntries) > 0 {
				merged := append([]any{}, baseEntries...)
				seen := map[string]bool{}
				for _, e := range merged {
					if em, ok := e.(map[string]any); ok {
						seen[nameKey(em)] = true
					}
				}
				for _, e := range pbtaEntries {
					em, ok := e.(map[string]any)
					if !ok {
						continue
					}
					if k := nameKey(em); !seen[k] {
						merged = append(merged, em)
						seen[k] = true
					}
				}
				base = copyMap(base)
				base["entries"] = merged
			}
		}
	}
	rows, err := s.DB.Query(ctx, `SELECT e.text, coalesce(nullif(e.part_kind, ''), 'full'), e.tags::text,
			coalesce(e.description, '')
		FROM name_pack_entry e WHERE e.pack_id IN (SELECT name_pack_id FROM scenario_name_pack_link
			WHERE scenario_id = $1 AND enabled)
		ORDER BY e.pack_id, e.sort_order, e.text`, scenario)
	if err != nil {
		return nil, err
	}
	packEntries, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (map[string]any, error) {
		var name, part, tags, description string
		err := r.Scan(&name, &part, &tags, &description)
		list := []any{}
		for _, t := range tagList(tags) {
			list = append(list, t)
		}
		return map[string]any{"name": name, "part_kind": part, "tags": list, "description": description,
			"source": "pack"}, err
	})
	if err != nil {
		return nil, err
	}
	// merge_name_generators_config
	cfg := copyMap(base)
	entries, _ := cfg["entries"].([]any)
	entries = append(append([]any{}, entries...), anySlice(packEntries)...)
	tagSet := map[string]bool{}
	if tags, ok := cfg["tags"].([]any); ok {
		for _, t := range tags {
			if str, ok := t.(string); ok {
				tagSet[str] = true
			}
		}
	}
	for _, e := range entries {
		if em, ok := e.(map[string]any); ok {
			if tags, ok := em["tags"].([]any); ok {
				for _, t := range tags {
					if str, ok := t.(string); ok {
						tagSet[str] = true
					}
				}
			}
		}
	}
	sorted := make([]string, 0, len(tagSet))
	for t := range tagSet {
		sorted = append(sorted, t)
	}
	sort.Strings(sorted)
	cfg["entries"] = entries
	cfg["tags"] = sorted
	cfg["partKinds"] = []string{"given", "family", "nickname", "full"}
	out := copyMap(m)
	out["nameGenerators"] = cfg
	return out, nil
}

func nameKey(e map[string]any) string {
	part, ok := e["part_kind"]
	if !ok {
		part = "full"
	}
	return pyFormat(part) + ":" + pyFormat(e["name"])
}

// pyFormat — f"{x}" для того, что встречается в записях имён.
func pyFormat(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return "False"
	case json.Number:
		return x.String()
	}
	raw, _ := json.Marshal(v)
	return string(raw)
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	case string:
		return x != ""
	case bool:
		return x
	case json.Number:
		f, _ := x.Float64()
		return f != 0
	}
	return true
}

func copyMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func anySlice[T any](list []T) []any {
	out := make([]any, len(list))
	for i, v := range list {
		out[i] = v
	}
	return out
}
