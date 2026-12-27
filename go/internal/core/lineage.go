package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Связка объекта заготовки с его копией в запущенном сценарии (entity_lineage.py): показать
// обе стороны, перенести поля туда или обратно, поправить одну из сторон, завести в заготовке
// объект, добавленный уже в игре.

// lineageKind — вид объекта: таблица, поля, которые переносятся, фронт и поле стола.
type lineageKind struct {
	table   string
	fields  []string // _SYNC_ATTRS, которые есть у модели, в том же порядке
	front   string   // вид участника фронта; "" — во фронт не входит
	session string   // поле снимка для идущих столов; "" — столы не зовём
}

var lineageKinds = map[string]lineageKind{
	"npc": {"npc", []string{"name", "description_for_master", "description_for_players", "data", "tags",
		"icon_url", "img_url"}, FrontNPC, "npcs"},
	"location": {"location", []string{"name", "description_for_master", "description_for_players", "data", "tags",
		"icon_url", "is_shown", "is_start"}, FrontLocation, "locations"},
	"game_item": {"game_item", []string{"name", "description_for_master", "description_for_players", "data", "tags",
		"icon_url", "img_url", "quest_html_mark"}, FrontItem, "items"},
	"character": {"player_character", []string{"name", "short_desc", "story", "data", "tags", "icon_url",
		"img_url"}, "", "characters"},
	"story_beat": {"story_beat", []string{"name", "text_for_master", "text_for_players", "tags", "img_url",
		"order_num"}, FrontStoryBeat, "story_beats"},
	"note":           {"note", []string{"name", "text", "tags", "icon_url", "img_url"}, "", "notes"},
	"counter":        {"counter", []string{"name", "tags"}, FrontCounter, "counters"},
	"obstacle":       {"obstacle", []string{"name", "description_for_master", "description_for_players", "data", "tags"}, "", "obstacles"},
	"scene_exposure": {"scene_exposure", []string{"name", "tags", "order_num"}, "", ""},
}

func (k lineageKind) hero() bool { return k.table == "player_character" }

// scope — условие «объект в сценарии $2».
func (k lineageKind) scope() string {
	if k.hero() {
		return inScenarioHero
	}
	return "scenario_id = $2"
}

// lineageProblem — ValueError сервиса: чтение отвечает на него 404, запись — 400.
type lineageProblem string

func (p lineageProblem) Error() string { return string(p) }

func lineageKindOf(name string) (lineageKind, error) {
	k, ok := lineageKinds[name]
	if !ok {
		return k, lineageProblem("unknown entity_type: " + name)
	}
	return k, nil
}

type lineageOut struct {
	EntityType         string     `json:"entity_type"`
	PrepScenarioID     *uuid.UUID `json:"prep_scenario_id"`
	PrepScenarioName   *string    `json:"prep_scenario_name"`
	LaunchedScenarioID *uuid.UUID `json:"launched_scenario_id"`
	CurrentScenarioID  uuid.UUID  `json:"current_scenario_id"`
	CurrentEntityID    uuid.UUID  `json:"current_entity_id"`
	Current            any        `json:"current"`
	Prep               any        `json:"prep"`
	PrepEntityID       *uuid.UUID `json:"prep_entity_id"`
	HasPrepEntity      bool       `json:"has_prep_entity"`
}

func (s *Server) lineageRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /scenarios/{scenario_id}/entity-lineage/{entity_type}/{entity_id}", s.readLineage)
	mux.HandleFunc("POST /scenarios/{scenario_id}/entity-lineage/sync", s.syncLineage)
	mux.HandleFunc("POST /scenarios/{scenario_id}/entity-lineage/patch", s.patchLineage)
	mux.HandleFunc("POST /scenarios/{scenario_id}/entity-lineage/{entity_type}/{entity_id}/ensure-prep", s.ensurePrep)
}

