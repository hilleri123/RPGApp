package core

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Сценарии — /scenarios (app/routes/scenarios/routes.py). Удаление и иконка отдельной ручкой
// пока у Python: удаление идёт каскадами SQLAlchemy. Копия мастеру — launch.go.

type scenarioOut struct {
	Name              string         `json:"name"`
	Data              map[string]any `json:"data"`
	Intro             *string        `json:"intro"`
	MaxPlayers        *int           `json:"max_players"`
	RuleIDStr         *string        `json:"rule_id_str"`
	UserID            *uuid.UUID     `json:"user_id"`
	ScenarioStartsAt  *pyTime        `json:"scenario_starts_at"`
	SourceScenarioID  *uuid.UUID     `json:"source_scenario_id"`
	IsSessionSnapshot bool           `json:"is_session_snapshot"`
	IconURL           *string        `json:"icon_url"`
	Color             *string        `json:"color"`
	Theme             *string        `json:"theme"`
	ID                uuid.UUID      `json:"id"`
	User              *userOut       `json:"user"`
	Permission        *string        `json:"permission"`
	Created           *pyTime        `json:"created"`
	EditedAt          *pyTime        `json:"edited_at"`
}

type scenarioCounts struct {
	Locations  int `json:"locations"`
	Characters int `json:"characters"`
	NPCs       int `json:"npcs"`
	Items      int `json:"items"`
	Notes      int `json:"notes"`
	Counters   int `json:"counters"`
	StoryBeats int `json:"story_beats"`
}

type scenarioWithCounts struct {
	scenarioOut
	Counts               scenarioCounts `json:"counts"`
	TemplateSetID        *uuid.UUID     `json:"template_set_id"`
	LinkedTemplateSetIDs []uuid.UUID    `json:"linked_template_set_ids"`
	LinkedNamePackIDs    []uuid.UUID    `json:"linked_name_pack_ids"`
}

const scenarioColumns = `s.id, s.name, s.data::text, s.intro, s.max_players, s.rule_id_str, s.user_id, s.scenario_starts_at,
	s.source_scenario_id, coalesce(s.is_session_snapshot, false), s.icon_url, s.color, s.theme, s.created, s.edited_at`

func scanScenario(row pgx.Row) (scenarioOut, error) {
	var sc scenarioOut
	var data *string
	var starts, created, edited *time.Time
	err := row.Scan(&sc.ID, &sc.Name, &data, &sc.Intro, &sc.MaxPlayers, &sc.RuleIDStr, &sc.UserID, &starts,
		&sc.SourceScenarioID, &sc.IsSessionSnapshot, &sc.IconURL, &sc.Color, &sc.Theme, &created, &edited)
	if err != nil {
		return sc, err
	}
	sc.Data = jsonObject(data)
	sc.IconURL = httpURL(sc.IconURL)
	sc.ScenarioStartsAt, sc.Created, sc.EditedAt = timeOrNil(starts), timeOrNil(created), timeOrNil(edited)
	return sc, nil
}

func timeOrNil(t *time.Time) *pyTime {
	if t == nil {
		return nil
	}
	p := pyTime(*t)
	return &p
}

// withUser дописывает владельца сценария (user у Python).
func (s *Server) withUser(ctx context.Context, q querier, list []scenarioOut) error {
	cache := map[uuid.UUID]*userOut{}
	for i := range list {
		id := list[i].UserID
		if id == nil {
			continue
		}
		if u, ok := cache[*id]; ok {
			list[i].User = u
			continue
		}
		u, err := s.userByID(ctx, q, *id)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		out := u.out()
		cache[*id], list[i].User = &out, &out
	}
	return nil
}

