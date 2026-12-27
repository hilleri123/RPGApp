package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Система правил сценария: без неё заготовку не создать, а сменить её можно.
//
// При смене меняется только data объектов: имена, описания, картинки, теги и связи остаются. Новую data
// отдаёт сервис правил (/convert): чистый лист, а у родственных игр (разновидности GUMSHOE) — перенесённые
// поля. Прежняя ложится рядом, в колонку rule_sheets, и вернётся, если вернуть прежнюю систему.
//
// Меняют правила только в заготовке. Запущенная копия живёт по своим, поэтому между ней и заготовкой с
// другими правилами data не переносится (lineage.go).

var (
	pickRules  = failure{status: http.StatusBadRequest, detail: "Выберите систему правил"}
	rulesFixed = failure{status: http.StatusConflict,
		detail: "По этому сценарию уже играют, правила в нём не сменить. Смените их в заготовке и запустите её заново"}
)

// Столько карточек спрашиваем за раз: ответ должен уложиться в срок сервиса правил.
const convertBatch = 100

// ruleSheets — у чьей data есть хозяин-правила: таблица и имя карточки у сервиса правил. Полей правил у
// локаций, контейнеров и кошельков нет ни в одной системе.
var ruleSheets = []struct{ table, entity string }{
	{"npc", "npc"}, {"game_item", "item"}, {"player_character", "character"}, {"obstacle", "obstacle"},
}

// activePacks — связи с наборами шаблонов, которые подходят правилам сценария. Общий набор чужой системы
// остаётся привязанным, но не действует: вернут прежние правила — снова заработает.
const activePacks = `(SELECT l.* FROM scenario_entity_pack_link l JOIN entity_pack k ON k.id = l.pack_id
	JOIN scenario s ON s.id = l.scenario_id
	WHERE coalesce(s.rule_id_str, '') = '' OR coalesce(k.rule_id_str, '') IN ('', s.rule_id_str))`

// ownMark — набор p заведён самому сценарию, а не взят из общих.
const ownMark = `(coalesce(p.tags, '[]')::jsonb ? 'default' OR p.name LIKE 'Default templates for %')`

// mainPackFirst — порядок наборов сценария (l — привязка, p — набор), первым идёт основной: в него попадают новые
// шаблоны. Номер почти у всех привязок нулевой, и у Python основным становился случайный. Свой набор важнее общего.
// У старых копий сценария своих два — её и оригинала, и к набору оригинала привязано больше сценариев.
const mainPackFirst = `l.order_num, NOT ` + ownMark + `,
	(SELECT count(*) FROM scenario_entity_pack_link o WHERE o.pack_id = p.id), l.id`

// ownRows — строки table, чьи поля правил ведёт сценарий $1. Персонаж, который есть и в другом сценарии или
// числится за заявкой игрока, живёт по их правилам.
func ownRows(table string) string {
	if table != "player_character" {
		return `scenario_id = $1`
	}
	return `id IN (SELECT character_id FROM character_scenario WHERE scenario_id = $1)
		AND NOT EXISTS (SELECT 1 FROM character_scenario o WHERE o.character_id = t.id AND o.scenario_id <> $1)
		AND NOT EXISTS (SELECT 1 FROM character_application a WHERE a.player_character_id = t.id)`
}

// systemList — системы правил, которые знает ядро, списком для SQL.
var systemList = func() string {
	ids := make([]string, 0, len(Systems))
	for id := range Systems {
		ids = append(ids, `'`+id+`'`)
	}
	slices.Sort(ids)
	return strings.Join(ids, ", ")
}()

// foreignMark — data помечена другими, известными ядру правилами: перемаркировать её нельзя, только перевести.
func foreignMark(mark, to string) bool {
	_, known := Systems[mark]
	return known && mark != to
}

type sheetRow struct {
	table, entity string
	id            uuid.UUID
	data, saved   ordered
}