// lineageScenario — сценарий, к которому нужно право; места игрока за столом мало: обе
// стороны показывают тайны мастера.
func (s *Server) lineageScenario(ctx context.Context, u User, id *uuid.UUID, need string) (Scenario, error) {
	if id == nil {
		return Scenario{}, scenarioNotFound
	}
	sc, err := s.scenario(ctx, s.DB, *id)
	if err != nil {
		return sc, err
	}
	_, err = s.RequireScenario(ctx, u, sc, need, false)
	return sc, err
}

// asStatus — ошибка сервиса как ответ с этим кодом.
func asStatus(err error, status int) error {
	var p lineageProblem
	if errors.As(err, &p) {
		return failure{status: status, detail: string(p)}
	}
	return err
}

func (s *Server) readLineage(w http.ResponseWriter, r *http.Request) {
	u, err := s.Who(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	sid, e1 := PathID(r, "scenario_id")
	eid, e2 := PathID(r, "entity_id")
	if err := mergeProblems(e1, e2); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	if _, err := s.lineageScenario(ctx, u, &sid, PermRead); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := s.lineage(ctx, s.DB, sid, r.PathValue("entity_type"), eid)
	s.answer(w, r, out, asStatus(err, http.StatusNotFound))
}

// lineageBody — тело sync и patch: что за объект и ещё одно поле-выбор.
func lineageBody(r *http.Request, extra func(*Body), choice string, options ...string) (uuid.UUID, *Body, string, uuid.UUID, string, error) {
	sid, pathErr := PathID(r, "scenario_id")
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		return sid, nil, "", uuid.Nil, "", err
	}
	b, bodyErr := modelBody(raw)
	if bodyErr != nil {
		return sid, nil, "", uuid.Nil, "", mergeProblems(pathErr, bodyErr)
	}
	b.Required("entity_type")
	kind := b.Str("entity_type", false)
	b.Required("entity_id")
	if b.Has("entity_id") && b.Raw("entity_id") == nil {
		b.bad("entity_id", "uuid_type", "UUID input should be a string, bytes or UUID object")
	}
	id := b.UUID("entity_id")
	b.Required(choice)
	picked := b.Literal(choice, options, false)
	if extra != nil {
		extra(b)
	}
	if err := mergeProblems(pathErr, b.Err()); err != nil {
		return sid, nil, "", uuid.Nil, "", err
	}
	return sid, b, *kind, *id, *picked, nil
}