func (s *Server) scenarioByID(ctx context.Context, q querier, id uuid.UUID) (scenarioOut, error) {
	sc, err := scanScenario(q.QueryRow(ctx, `SELECT `+scenarioColumns+` FROM scenario s WHERE s.id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return sc, scenarioNotFound
	}
	if err != nil {
		return sc, err
	}
	list := []scenarioOut{sc}
	err = s.withUser(ctx, q, list)
	return list[0], err
}

func (s *Server) scenarioRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /scenarios", s.listScenarios)
	mux.HandleFunc("GET /scenarios/{$}", s.listScenarios)
	mux.HandleFunc("POST /scenarios", s.createScenario)
	mux.HandleFunc("POST /scenarios/{$}", s.createScenario)
	mux.HandleFunc("GET /scenarios/{scenario_id}", s.getScenario)
	mux.HandleFunc("PUT /scenarios/{scenario_id}", s.updateScenario)
	mux.HandleFunc("POST /scenarios/{scenario_id}/template_sets/{template_set_id}", s.linkTemplateSet)
	mux.HandleFunc("DELETE /scenarios/{scenario_id}/template_sets/{template_set_id}", s.unlinkTemplateSet)
}

// master — вошедший мастер (require_master у Python).
func (s *Server) master(w http.ResponseWriter, r *http.Request) (User, error) {
	u, err := s.Who(w, r)
	if err != nil {
		return u, err
	}
	return u, RequireMaster(u)
}

func (s *Server) listScenarios(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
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
	ctx := r.Context()
	// Как у Python: страница берётся до проверки прав и без порядка.
	sql := `SELECT ` + scenarioColumns + ` FROM scenario s WHERE s.is_session_snapshot = false`
	args := []any{skip, limit}
	if rule := r.URL.Query().Get("rule_id_str"); rule != "" {
		sql += ` AND s.rule_id_str = $3`
		args = append(args, rule)
	}
	rows, err := s.DB.Query(ctx, sql+` OFFSET $1 LIMIT $2`, args...)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	found, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (scenarioOut, error) { return scanScenario(r) })
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out := []scenarioOut{}
	for _, sc := range found {
		perm, err := s.permission(ctx, s.DB, u, Scenario{ID: sc.ID, UserID: sc.UserID})
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		if !atLeast(perm, PermRead) {
			continue
		}
		sc.Permission = &perm
		out = append(out, sc)
	}
	s.answer(w, r, out, s.withUser(ctx, s.DB, out))
}

// defaultPack — основной набор шаблонов сценария; нет — заводится (ensure_default_template_set).
// Набор всегда принадлежит правилам: у сценария без правил его нет, пока их не выберут.
func defaultPack(ctx context.Context, tx pgx.Tx, scenario uuid.UUID, name string, rule *string) (uuid.UUID, error) {
	var pack uuid.UUID
	var packRule string
	var shared bool
	err := tx.QueryRow(ctx, `SELECT p.id, p.rule_id_str,
			EXISTS (SELECT 1 FROM scenario_entity_pack_link o WHERE o.pack_id = p.id AND o.scenario_id <> $1)
		FROM scenario_entity_pack_link l JOIN entity_pack p ON p.id = l.pack_id
		WHERE l.scenario_id = $1 ORDER BY (p.rule_id_str IS DISTINCT FROM $2), `+mainPackFirst+` LIMIT 1`, scenario, rule).
		Scan(&pack, &packRule, &shared)
	// Набор с другими правилами, по которому играют и другие, не трогаем: сценарию заведём свой.
	if err == nil && rule != nil && packRule != *rule && shared {
		err = pgx.ErrNoRows
	}
	if err == nil {
		if rule != nil && packRule != *rule {
			if _, err := tx.Exec(ctx, `UPDATE entity_pack SET rule_id_str = $2 WHERE id = $1`, pack, rule); err != nil {
				return pack, err
			}
		}
		return pack, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return pack, err
	}
	if rule == nil {
		return uuid.Nil, nil
	}
	pack = uuid.New()
	if _, err := tx.Exec(ctx, `INSERT INTO entity_pack (id, rule_id_str, name, tags) VALUES ($1, $2, $3, '["default"]')`,
		pack, rule, "Пак шаблонов: "+name); err != nil {
		return pack, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO scenario_entity_pack_link (id, scenario_id, pack_id, enabled, order_num)
		VALUES ($1, $2, $3, true, 0)`, uuid.New(), scenario, pack)
	return pack, err
}

func (s *Server) getScenario(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "scenario_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	base, err := s.scenarioByID(ctx, s.DB, id)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	sc, err := s.scenario(ctx, s.DB, id)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if _, err := s.RequireScenario(ctx, u, sc, PermRead, true); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	perm, err := s.permission(ctx, s.DB, u, sc)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	base.Permission = &perm
	out, err := inTx(ctx, s, func(tx pgx.Tx) (scenarioWithCounts, error) {
		out := scenarioWithCounts{scenarioOut: base}
		pack, err := defaultPack(ctx, tx, id, base.Name, base.RuleIDStr)
		if err != nil {
			return out, err
		}
		if pack != uuid.Nil {
			out.TemplateSetID = &pack
		}
		if err := tx.QueryRow(ctx, `SELECT
				coalesce((SELECT array_agg(pack_id ORDER BY order_num) FROM `+activePacks+` l WHERE scenario_id = $1 AND enabled), '{}'),
				coalesce((SELECT array_agg(name_pack_id ORDER BY order_num) FROM scenario_name_pack_link WHERE scenario_id = $1 AND enabled), '{}'),
				(SELECT count(*) FROM location WHERE scenario_id = $1),
				(SELECT count(*) FROM character_scenario WHERE scenario_id = $1),
				(SELECT count(*) FROM npc WHERE scenario_id = $1),
				(SELECT count(*) FROM game_item WHERE scenario_id = $1),
				(SELECT count(*) FROM note WHERE scenario_id = $1),
				(SELECT count(*) FROM counter WHERE scenario_id = $1),
				(SELECT count(*) FROM story_beat WHERE scenario_id = $1)`, id).Scan(
			&out.LinkedTemplateSetIDs, &out.LinkedNamePackIDs, &out.Counts.Locations, &out.Counts.Characters,
			&out.Counts.NPCs, &out.Counts.Items, &out.Counts.Notes, &out.Counts.Counters, &out.Counts.StoryBeats); err != nil {
			return out, err
		}
		return out, nil
	})
	s.answer(w, r, out, err)
}

// parseTime — дата и время, как их принимает pydantic: ISO с поясом или без (тогда UTC), просто дата.
func parseTime(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999", "2006-01-02T15:04Z07:00", "2006-01-02T15:04", "2006-01-02"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t, true
		}
	}
	if n, err := strconv.ParseFloat(raw, 64); err == nil {
		sec := int64(n)
		return time.Unix(sec, int64((n-float64(sec))*1e9)).UTC(), true
	}
	return time.Time{}, false
}