// pickedRules — какие правила просит правка сценария: nil — прежние.
func pickedRules(r *http.Request, sc Scenario) (*string, error) {
	now := orDefault(sc.RuleID, "")
	asked, ok := formValue(r, "rule_id_str")
	if !ok {
		// Поля нет — правила не трогают. Пустое поле — просят остаться без правил.
		if formHas(r, "rule_id_str") && !sc.IsSnapshot {
			return nil, pickRules
		}
		return nil, nil
	}
	if asked == now {
		return nil, nil
	}
	if sc.IsSnapshot {
		return nil, rulesFixed
	}
	if _, err := checkedRule(&asked); err != nil {
		return nil, err
	}
	return &asked, nil
}

// changeRules переводит заготовку на правила to.
func (s *Server) changeRules(ctx context.Context, tx pgx.Tx, scenario uuid.UUID, name, to string) error {
	var was *string
	if err := tx.QueryRow(ctx, `SELECT rule_id_str FROM scenario WHERE id = $1 FOR UPDATE`, scenario).Scan(&was); err != nil {
		return err
	}
	from := orDefault(was, "")
	if from == to {
		return nil
	}
	if _, err := tx.Exec(ctx, `UPDATE scenario SET rule_id_str = $2 WHERE id = $1`, scenario, to); err != nil {
		return err
	}
	packs, err := ownPack(ctx, tx, scenario, from)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE entity_pack SET rule_id_str = $2 WHERE id = ANY($1)`, packs, to); err != nil {
		return err
	}

	var rows []sheetRow
	for _, k := range ruleSheets {
		template := `scenario_id IS NULL AND `
		if k.table == "player_character" {
			template = ``
		}
		if err := readSheets(ctx, tx, &rows, k.table, k.entity, ownRows(k.table), scenario); err != nil {
			return err
		}
		if k.table == "obstacle" {
			continue // шаблонов у препятствий нет
		}
		template += `id IN (SELECT entity_id FROM entity_pack_member WHERE pack_id = ANY($1) AND entity_kind = '` + k.table + `')
			AND NOT EXISTS (SELECT 1 FROM entity_pack_member o WHERE o.entity_id = t.id AND o.pack_id <> ALL($1))`
		if err := readSheets(ctx, tx, &rows, k.table, k.entity, template, packs); err != nil {
			return err
		}
	}
	if err := s.convertSheets(ctx, tx, rows, from, to); err != nil {
		return err
	}
	// У локаций своих полей правил нет, только пометка, чьи они.
	if _, err := tx.Exec(ctx, `UPDATE location SET data = jsonb_set(data::jsonb, '{rule_id_str}', to_jsonb($2::text))::json
		WHERE scenario_id = $1 AND json_typeof(data) = 'object' AND data->>'rule_id_str' <> $2`, scenario, to); err != nil {
		return err
	}
	_, err = defaultPack(ctx, tx, scenario, name, &to)
	return err
}

// ownPack — основной набор шаблонов сценария, который переедет на новые правила вместе с ним. Если по нему живёт
// кто-то ещё (запущенная игра, прежняя копия сценария), набор остаётся им, а сценарий получает собственную копию.
func ownPack(ctx context.Context, tx pgx.Tx, scenario uuid.UUID, from string) ([]uuid.UUID, error) {
	var pack uuid.UUID
	var shared bool
	err := tx.QueryRow(ctx, `SELECT p.id, EXISTS (
				SELECT 1 FROM scenario_entity_pack_link o WHERE o.pack_id = p.id AND o.scenario_id <> $1) AS shared
		FROM entity_pack p JOIN scenario_entity_pack_link l ON l.pack_id = p.id AND l.scenario_id = $1
		WHERE p.rule_id_str = $2 AND `+ownMark+`
		ORDER BY shared, `+mainPackFirst+` LIMIT 1`, scenario, from).Scan(&pack, &shared)
	if errors.Is(err, pgx.ErrNoRows) {
		return []uuid.UUID{}, nil
	}
	if err != nil || !shared {
		return []uuid.UUID{pack}, err
	}
	fresh := uuid.New()
	c := &cloner{ctx: ctx, tx: tx, src: scenario, dst: scenario, rule: &from, mapT: "clone_map"}
	if err := c.copyPack(pack, fresh, &from); err != nil {
		return nil, err
	}
	_, err = tx.Exec(ctx, `DELETE FROM scenario_entity_pack_link WHERE scenario_id = $1 AND pack_id = $2`, scenario, pack)
	return []uuid.UUID{fresh}, err
}

func readSheets(ctx context.Context, tx pgx.Tx, into *[]sheetRow, table, entity, where string, arg any) error {
	rows, err := tx.Query(ctx, `SELECT id, data::text, rule_sheets::text FROM `+table+` t WHERE `+where+` ORDER BY id FOR UPDATE`, arg)
	if err != nil {
		return err
	}
	found, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (sheetRow, error) {
		row := sheetRow{table: table, entity: entity}
		var data, saved *string
		err := r.Scan(&row.id, &data, &saved)
		row.data, row.saved = parseOrdered(data), parseOrdered(saved)
		return row, err
	})
	*into = append(*into, found...)
	return err
}

// split — поля правил отдельно от того, что ядро держит в data само: оно с подчёркивания (_history).
func (o ordered) split() (rule, own ordered) {
	for _, f := range o {
		switch {
		case strings.HasPrefix(f.key, "_"):
			own = append(own, f)
		case f.key != "rule_id_str":
			rule = append(rule, f)
		}
	}
	return rule, own
}

// convertSheets меняет data карточек на data по правилам to.
func (s *Server) convertSheets(ctx context.Context, tx pgx.Tx, rows []sheetRow, from, to string) error {
	if len(rows) == 0 {
		return nil
	}
	type foreign struct {
		Entity string  `json:"entity"`
		From   string  `json:"from"`
		Data   ordered `json:"data"`
	}
	next := make([]ordered, len(rows))
	saved := make([]ordered, len(rows))
	var ask []foreign
	var asked []int
	for i, row := range rows {
		fields, _ := row.data.split()
		// Карточка сама помнит свои правила: сценарий без правил мог приехать из архива с заполненными.
		was := row.data.str("rule_id_str")
		if was == "" {
			was = from
		}
		saved[i] = row.saved
		switch old := row.saved.get(to); {
		case was == to, was == "" && len(fields) > 0:
			next[i] = fields
			continue
		case old != nil:
			next[i], _ = parseOrderedRaw(old).split()
		default:
			if fields == nil {
				fields = ordered{}
			}
			ask, asked = append(ask, foreign{row.entity, was, fields}), append(asked, i)
		}
		saved[i] = saved[i].without(to)
		if was != "" && len(fields) > 0 {
			saved[i] = saved[i].set(was, fields)
		}
	}
	for part := range slices.Chunk(ask, convertBatch) {
		var got []json.RawMessage
		if err := s.Rules.Ask(ctx, "/convert", map[string]any{"system": to, "cards": part}, &got); err != nil {
			return err
		}
		if len(got) != len(part) {
			return rulesDown
		}
		for _, raw := range got {
			next[asked[0]], _ = parseOrderedRaw(raw).split()
			asked = asked[1:]
		}
	}

	batch := &pgx.Batch{}
	for i, row := range rows {
		_, own := row.data.split()
		data := append(append(ordered{}, next[i]...), own...).set("rule_id_str", to)
		var keep *string
		if len(saved[i]) > 0 {
			text := jsonText(saved[i])
			keep = &text
		}
		batch.Queue(`UPDATE `+row.table+` SET data = $2::text::json, rule_sheets = $3::text::json WHERE id = $1`,
			row.id, jsonText(data), keep)
	}
	return tx.SendBatch(ctx, batch).Close()
}

func rulesOf(ctx context.Context, q querier, scenario uuid.UUID) (string, error) {
	var rule string
	err := q.QueryRow(ctx, `SELECT coalesce(rule_id_str, '') FROM scenario WHERE id = $1`, scenario).Scan(&rule)
	return rule, err
}

// sameRules — оба сценария идут по одним правилам: их карточки можно переносить туда и обратно.
func sameRules(ctx context.Context, q querier, a, b uuid.UUID) (bool, error) {
	one, err := rulesOf(ctx, q, a)
	if err != nil {
		return false, err
	}
	two, err := rulesOf(ctx, q, b)
	return one == two, err
}

// fitsRules — присланная data не помечена чужими для сценария правилами.
func fitsRules(ctx context.Context, q querier, scenario uuid.UUID, data json.RawMessage) (bool, error) {
	mark := parseOrderedRaw(data).str("rule_id_str")
	if mark == "" {
		return true, nil
	}
	rule, err := rulesOf(ctx, q, scenario)
	return rule == "" || rule == mark, err
}

// adoptSheet переводит карточку, только что скопированную из сценария source в сценарий target, если
// правила у них разные.
func (s *Server) adoptSheet(ctx context.Context, tx pgx.Tx, table string, id, source, target uuid.UUID) error {
	from, err := rulesOf(ctx, tx, source)
	if err != nil {
		return err
	}
	to, err := rulesOf(ctx, tx, target)
	if err != nil || from == to || to == "" {
		return err
	}
	for _, k := range ruleSheets {
		if k.table != table {
			continue
		}
		var rows []sheetRow
		if err := readSheets(ctx, tx, &rows, k.table, k.entity, `id = $1`, id); err != nil {
			return err
		}
		return s.convertSheets(ctx, tx, rows, from, to)
	}
	return nil
}

// adoptForeign переводит карточки сценария, которые приехали с чужими правилами: переносом кампании или в копии
// заготовки, где такие остались.
func (s *Server) adoptForeign(ctx context.Context, tx pgx.Tx, scenario uuid.UUID) error {
	to, err := rulesOf(ctx, tx, scenario)
	if err != nil || to == "" {
		return err
	}
	var rows []sheetRow
	for _, k := range ruleSheets {
		where := ownRows(k.table) + ` AND data->>'rule_id_str' IN (` + systemList + `) AND data->>'rule_id_str' <> (
			SELECT rule_id_str FROM scenario WHERE id = $1)`
		if err := readSheets(ctx, tx, &rows, k.table, k.entity, where, scenario); err != nil {
			return err
		}
	}
	return s.convertSheets(ctx, tx, rows, "", to)
}

// adoptData — data шаблона чужих правил по правилам to: копия шаблона в игре живёт по правилам сценария.
func (s *Server) adoptData(ctx context.Context, entity string, data map[string]any, to string) (map[string]any, error) {
	from, _ := data["rule_id_str"].(string)
	if to == "" || !foreignMark(from, to) {
		return data, nil
	}
	var got []map[string]any
	card := map[string]any{"entity": entity, "from": from, "data": data}
	if err := s.Rules.Ask(ctx, "/convert", map[string]any{"system": to, "cards": []any{card}}, &got); err != nil {
		return nil, err
	}
	if len(got) != 1 {
		return nil, rulesDown
	}
	return got[0], nil
}

// lobbiesFollowRules — лобби хранит слепок выбранной заготовки. Правила сменились — слепок берём заново, а
// персонажей заявок снимаем: они сделаны по прежним.
func (s *Server) lobbiesFollowRules(ctx context.Context, scenario uuid.UUID) error {
	iter := s.Redis.Scan(ctx, 0, lobbyPrefix+":*", 0).Iterator()
	for iter.Next(ctx) {
		id := strings.TrimPrefix(iter.Val(), lobbyPrefix+":")
		doc, err := s.lobbyDoc(ctx, id)
		if err != nil || doc == nil || doc.object("scenario").str("id") != scenario.String() {
			continue
		}
		payload, err := s.scenarioByID(ctx, s.DB, scenario)
		if err != nil {
			return err
		}
		heroes, err := s.heroesOf(ctx, s.DB, scenario)
		if err != nil {
			return err
		}
		players, err := s.lobbyList(ctx, id, "players")
		if err != nil {
			return err
		}
		for i, p := range players {
			if p.str("application_id") != "" {
				players[i] = p.without("character_id").without("application_id").without("character").set("is_ready", false)
			}
		}
		if err := s.setLobbyList(ctx, id, "players", players); err != nil {
			return err
		}
		for _, f := range []struct {
			name  string
			value any
		}{{"scenario", payload}, {"characters", heroes}, {"imported_characters", []any{}}} {
			if err := s.setLobbyField(ctx, id, f.name, f.value); err != nil {
				return err
			}
		}
		if err := s.broadcastLobby(ctx, id); err != nil {
			return err
		}
	}
	return iter.Err()
}