func (s *Server) syncLineage(w http.ResponseWriter, r *http.Request) {
	u, err := s.Who(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	sid, _, kind, eid, direction, err := lineageBody(r, nil, "direction", "to_prep", "to_launched")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	if _, err := s.lineageScenario(ctx, u, &sid, PermRead); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	known, err := s.lineage(ctx, s.DB, sid, kind, eid)
	if err != nil {
		s.answer(w, r, nil, asStatus(err, http.StatusNotFound))
		return
	}
	target := known.LaunchedScenarioID
	if direction == "to_prep" {
		target = known.PrepScenarioID
	}
	out, err := s.lineageWrite(ctx, u, []*uuid.UUID{target}, kind, sid, eid, func(tx pgx.Tx) error {
		return s.syncFields(ctx, tx, sid, kind, eid, direction)
	})
	s.answer(w, r, out, err)
}

func (s *Server) patchLineage(w http.ResponseWriter, r *http.Request) {
	u, err := s.Who(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	sid, b, kind, eid, side, err := lineageBody(r, func(b *Body) { b.Object("fields") }, "side", "current", "prep")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	var fields orderedFields
	if raw := b.Raw("fields"); raw != nil {
		if fields, err = readOrderedFields(raw); err != nil {
			s.answer(w, r, nil, err)
			return
		}
	}
	ctx := r.Context()
	if _, err := s.lineageScenario(ctx, u, &sid, PermRead); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	known, err := s.lineage(ctx, s.DB, sid, kind, eid)
	if err != nil {
		s.answer(w, r, nil, asStatus(err, http.StatusNotFound))
		return
	}
	target := &sid
	if side == "prep" {
		target = known.PrepScenarioID
	}
	out, err := s.lineageWrite(ctx, u, []*uuid.UUID{target}, kind, sid, eid, func(tx pgx.Tx) error {
		return s.patchFields(ctx, tx, sid, kind, eid, side, fields)
	})
	s.answer(w, r, out, err)
}

func (s *Server) ensurePrep(w http.ResponseWriter, r *http.Request) {
	u, err := s.Who(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	sid, e1 := PathID(r, "scenario_id")
	eid, e2 := PathID(r, "entity_id")
	if err := mergeProblems(e1, e2); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	sc, err := s.lineageScenario(ctx, u, &sid, PermRead)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	targets := []*uuid.UUID{&sid}
	if sc.SourceScenarioID != nil {
		targets = append(targets, sc.SourceScenarioID)
	}
	kind := r.PathValue("entity_type")
	out, err := s.lineageWrite(ctx, u, targets, kind, sid, eid, func(tx pgx.Tx) error {
		return s.ensurePrepEntity(ctx, tx, r, sid, kind, eid)
	})
	s.answer(w, r, out, err)
}

// lineageWrite — правка в сценариях targets: право нужно на каждый, живая игра — в свой черёд.
// Ошибка сервиса — 400; ответ — связка, прочитанная заново.
func (s *Server) lineageWrite(ctx context.Context, u User, targets []*uuid.UUID, kind string, sid, eid uuid.UUID,
	change func(pgx.Tx) error) (lineageOut, error) {
	here, err := s.scenario(ctx, s.DB, sid)
	if err != nil {
		return lineageOut{}, err
	}
	if here.IsTest {
		for _, t := range targets {
			if t != nil && *t != sid {
				return lineageOut{}, testKeepsPrep
			}
		}
	}
	touched := make([]Scenario, 0, len(targets))
	ids := make([]uuid.UUID, 0, len(targets))
	for _, t := range targets {
		sc, err := s.lineageScenario(ctx, u, t, PermEditPartial)
		if err != nil {
			return lineageOut{}, err
		}
		touched = append(touched, sc)
		ids = append(ids, sc.ID)
	}
	release, err := s.LiveQueue(ctx, ids...)
	defer release()
	if err != nil {
		return lineageOut{}, err
	}
	out, err := inTx(ctx, s, func(tx pgx.Tx) (lineageOut, error) {
		if err := change(tx); err != nil {
			return lineageOut{}, err
		}
		return s.lineage(ctx, tx, sid, kind, eid)
	})
	if err != nil {
		return out, asStatus(err, http.StatusBadRequest)
	}
	fields := []string{}
	if k, ok := lineageKinds[kind]; ok && k.session != "" {
		fields = []string{k.session}
	}
	// Стол сначала отпускаем: оповещение без Python само встаёт в его очередь.
	release()
	for _, sc := range touched {
		s.notify(ctx, sc, fields, nil)
	}
	return out, nil
}

// entitySource — есть ли объект в сценарии и откуда он скопирован.
func entitySource(ctx context.Context, q querier, k lineageKind, id, scenario uuid.UUID) (*uuid.UUID, bool, error) {
	var source *uuid.UUID
	err := q.QueryRow(ctx, `SELECT source_entity_id FROM `+k.table+` WHERE id = $1 AND `+k.scope(), id, scenario).Scan(&source)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	return source, err == nil, err
}

// lineage — get_entity_lineage: обе стороны объекта и где они лежат.
func (s *Server) lineage(ctx context.Context, q querier, sid uuid.UUID, kindName string, eid uuid.UUID) (lineageOut, error) {
	out := lineageOut{EntityType: kindName, CurrentScenarioID: sid, CurrentEntityID: eid, Current: map[string]any{}}
	k, err := lineageKindOf(kindName)
	if err != nil {
		return out, err
	}
	sc, err := s.scenario(ctx, q, sid)
	if errors.Is(err, scenarioNotFound) {
		return out, lineageProblem("scenario not found")
	}
	if err != nil {
		return out, err
	}
	source, found, err := entitySource(ctx, q, k, eid, sid)
	if err != nil {
		return out, err
	}
	if !found {
		return out, lineageProblem("entity not found")
	}

	var prepEntity *uuid.UUID
	if sc.IsSnapshot {
		out.PrepScenarioID = sc.SourceScenarioID
		out.LaunchedScenarioID = &sc.ID
		if source != nil && out.PrepScenarioID != nil {
			_, ok, err := entitySource(ctx, q, k, *source, *out.PrepScenarioID)
			if err != nil {
				return out, err
			}
			if ok {
				prepEntity = source
			}
		}
	} else {
		out.PrepScenarioID = &sc.ID
		prepEntity = &eid
		if out.LaunchedScenarioID, err = launchedCopyScenario(ctx, q, k, sid, eid); err != nil {
			return out, err
		}
	}

	if out.PrepScenarioID != nil {
		var name string
		err := q.QueryRow(ctx, `SELECT name FROM scenario WHERE id = $1`, *out.PrepScenarioID).Scan(&name)
		if err == nil {
			out.PrepScenarioName = &name
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return out, err
		}
	}
	if out.Current, err = s.lineageCard(ctx, q, kindName, sid, eid); err != nil {
		return out, err
	}
	if prepEntity != nil {
		if out.Prep, err = s.lineageCard(ctx, q, kindName, *out.PrepScenarioID, *prepEntity); err != nil {
			return out, err
		}
		out.PrepEntityID, out.HasPrepEntity = prepEntity, true
	} else {
		out.PrepEntityID = source
	}
	return out, nil
}

// launchedCopyScenario — сценарий какой-нибудь копии объекта заготовки вне её самой.
func launchedCopyScenario(ctx context.Context, q querier, k lineageKind, sid, eid uuid.UUID) (*uuid.UUID, error) {
	var scenario *uuid.UUID
	var err error
	if k.hero() {
		var copy uuid.UUID
		err = q.QueryRow(ctx, `SELECT pc.id FROM player_character pc
			JOIN character_scenario cs ON cs.character_id = pc.id
			WHERE cs.scenario_id <> $1 AND pc.source_entity_id = $2 LIMIT 1`, sid, eid).Scan(&copy)
		if err == nil {
			err = q.QueryRow(ctx, `SELECT scenario_id FROM character_scenario WHERE character_id = $1 LIMIT 1`, copy).Scan(&scenario)
		}
	} else {
		err = q.QueryRow(ctx, `SELECT scenario_id FROM `+k.table+` WHERE scenario_id <> $1 AND source_entity_id = $2 LIMIT 1`,
			sid, eid).Scan(&scenario)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return scenario, err
}

// lineageCard — объект так, как его отдаёт его же карточка, без версии.
func (s *Server) lineageCard(ctx context.Context, q querier, kind string, scenario, id uuid.UUID) (any, error) {
	switch kind {
	case "npc":
		return s.npc(ctx, q, scenario, id)
	case "location":
		return s.locationCard(ctx, q, scenario, id)
	case "game_item":
		return s.item(ctx, q, scenario, id)
	case "character":
		return s.character(ctx, q, scenario, id)
	case "story_beat":
		return s.storyBeat(ctx, q, scenario, id)
	case "note":
		return s.note(ctx, q, scenario, id)
	case "counter":
		return s.counter(ctx, q, scenario, id)
	case "obstacle":
		var o obstacleOut
		var data *string
		err := q.QueryRow(ctx, `SELECT id, name, tags, description_for_master, description_for_players, data::text
			FROM obstacle WHERE id = $1 AND scenario_id = $2`, id, scenario).
			Scan(&o.ID, &o.Name, &o.Tags, &o.DescriptionForMaster, &o.DescriptionForPlayers, &data)
		o.Data = jsonObject(data)
		return o, err
	case "scene_exposure":
		list, err := exposuresOf(ctx, q, "id", []uuid.UUID{id})
		if err != nil {
			return nil, err
		}
		if found := list[id]; len(found) > 0 {
			return found[0], nil
		}
		return nil, pgx.ErrNoRows
	}
	return nil, lineageProblem("unknown entity_type: " + kind)
}

// columnKind — как писать значение в колонку.
func columnKind(col string) string {
	switch col {
	case "data", "tags":
		return "json"
	case "order_num":
		return "int"
	case "is_shown", "is_start":
		return "bool"
	}
	return "text"
}

// syncFields — sync_entity_lineage: поля одной стороны на другую. Пустое значение не
// переносится, кроме data и tags.
func (s *Server) syncFields(ctx context.Context, tx pgx.Tx, sid uuid.UUID, kindName string, eid uuid.UUID, direction string) error {
	lin, err := s.lineage(ctx, tx, sid, kindName, eid)
	if err != nil {
		return err
	}
	k := lineageKinds[kindName]
	var src, dst uuid.UUID
	var srcOK, dstOK bool
	var srcScenario, dstScenario uuid.UUID
	if direction == "to_prep" {
		if lin.PrepEntityID == nil || lin.PrepScenarioID == nil {
			return lineageProblem("prep entity missing")
		}
		src, dst, srcScenario, dstScenario = eid, *lin.PrepEntityID, sid, *lin.PrepScenarioID
		if _, srcOK, err = entitySource(ctx, tx, k, src, sid); err != nil {
			return err
		}
		if _, dstOK, err = entitySource(ctx, tx, k, dst, dstScenario); err != nil {
			return err
		}
	} else {
		if lin.PrepEntityID == nil || lin.LaunchedScenarioID == nil {
			return lineageProblem("launched entity missing")
		}
		src, dstScenario = *lin.PrepEntityID, *lin.LaunchedScenarioID
		if lin.PrepScenarioID != nil {
			srcScenario = *lin.PrepScenarioID
			if _, srcOK, err = entitySource(ctx, tx, k, src, *lin.PrepScenarioID); err != nil {
				return err
			}
		}
		err := tx.QueryRow(ctx, `SELECT id FROM `+k.table+` WHERE `+k.scope()+` AND source_entity_id = $1 LIMIT 1`,
			src, dstScenario).Scan(&dst)
		if errors.Is(err, pgx.ErrNoRows) {
			return lineageProblem("launched copy not found")
		}
		if err != nil {
			return err
		}
		dstOK = true
	}
	if !srcOK || !dstOK {
		return lineageProblem("entities not found for sync")
	}

	before, err := lineageTags(ctx, tx, k, dst)
	if err != nil {
		return err
	}
	same, err := sameRules(ctx, tx, srcScenario, dstScenario)
	if err != nil {
		return err
	}
	sets := make([]string, 0, len(k.fields))
	for _, col := range k.fields {
		if col == "data" && !same {
			continue // поля правил понятны только своей системе
		}
		if columnKind(col) == "json" {
			// None в колонке JSON SQLAlchemy пишет как JSON null, но только если значение менялось.
			sets = append(sets, fmt.Sprintf(`%[1]s = CASE WHEN s.%[1]s IS NULL AND d.%[1]s IS NULL THEN NULL
				ELSE coalesce(s.%[1]s, 'null'::json) END`, col))
		} else {
			sets = append(sets, fmt.Sprintf(`%[1]s = coalesce(s.%[1]s, d.%[1]s)`, col))
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE `+k.table+` AS d SET `+strings.Join(sets, ", ")+`
		FROM `+k.table+` AS s WHERE d.id = $1 AND s.id = $2`, dst, src); err != nil {
		return err
	}
	return entityWritten(ctx, tx, k, dst, dstScenario, before)
}

// lineageTags — теги объекта до записи.
func lineageTags(ctx context.Context, tx pgx.Tx, k lineageKind, id uuid.UUID) ([]string, error) {
	var raw *string
	if err := tx.QueryRow(ctx, `SELECT tags::text FROM `+k.table+` WHERE id = $1`, id).Scan(&raw); err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, nil
	}
	return tagList(*raw), nil
}

// entityWritten — что хуки Python делают после правки объекта: фронты по тегам и отметка правки.
func entityWritten(ctx context.Context, tx pgx.Tx, k lineageKind, id, scenario uuid.UUID, before []string) error {
	if k.front != "" {
		after, err := lineageTags(ctx, tx, k, id)
		if err != nil {
			return err
		}
		var owner *uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT scenario_id FROM `+k.table+` WHERE id = $1`, id).Scan(&owner); err != nil {
			return err
		}
		if owner != nil {
			if err := FrontTags(ctx, tx, *owner, k.front, id, before, after); err != nil {
				return err
			}
		}
	}
	if k.hero() {
		_, err := tx.Exec(ctx, `
			UPDATE scenario SET edited_at = now()
			WHERE id IN (SELECT scenario_id FROM character_scenario WHERE character_id = $1)
			  AND NOT coalesce(is_session_snapshot, false) AND source_scenario_id IS NULL
			  AND (edited_at IS NULL OR edited_at < now() - interval '1 minute')`, id)
		return err
	}
	return TouchEdited(ctx, tx, scenario)
}

// orderedFields — поля правки в присланном порядке.
type orderedFields []struct {
	name  string
	value json.RawMessage
}

func readOrderedFields(raw json.RawMessage) (orderedFields, error) {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	var out orderedFields
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, err
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		name := t.(string)
		replaced := false
		for i := range out {
			if out[i].name == name {
				out[i].value, replaced = v, true
			}
		}
		if !replaced {
			out = append(out, struct {
				name  string
				value json.RawMessage
			}{name, v})
		}
	}
	return out, nil
}

// patchFields — patch_entity_lineage_fields: поля одной стороны как прислали.
func (s *Server) patchFields(ctx context.Context, tx pgx.Tx, sid uuid.UUID, kindName string, eid uuid.UUID, side string, fields orderedFields) error {
	lin, err := s.lineage(ctx, tx, sid, kindName, eid)
	if err != nil {
		return err
	}
	k := lineageKinds[kindName]
	target, scenario := eid, sid
	if side == "prep" {
		if lin.PrepEntityID == nil || lin.PrepScenarioID == nil {
			return lineageProblem("prep entity not linked")
		}
		target, scenario = *lin.PrepEntityID, *lin.PrepScenarioID
	}
	if _, ok, err := entitySource(ctx, tx, k, target, scenario); err != nil {
		return err
	} else if !ok {
		return lineageProblem("entity not found")
	}

	var sets []string
	args := []any{target}
	for _, f := range fields {
		if !containsStr(k.fields, f.name) {
			continue
		}
		if f.name == "data" {
			// Карточку другой стороны не вписать, если у той другие правила.
			if ok, err := fitsRules(ctx, tx, scenario, f.value); err != nil {
				return err
			} else if !ok {
				return lineageProblem("У заготовки и запущенного сценария разные правила: поля правил между ними не переносятся")
			}
		}
		expr, value, err := columnValue(f.name, f.value, len(args)+1)
		if err != nil {
			return err
		}
		sets = append(sets, f.name+" = "+expr)
		args = append(args, value)
	}
	if len(sets) == 0 {
		return nil
	}
	before, err := lineageTags(ctx, tx, k, target)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE `+k.table+` SET `+strings.Join(sets, ", ")+` WHERE id = $1`, args...); err != nil {
		return err
	}
	return entityWritten(ctx, tx, k, target, scenario, before)
}

// columnValue — выражение SET и значение для колонки col из присланного JSON.
func columnValue(col string, raw json.RawMessage, n int) (string, any, error) {
	bad := lineageProblem("invalid value for " + col)
	param := fmt.Sprintf("$%d", n)
	switch columnKind(col) {
	case "json":
		// null в колонку, где было пусто, ничего не меняет; иначе это JSON null.
		return fmt.Sprintf(`CASE WHEN %[1]s IS NULL AND %[2]s::text::jsonb = 'null'::jsonb THEN NULL ELSE %[2]s::text::json END`, col, param),
			string(raw), nil
	case "int":
		var v *int
		if json.Unmarshal(raw, &v) != nil || v == nil {
			return "", nil, bad
		}
		return param, *v, nil
	case "bool":
		var v *bool
		if json.Unmarshal(raw, &v) != nil {
			return "", nil, bad
		}
		return param, v, nil
	}
	var v *string
	if json.Unmarshal(raw, &v) != nil || (v == nil && col == "name") {
		return "", nil, bad
	}
	return param, v, nil
}

// ensurePrepEntity — ensure_prep_entity: объект, заведённый уже в игре, получает пару в заготовке.
func (s *Server) ensurePrepEntity(ctx context.Context, tx pgx.Tx, r *http.Request, sid uuid.UUID, kindName string, eid uuid.UUID) error {
	sc, err := s.scenario(ctx, tx, sid)
	if err != nil && !errors.Is(err, scenarioNotFound) {
		return err
	}
	if err != nil || !sc.IsSnapshot {
		return lineageProblem("only launched scenario entities supported")
	}
	if sc.SourceScenarioID == nil {
		return lineageProblem("prep scenario unknown")
	}
	prep := *sc.SourceScenarioID
	k, err := lineageKindOf(kindName)
	if err != nil {
		return err
	}
	source, ok, err := entitySource(ctx, tx, k, eid, sid)
	if err != nil {
		return err
	}
	if !ok {
		return lineageProblem("entity not found")
	}
	if source != nil {
		if _, ok, err := entitySource(ctx, tx, k, *source, prep); err != nil || ok {
			return err
		}
	}

	// Пустые поля не переносятся: у новой строки там будет то, что ставит модель.
	tags, err := lineageTags(ctx, tx, k, eid)
	if err != nil {
		return err
	}
	if tags, err = NewTags(ctx, tx, r, prep, tags); err != nil {
		return err
	}
	var tagText *string
	if tags != nil {
		t := jsonText(tags)
		tagText = &t
	}
	newID := uuid.New()
	cols := []string{"id"}
	vals := []string{"$1"}
	args := []any{newID, eid, tagText}
	if !k.hero() {
		cols, vals = append(cols, "scenario_id"), append(vals, "$4")
		args = append(args, prep)
	}
	for _, col := range k.fields {
		cols = append(cols, col)
		switch {
		case col == "tags":
			vals = append(vals, "$3::text::json")
		case col == "data":
			vals = append(vals, `CASE WHEN data::text = 'null' THEN NULL ELSE data END`)
		case col == "is_shown" || col == "is_start":
			vals = append(vals, "coalesce("+col+", false)")
		default:
			vals = append(vals, col)
		}
	}
	if k.table == "counter" {
		cols, vals = append(cols, "value"), append(vals, "0")
	}
	if _, err := tx.Exec(ctx, `INSERT INTO `+k.table+` (`+strings.Join(cols, ", ")+`)
		SELECT `+strings.Join(vals, ", ")+` FROM `+k.table+` WHERE id = $2`, args...); err != nil {
		return err
	}
	if k.hero() {
		if _, err := tx.Exec(ctx, `INSERT INTO character_scenario (character_id, scenario_id, origin) VALUES ($1, $2, 'native')`,
			newID, prep); err != nil {
			return err
		}
	}
	// Заготовка могла с тех пор сменить правила: новый объект живёт уже по ним.
	if err := s.adoptSheet(ctx, tx, k.table, newID, sid, prep); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE `+k.table+` SET source_entity_id = $2 WHERE id = $1`, eid, newID); err != nil {
		return err
	}
	if k.front != "" && len(tags) > 0 {
		if err := FrontTags(ctx, tx, prep, k.front, newID, nil, tags); err != nil {
			return err
		}
	}
	return TouchEdited(ctx, tx, prep, sid)
}