func (b *Body) Time(name string) *time.Time {
	raw, ok := b.fields[name]
	if !ok || isNull(raw) {
		return nil
	}
	var v any
	if decodeNumbers(raw, &v) == nil {
		switch x := v.(type) {
		case string:
			if t, ok := parseTime(x); ok {
				return &t
			}
		default:
			if t, ok := parseTime(strings.Trim(string(raw), " ")); ok {
				return &t
			}
		}
	}
	b.bad(name, "datetime_from_date_parsing", "Input should be a valid datetime or date")
	return nil
}

func (s *Server) createScenario(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := ReadBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b.Required("name")
	name := b.Str("name", false)
	data := b.Object("data")
	intro := b.Str("intro", true)
	maxPlayers := b.IntOrNil("max_players")
	rule := b.Str("rule_id_str", true)
	b.UUID("user_id")
	starts := b.Time("scenario_starts_at")
	source := b.UUID("source_scenario_id")
	snapshot := b.Bool("is_session_snapshot", false)
	icon := b.URL("icon_url")
	color := b.Str("color", true)
	if color != nil && *color != "" && !scenarioColor.MatchString(*color) {
		b.bad("color", "string_pattern_mismatch", colorMismatch)
	}
	theme := b.Str("theme", true)
	if theme != nil && *theme != "" && !scenarioTheme.MatchString(*theme) {
		b.bad("theme", "string_pattern_mismatch", themeMismatch)
	}
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if rule == nil || *rule == "" {
		s.answer(w, r, nil, pickRules)
		return
	}
	if _, err := checkedRule(rule); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	out, err := inTx(ctx, s, func(tx pgx.Tx) (scenarioOut, error) {
		id := uuid.New()
		// У Python created по умолчанию — время запуска процесса (default вычислен один раз); здесь — сейчас.
		if _, err := tx.Exec(ctx, `INSERT INTO scenario (id, name, data, intro, max_players, rule_id_str, user_id,
			scenario_starts_at, source_scenario_id, is_session_snapshot, icon_url, color, theme, created)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, now())`,
			id, *name, jsonText(data), intro, maxPlayers, rule, u.ID, starts, source, snapshot, icon,
			lowerOrNil(color), emptyToNil(theme)); err != nil {
			return scenarioOut{}, err
		}
		if _, err := defaultPack(ctx, tx, id, *name, rule); err != nil {
			return scenarioOut{}, err
		}
		return s.scenarioByID(ctx, tx, id)
	})
	s.answer(w, r, out, err)
}

// Цвет сценария — #rrggbb; пустой — без цвета. Хранится строчными буквами.
var scenarioColor = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

const colorMismatch = "String should match pattern '^#[0-9a-fA-F]{6}$'"

// Тема — id из клиента (app/lib/themes). Сервер знает только её вид: новая тема не требует выкатки ядра,
// а незнакомую клиент показывает обычной.
var scenarioTheme = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)

const themeMismatch = "String should match pattern '^[a-z0-9_-]{1,32}$'"

func emptyToNil(v *string) *string {
	if v == nil || *v == "" {
		return nil
	}
	return v
}

func lowerOrNil(v *string) *string {
	if v = emptyToNil(v); v == nil {
		return nil
	}
	low := strings.ToLower(*v)
	return &low
}

// formLook — цвет или тема из формы правки: поля нет — не трогаем, пустое — стираем.
func formLook(r *http.Request, name string, pattern *regexp.Regexp) (set bool, value *string, bad bool) {
	var values map[string][]string = r.PostForm
	if r.MultipartForm != nil {
		values = r.MultipartForm.Value
	}
	list, ok := values[name]
	if !ok || len(list) == 0 {
		return false, nil, false
	}
	v := strings.TrimSpace(list[len(list)-1])
	if v != "" && !pattern.MatchString(v) {
		return false, nil, true
	}
	return true, lowerOrNil(&v), false
}

// scenarioForm — поля формы, как бы её ни прислали.
func scenarioForm(r *http.Request) map[string][]string {
	if r.MultipartForm != nil {
		return r.MultipartForm.Value
	}
	return r.PostForm
}

// formHas — поле прислали, пусть и пустым.
func formHas(r *http.Request, name string) bool { return len(scenarioForm(r)[name]) > 0 }

// formValue — поле формы; пустое FastAPI считает непереданным, даже у строки.
func formValue(r *http.Request, name string) (string, bool) {
	list, ok := scenarioForm(r)[name]
	if !ok || len(list) == 0 || list[len(list)-1] == "" {
		return "", false
	}
	return list[len(list)-1], true
}

func (s *Server) updateScenario(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "scenario_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		err = r.ParseMultipartForm(maxUpload)
	} else {
		err = r.ParseForm()
	}
	if err != nil {
		s.answer(w, r, nil, failure{status: http.StatusBadRequest, detail: "There was an error parsing the body"})
		return
	}
	var problems []problem
	name, ok := formValue(r, "name")
	if !ok {
		problems = append(problems, problem{Type: "missing", Loc: []any{"body", "name"}, Msg: "Field required"})
	}
	var intro *string
	if v, ok := formValue(r, "intro"); ok {
		intro = &v
	}
	var maxPlayers *int
	if v, ok := formValue(r, "max_players"); ok {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			problems = append(problems, problem{Type: "int_parsing", Loc: []any{"body", "max_players"},
				Msg: "Input should be a valid integer, unable to parse string as an integer"})
		}
		maxPlayers = &n
	}
	var starts *time.Time
	if v, ok := formValue(r, "scenario_starts_at"); ok {
		t, ok := parseTime(v)
		if !ok {
			problems = append(problems, problem{Type: "datetime_from_date_parsing", Loc: []any{"body", "scenario_starts_at"},
				Msg: "Input should be a valid datetime or date"})
		}
		starts = &t
	}
	colorSet, color, colorBad := formLook(r, "color", scenarioColor)
	if colorBad {
		problems = append(problems, problem{Type: "string_pattern_mismatch", Loc: []any{"body", "color"}, Msg: colorMismatch})
	}
	themeSet, theme, themeBad := formLook(r, "theme", scenarioTheme)
	if themeBad {
		problems = append(problems, problem{Type: "string_pattern_mismatch", Loc: []any{"body", "theme"}, Msg: themeMismatch})
	}
	if len(problems) > 0 {
		s.answer(w, r, nil, failure{status: http.StatusUnprocessableEntity, problems: problems})
		return
	}
	ctx := r.Context()
	sc, err := s.scenario(ctx, s.DB, id)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if _, err := s.RequireScenario(ctx, u, sc, PermRead, true); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	perm, err := s.permission(ctx, s.DB, u, sc)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if !atLeast(perm, PermEditFull) {
		s.answer(w, r, nil, failure{status: http.StatusForbidden, detail: "Недостаточно прав для редактирования сценария"})
		return
	}
	rule, err := pickedRules(r, sc)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	var icon *string
	if r.MultipartForm != nil {
		if list := r.MultipartForm.File["icon"]; len(list) > 0 {
			url, err := s.Media.Save("icons", uuid.NewString(), list[0])
			if err != nil {
				s.answer(w, r, nil, err)
				return
			}
			icon = &url
		}
	}
	out, err := inTx(ctx, s, func(tx pgx.Tx) (scenarioOut, error) {
		if _, err := tx.Exec(ctx, `UPDATE scenario SET name = $2, intro = $3, max_players = $4,
			scenario_starts_at = $5, icon_url = coalesce($6, icon_url),
			color = CASE WHEN $7 THEN $8 ELSE color END,
			theme = CASE WHEN $9 THEN $10 ELSE theme END WHERE id = $1`,
			id, name, intro, maxPlayers, starts, icon, colorSet, color, themeSet, theme); err != nil {
			return scenarioOut{}, err
		}
		if rule != nil {
			if err := s.changeRules(ctx, tx, id, name, *rule); err != nil {
				return scenarioOut{}, err
			}
		}
		if err := TouchEdited(ctx, tx, id); err != nil {
			return scenarioOut{}, err
		}
		return s.scenarioByID(ctx, tx, id)
	})
	if err == nil {
		s.notify(ctx, sc, []string{"timeline"}, nil)
		if rule != nil {
			if err := s.lobbiesFollowRules(ctx, id); err != nil {
				s.Log.Warn("лобби не узнало о новых правилах сценария", "scenario", id, "err", err)
			}
		}
	}
	s.answer(w, r, out, err)
}

func (s *Server) linkTemplateSet(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "scenario_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	pack, err := PathID(r, "template_set_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	q := &query{r: r}
	order := q.Int("order_num", 0)
	enabled := true
	if v := r.URL.Query().Get("enabled"); v != "" {
		switch strings.ToLower(v) {
		case "true", "1", "yes", "on", "t", "y":
		case "false", "0", "no", "off", "f", "n":
			enabled = false
		default:
			s.answer(w, r, nil, failure{status: http.StatusUnprocessableEntity, problems: []problem{{
				Type: "bool_parsing", Loc: []any{"query", "enabled"}, Msg: "Input should be a valid boolean, unable to interpret input"}}})
			return
		}
	}
	if err := q.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	sc, err := s.scenario(ctx, s.DB, id)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	var packRule *string
	if err := s.DB.QueryRow(ctx, `SELECT rule_id_str FROM entity_pack WHERE id = $1`, pack).Scan(&packRule); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			err = failure{status: http.StatusNotFound, detail: "Entity pack не найден"}
		}
		s.answer(w, r, nil, err)
		return
	}
	if packRule != nil && *packRule != "" && sc.RuleID != nil && *sc.RuleID != "" && *packRule != *sc.RuleID {
		s.answer(w, r, nil, errBadRequest("Template set belongs to another rule"))
		return
	}
	perm, err := s.permission(ctx, s.DB, u, sc)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if !atLeast(perm, PermRead) {
		s.answer(w, r, nil, noAccess)
		return
	}
	if !atLeast(perm, PermEditFull) {
		s.answer(w, r, nil, failure{status: http.StatusForbidden, detail: "Недостаточно прав для изменения шаблонов"})
		return
	}
	_, err = inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) {
		tag, err := tx.Exec(ctx, `UPDATE scenario_entity_pack_link SET enabled = $3, order_num = $4
			WHERE scenario_id = $1 AND pack_id = $2`, id, pack, enabled, order)
		if err != nil || tag.RowsAffected() > 0 {
			return struct{}{}, err
		}
		_, err = tx.Exec(ctx, `INSERT INTO scenario_entity_pack_link (id, scenario_id, pack_id, enabled, order_num)
			VALUES ($1, $2, $3, $4, $5)`, uuid.New(), id, pack, enabled, order)
		return struct{}{}, err
	})
	s.answer(w, r, map[string]bool{"ok": true}, err)
}

func (s *Server) unlinkTemplateSet(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "scenario_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	pack, err := PathID(r, "template_set_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	sc, err := s.scenario(ctx, s.DB, id)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	perm, err := s.permission(ctx, s.DB, u, sc)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if !atLeast(perm, PermEditFull) {
		s.answer(w, r, nil, failure{status: http.StatusForbidden, detail: "Недостаточно прав для изменения шаблонов"})
		return
	}
	tag, err := s.DB.Exec(ctx, `DELETE FROM scenario_entity_pack_link WHERE scenario_id = $1 AND pack_id = $2`, id, pack)
	if err == nil && tag.RowsAffected() == 0 {
		err = failure{status: http.StatusNotFound, detail: "Link not found"}
	}
	s.answer(w, r, map[string]bool{"ok": true}, err)
}
