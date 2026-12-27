package core

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Копия сценария с новыми id и пересчитанными ссылками — app/services/scenario_cloner.py.
// Строки копирует сама база (INSERT … SELECT), поэтому значения не ходят через Go и доезжают
// байт в байт. Соответствие старых id новым лежит во временной таблице clone_map до конца
// транзакции, как IdMap у Python.

type cloner struct {
	ctx  context.Context
	tx   pgx.Tx
	src  uuid.UUID
	dst  uuid.UUID
	rule *string // правила сценария: ими помечается data каждой копии (stamp_entity_data)
	mapT string  // таблица соответствия
}

// run выполняет запрос, подставив :src, :dst и :rule.
func (c *cloner) run(q string) error {
	var args []any
	for _, p := range []struct {
		name string
		val  any
		cast string
	}{{":src", c.src, "::uuid"}, {":dst", c.dst, "::uuid"}, {":rule", c.rule, "::text"}} {
		if strings.Contains(q, p.name) {
			args = append(args, p.val)
			q = strings.ReplaceAll(q, p.name, fmt.Sprintf("$%d%s", len(args), p.cast))
		}
	}
	q = strings.ReplaceAll(q, "clone_map", c.mapT)
	_, err := c.tx.Exec(c.ctx, q, args...)
	return err
}

func (c *cloner) runAll(qs ...string) error {
	for _, q := range qs {
		if err := c.run(q); err != nil {
			return fmt.Errorf("клон: %w\n%s", err, q)
		}
	}
	return nil
}

// remap — новый id для старого, NULL если старого нет в карте.
func remap(col string) string {
	return fmt.Sprintf("(SELECT new FROM clone_map WHERE old = %s)", col)
}

// jsonTruthy — значение JSON, которое Python считает истинным: не null, не пустое.
func jsonTruthy(col string) string {
	return fmt.Sprintf(`(%[1]s IS NOT NULL AND %[1]s::jsonb NOT IN ('null', '{}', '[]', '""', '0', 'false'))`, col)
}

// stamp — data с ключом rule_id_str (stamp_entity_data). Порядок ключей сохраняется: json_each
// отдаёт их как записаны, а новый ключ встаёт в конец.
func stamp(col string) string {
	return fmt.Sprintf(`CASE WHEN coalesce(:rule, '') <> '' AND json_typeof(%[1]s) = 'object' THEN
		coalesce((SELECT json_object_agg(e.k, e.v ORDER BY e.n) FROM (
			SELECT x.k, CASE WHEN x.k = 'rule_id_str' THEN to_json(:rule) ELSE x.v END AS v, x.n
			FROM json_each(%[1]s) WITH ORDINALITY AS x(k, v, n)
			UNION ALL SELECT 'rule_id_str', to_json(:rule), 9223372036854775807
			WHERE NOT (%[1]s::jsonb ? 'rule_id_str')) e), %[1]s)
		ELSE %[1]s END`, col)
}

// stampSheet — stamp для полей правил: data другой системы остаётся со своей пометкой, её потом переводит
// adoptForeign.
func stampSheet(col string) string {
	return fmt.Sprintf(`CASE WHEN json_typeof(%[1]s) = 'object' AND %[1]s->>'rule_id_str' IN (%[2]s) THEN %[1]s ELSE %[3]s END`,
		col, systemList, stamp(col))
}

// register заносит в карту строки выборки: старый id → новый.
func register(kind, from string) string {
	return fmt.Sprintf(`INSERT INTO clone_map (old, new, kind) SELECT s.id, gen_random_uuid(), '%s' %s
		ON CONFLICT (old) DO NOTHING`, kind, from)
}

// copyRows — копии строк, занесённых в карту под kind: новый id, старый — в source_entity_id,
// остальные колонки как есть, кроме переопределённых.
func copyRows(table, kind string, cols []string, override map[string]string) string {
	names := []string{"id", "source_entity_id"}
	exprs := []string{"m.new", "s.id"}
	for _, col := range cols {
		names = append(names, `"`+col+`"`)
		if e, ok := override[col]; ok {
			exprs = append(exprs, e)
		} else {
			exprs = append(exprs, valueOf(table, col))
		}
	}
	return fmt.Sprintf(`INSERT INTO %s (%s) SELECT %s FROM %s s JOIN clone_map m ON m.old = s.id AND m.kind = '%s'`,
		table, strings.Join(names, ", "), strings.Join(exprs, ", "), table, kind)
}

// colDefaults — умолчания моделей. SQLAlchemy не пишет NULL в колонку с умолчанием: пустое
// значение копии получает умолчание (у scenario_starts_at это время старта процесса, здесь — сейчас).
var colDefaults = map[string]string{
	"is_shown": "false", "is_start": "false", "name_is_manual": "false", "is_filled": "false", "is_line": "false",
	"sort_order": "0", "value": "0", "order_num": "0", "element_type": "'other'", "priority": "'medium'",
	"is_done": "false", "created_at": "now()", "updated_at": "now()",
}

// valueOf — колонка источника с умолчанием модели.
func valueOf(table, col string) string {
	if table == "map_object_polygon" && col == "is_shown" {
		return `coalesce(s."is_shown", true)`
	}
	if d, ok := colDefaults[col]; ok {
		return `coalesce(s."` + col + `", ` + d + `)`
	}
	return `s."` + col + `"`
}

// Колонки моделей, кроме id и source_entity_id.
var (
	obstacleCols = []string{"scenario_id", "name", "description_for_master", "description_for_players", "data",
		"rule_sheets", "tags"}
	locationCols = []string{"name", "description_for_master", "description_for_players", "is_shown", "is_start",
		"icon_url", "icon_path", "map_url", "image_map_path", "map_width", "map_height", "excalidraw_map_json",
		"sh3d_map_path", "extra_images", "data", "tags", "parent_location_id", "scenario_id"}
	mapObjectCols = []string{"name", "name_is_manual", "source_location_id", "target_location_id", "internal_id",
		"is_shown", "is_filled", "is_line", "alpha", "color", "polygon_list", "icon", "icon_url"}
	npcCols = []string{"copied_from", "name", "description_for_master", "description_for_players", "data",
		"rule_sheets", "tags", "icon_url", "img_url", "scenario_id"}
	itemCols = []string{"copied_from", "name", "description_for_master", "description_for_players", "icon_url",
		"img_url", "data", "rule_sheets", "tags", "quest_html_mark", "scenario_id"}
	heroCols = []string{"copied_from", "name", "short_desc", "story", "data", "rule_sheets", "tags", "icon_url",
		"icon_path", "img_url", "img_path", "location_id", "bound_user_id"}
	noteCols = []string{"parent_note_id", "sort_order", "name", "text", "allowed_character_shown_json", "tags",
		"owner_user_id", "owner_role", "icon_url", "img_url", "scenario_id"}
	counterCols = []string{"name", "description", "tags", "value", "min_value", "max_value", "scenario_id", "character_id"}
	beatCols    = []string{"scenario_id", "name", "order_num", "text_for_master", "text_for_players", "img_url", "tags",
		"parent_story_beat_id"}
	todoCols = []string{"scenario_id", "element_type", "element_id", "element_name", "text", "note", "priority",
		"author_id", "page_url", "screenshot_url", "answer", "done_by", "is_done", "done_at", "created_at", "updated_at"}
)

// cloneScenario — _clone_scenario у Python: копия сценария со всем содержимым.
// Возвращает id копии; карта старых id остаётся в clone_map до конца транзакции.
func cloneScenario(ctx context.Context, tx pgx.Tx, src uuid.UUID, name string, owner uuid.UUID, snapshot bool) (*cloner, error) {
	var rule *string
	var srcName string
	if err := tx.QueryRow(ctx, `SELECT name, rule_id_str FROM scenario WHERE id = $1`, src).Scan(&srcName, &rule); err != nil {
		return nil, err
	}
	if name == "" {
		name = srcName
	}
	c := &cloner{ctx: ctx, tx: tx, src: src, dst: uuid.New(), rule: rule, mapT: "clone_map"}
	if _, err := tx.Exec(ctx, `CREATE TEMP TABLE IF NOT EXISTS clone_map (old uuid PRIMARY KEY, new uuid NOT NULL, kind text NOT NULL)
		ON COMMIT DROP`); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `TRUNCATE clone_map`); err != nil {
		return nil, err
	}
	// У Python created по умолчанию — время запуска процесса; здесь — сейчас.
	if _, err := tx.Exec(ctx, `INSERT INTO scenario (id, name, intro, max_players, rule_id_str, icon_url, color, theme, user_id, data, tags,
			scenario_starts_at, source_scenario_id, is_session_snapshot, created)
		SELECT $2, $3, intro, max_players, rule_id_str, icon_url, color, theme, $4,
			CASE WHEN `+jsonTruthy("data")+` THEN data ELSE '{}' END,
			CASE WHEN `+jsonTruthy("tags")+` THEN tags END,
			coalesce(scenario_starts_at, now()), id, $5, now()
		FROM scenario WHERE id = $1`, src, c.dst, name, owner, snapshot); err != nil {
		return nil, err
	}

	srcLocations := `FROM location s WHERE s.scenario_id = :src`
	srcHeroes := `FROM player_character s JOIN character_scenario cs ON cs.character_id = s.id AND cs.scenario_id = :src`
	srcBeats := `FROM story_beat s WHERE s.scenario_id = :src`
	inKind := func(col, kind string) string {
		return fmt.Sprintf("%s IN (SELECT old FROM clone_map WHERE kind = '%s')", col, kind)
	}
	err := c.runAll(
		register("obstacle", `FROM obstacle s WHERE s.scenario_id = :src`),
		copyRows("obstacle", "obstacle", obstacleCols, map[string]string{"scenario_id": ":dst", "data": stampSheet("s.data")}),

		register("location", srcLocations),
		copyRows("location", "location", locationCols, map[string]string{
			"scenario_id": ":dst", "data": stamp("s.data"), "parent_location_id": remap("s.parent_location_id")}),

		register("map_object", `FROM map_object_polygon s WHERE `+inKind("s.source_location_id", "location")),
		copyRows("map_object_polygon", "map_object", mapObjectCols, map[string]string{
			"source_location_id": remap("s.source_location_id"), "target_location_id": remap("s.target_location_id")}),

		register("npc", `FROM npc s WHERE s.scenario_id = :src`),
		copyRows("npc", "npc", npcCols, map[string]string{"scenario_id": ":dst", "data": stampSheet("s.data")}),

		register("item", `FROM game_item s WHERE s.scenario_id = :src`),
		copyRows("game_item", "item", itemCols, map[string]string{"scenario_id": ":dst", "data": stampSheet("s.data")}),

		register("character", srcHeroes),
		copyRows("player_character", "character", heroCols, map[string]string{
			"data": stampSheet("s.data"), "location_id": remap("s.location_id"), "bound_user_id": "NULL"}),
		`INSERT INTO character_scenario (character_id, scenario_id, origin)
			SELECT new, :dst, 'native' FROM clone_map WHERE kind = 'character'`,

		// Кошельки: остатки переносятся, журнал начинается заново.
		`INSERT INTO wallet (id, character_id, data, version, changed_at)
			SELECT DISTINCT ON (w.character_id) gen_random_uuid(), m.new,
				CASE WHEN `+jsonTruthy("w.data")+` THEN w.data ELSE '{}' END, 1, now()
			FROM wallet w JOIN clone_map m ON m.old = w.character_id AND m.kind = 'character' AND m.new <> m.old
			ORDER BY w.character_id, w.id`,

		// Контейнеры персонажей и NPC, общие контейнеры сценария — со стопками.
		register("container", `FROM inventory s WHERE `+inKind("s.character_id", "character")+` OR `+inKind("s.npc_id", "npc")+
			` OR (s.scenario_id = :src AND s.character_id IS NULL AND s.npc_id IS NULL)`),
		`INSERT INTO inventory (id, scenario_id, name, character_id, npc_id, data, open_to_players, is_default, sort_order,
				membership_token, version, changed_at)
			SELECT m.new, :dst, s.name, `+remap("s.character_id")+`, `+remap("s.npc_id")+`,
				CASE WHEN `+jsonTruthy("s.data")+` THEN s.data ELSE '{}' END,
				coalesce(s.open_to_players, false), coalesce(s.is_default, false), coalesce(s.sort_order, 0),
				gen_random_uuid(), 1, now()
			FROM inventory s JOIN clone_map m ON m.old = s.id AND m.kind = 'container'`,
		`INSERT INTO inventory_item (id, inventory_id, item_id, qty, equipped, stack_key)
			SELECT gen_random_uuid(), mc.new, mi.new, coalesce(l.qty, 1), coalesce(l.equipped, false), l.stack_key
			FROM inventory_item l JOIN clone_map mc ON mc.old = l.inventory_id AND mc.kind = 'container'
			JOIN clone_map mi ON mi.old = l.item_id`,

		// Предметы внутри предметов.
		`INSERT INTO item_ownership (id, item_id, owner_item_id, qty, equipped)
			SELECT gen_random_uuid(), mi.new, mo.new, coalesce(l.qty, 1), coalesce(l.equipped, false)
			FROM item_ownership l JOIN clone_map mo ON mo.old = l.owner_item_id AND mo.kind = 'item'
			JOIN clone_map mi ON mi.old = l.item_id`,

		register("note", `FROM note s WHERE s.scenario_id = :src`),
		copyRows("note", "note", noteCols, map[string]string{"scenario_id": ":dst", "parent_note_id": remap("s.parent_note_id")}),

		register("counter", `FROM counter s WHERE s.scenario_id = :src`),
		copyRows("counter", "counter", counterCols, map[string]string{"scenario_id": ":dst", "character_id": remap("s.character_id")}),

		register("beat", srcBeats),
		copyRows("story_beat", "beat", beatCols, map[string]string{
			"scenario_id": ":dst", "parent_story_beat_id": remap("s.parent_story_beat_id")}),
		`INSERT INTO story_beat_location (story_beat_id, location_id)
			SELECT mb.new, ml.new FROM story_beat_location l
			JOIN clone_map mb ON mb.old = l.story_beat_id AND mb.kind = 'beat'
			JOIN clone_map ml ON ml.old = l.location_id AND ml.kind = 'location'`,
		`INSERT INTO story_beat_npc (story_beat_id, npc_id)
			SELECT mb.new, mn.new FROM story_beat_npc l
			JOIN clone_map mb ON mb.old = l.story_beat_id AND mb.kind = 'beat'
			JOIN clone_map mn ON mn.old = l.npc_id AND mn.kind = 'npc'`,

		// Заготовки сцен у локаций и у сюжетных точек.
		register("exposure", `FROM scene_exposure s WHERE `+inKind("s.location_id", "location")),
		register("exposure", `FROM scene_exposure s WHERE `+inKind("s.story_beat_id", "beat")),
		`INSERT INTO scene_exposure (id, source_entity_id, name, order_num, tags, scenario_id, location_id, story_beat_id)
			SELECT m.new, s.id, s.name, coalesce(s.order_num, 0), CASE WHEN `+jsonTruthy("s.tags")+` THEN s.tags END, :dst,
				CASE WHEN `+inKind("s.location_id", "location")+` THEN `+remap("s.location_id")+` END,
				CASE WHEN `+inKind("s.location_id", "location")+` THEN NULL ELSE `+remap("s.story_beat_id")+` END
			FROM scene_exposure s JOIN clone_map m ON m.old = s.id AND m.kind = 'exposure'`,
		exposureLink("scene_exposure_npc", "npc_id", "npc"),
		exposureLink("scene_exposure_item", "item_id", "item"),
		exposureLink("scene_exposure_obstacle", "obstacle_id", "obstacle"),
		`INSERT INTO scene_exposure_template_npc (id, scene_exposure_id, template_npc_id, qty)
			SELECT gen_random_uuid(), m.new, l.template_npc_id, coalesce(l.qty, 1) FROM scene_exposure_template_npc l
			JOIN clone_map m ON m.old = l.scene_exposure_id AND m.kind = 'exposure'`,
		`INSERT INTO scene_exposure_template_item (id, scene_exposure_id, template_item_id, qty)
			SELECT gen_random_uuid(), m.new, l.template_item_id, coalesce(l.qty, 1) FROM scene_exposure_template_item l
			JOIN clone_map m ON m.old = l.scene_exposure_id AND m.kind = 'exposure'`,
		`INSERT INTO scene_exposure_audio (scene_exposure_id, audio_track_id, volume, "loop", fade_in, fade_out, order_num,
				preset_id)
			SELECT m.new, l.audio_track_id, coalesce(l.volume, 0.5), coalesce(l."loop", true), coalesce(l.fade_in, 2.0),
				coalesce(l.fade_out, 2.0), coalesce(l.order_num, 0), l.preset_id FROM scene_exposure_audio l
			JOIN clone_map m ON m.old = l.scene_exposure_id AND m.kind = 'exposure'`,

		// Наборы заготовок и имён — те же, ссылками.
		`INSERT INTO scenario_entity_pack_link (id, scenario_id, pack_id, enabled, order_num, tags)
			SELECT gen_random_uuid(), :dst, pack_id, coalesce(enabled, true), coalesce(order_num, 0), CASE WHEN `+jsonTruthy("tags")+` THEN tags END
			FROM scenario_entity_pack_link WHERE scenario_id = :src`,
		`INSERT INTO scenario_name_pack_link (id, scenario_id, name_pack_id, enabled, order_num)
			SELECT gen_random_uuid(), :dst, name_pack_id, coalesce(enabled, true), coalesce(order_num, 0)
			FROM scenario_name_pack_link WHERE scenario_id = :src`,

		// Задачи: ссылка на объект пересчитывается, если он скопирован.
		`INSERT INTO scenario_todo (id, source_entity_id, `+quoted(todoCols)+`)
			SELECT gen_random_uuid(), s.id, `+columnsWith("s", todoCols, map[string]string{
			"scenario_id": ":dst", "element_id": remap("s.element_id")})+`
			FROM scenario_todo s WHERE s.scenario_id = :src`,

		// Теги, потом фронты, потом ссылки тегов на фронты, участники и вики.
		register("tag", `FROM scenario_tag s WHERE s.scenario_id = :src`),
		`INSERT INTO scenario_tag (id, scenario_id, key, label, description, color, kind, front_id)
			SELECT m.new, :dst, s.key, s.label, s.description, s.color, coalesce(s.kind, 'manual'), NULL
			FROM scenario_tag s JOIN clone_map m ON m.old = s.id AND m.kind = 'tag'`,
		register("front", `FROM front s WHERE s.scenario_id = :src AND `+inKind("s.tag_id", "tag")),
		`INSERT INTO front (id, scenario_id, name, description_for_master, color, icon_url, tag_id)
			SELECT m.new, :dst, s.name, s.description_for_master, coalesce(s.color, '#7c3aed'), s.icon_url, `+remap("s.tag_id")+`
			FROM front s JOIN clone_map m ON m.old = s.id AND m.kind = 'front'`,
		`UPDATE scenario_tag t SET front_id = mf.new
			FROM scenario_tag s JOIN clone_map mt ON mt.old = s.id AND mt.kind = 'tag'
			JOIN clone_map mf ON mf.old = s.front_id AND mf.kind = 'front'
			WHERE t.id = mt.new`,
		`INSERT INTO front_member (id, front_id, entity_type, entity_id)
			SELECT gen_random_uuid(), mf.new, l.entity_type, me.new FROM front_member l
			JOIN clone_map mf ON mf.old = l.front_id AND mf.kind = 'front'
			JOIN clone_map me ON me.old = l.entity_id`,
		`INSERT INTO front_wiki_note (id, front_id, note_id, sort_order)
			SELECT gen_random_uuid(), mf.new, mn.new, coalesce(l.sort_order, 0) FROM front_wiki_note l
			JOIN clone_map mf ON mf.old = l.front_id AND mf.kind = 'front'
			JOIN clone_map mn ON mn.old = l.note_id`,
	)
	if err != nil {
		return nil, err
	}
	return c, nil
}

func exposureLink(table, col, kind string) string {
	return fmt.Sprintf(`INSERT INTO %[1]s (scene_exposure_id, %[2]s)
		SELECT me.new, mo.new FROM %[1]s l
		JOIN clone_map me ON me.old = l.scene_exposure_id AND me.kind = 'exposure'
		JOIN clone_map mo ON mo.old = l.%[2]s AND mo.kind = '%[3]s'`, table, col, kind)
}

func quoted(cols []string) string {
	out := make([]string, len(cols))
	for i, c := range cols {
		out[i] = `"` + c + `"`
	}
	return strings.Join(out, ", ")
}

func columnsWith(alias string, cols []string, override map[string]string) string {
	out := make([]string, len(cols))
	for i, c := range cols {
		if e, ok := override[c]; ok {
			out[i] = e
		} else {
			out[i] = valueOf("", c)
		}
	}
	return strings.Join(out, ", ")
}

// copyTemplateSet — _copy_owned_template_sets: копия получает свой основной набор заготовок
// (основной у источника) с копиями его NPC, предметов и персонажей. Заготовки сцен копии потом ссылаются на
// новые шаблоны. У Python копия оставалась привязана и к набору оригинала: шаблоны в ней двоились, а новые
// попадали в оригинал. Здесь её набор встаёт на место прежнего; общий набор остаётся.
func (c *cloner) copyTemplateSet() error {
	var pack uuid.UUID
	var packRule *string
	var own bool
	err := c.tx.QueryRow(c.ctx, `SELECT p.id, p.rule_id_str, `+ownMark+` FROM `+activePacks+` l JOIN entity_pack p ON p.id = l.pack_id
		WHERE l.scenario_id = $1 ORDER BY `+mainPackFirst+` LIMIT 1`, c.src).Scan(&pack, &packRule, &own)
	if err == pgx.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	if err := c.copyPack(pack, uuid.New(), packRule); err != nil || !own {
		return err
	}
	_, err = c.tx.Exec(c.ctx, `DELETE FROM scenario_entity_pack_link WHERE scenario_id = $1 AND pack_id = $2`, c.dst, pack)
	return err
}

// copyPack — набор pack с копиями шаблонов под номером fresh: он привязан к c.dst, и заготовки сцен c.dst
// ссылаются уже на новые шаблоны.
func (c *cloner) copyPack(pack, fresh uuid.UUID, packRule *string) error {
	t := &cloner{ctx: c.ctx, tx: c.tx, src: pack, dst: fresh, rule: packRule, mapT: "clone_tpl"}
	if _, err := c.tx.Exec(c.ctx, `CREATE TEMP TABLE IF NOT EXISTS clone_tpl (old uuid PRIMARY KEY, new uuid NOT NULL, kind text NOT NULL)
		ON COMMIT DROP`); err != nil {
		return err
	}
	if _, err := c.tx.Exec(c.ctx, `TRUNCATE clone_tpl`); err != nil {
		return err
	}
	tags := `(SELECT CASE WHEN s.tags::jsonb ? 'template' THEN coalesce(json_agg(e.v ORDER BY e.n), '[]'::json)::json
			ELSE (coalesce(json_agg(e.v ORDER BY e.n), '[]'::json)::jsonb || '["template"]'::jsonb)::json END
		FROM json_array_elements_text(CASE WHEN json_typeof(s.tags) = 'array' THEN s.tags ELSE '[]'::json END)
			WITH ORDINALITY AS e(v, n))`
	members := func(kind string) string {
		return fmt.Sprintf(`(SELECT entity_id FROM entity_pack_member WHERE pack_id = :src AND entity_kind = '%s')`, kind)
	}
	tplCopy := func(table, kind string, cols []string, override map[string]string) string {
		override["data"] = stamp("s.data")
		override["tags"] = tags
		names := []string{"id", "source_entity_id"}
		exprs := []string{"m.new", "NULL"}
		for _, col := range cols {
			names = append(names, `"`+col+`"`)
			if e, ok := override[col]; ok {
				exprs = append(exprs, e)
			} else {
				exprs = append(exprs, valueOf(table, col))
			}
		}
		return fmt.Sprintf(`INSERT INTO %s (%s) SELECT %s FROM %s s JOIN clone_map m ON m.old = s.id AND m.kind = '%s'`,
			table, strings.Join(names, ", "), strings.Join(exprs, ", "), table, kind)
	}
	return t.runAll(
		`INSERT INTO entity_pack (id, rule_id_str, name, tags)
			SELECT :dst, rule_id_str, name, CASE WHEN tags IS NULL OR json_typeof(tags) = 'null' THEN '[]' ELSE tags END
			FROM entity_pack WHERE id = :src`,
		fmt.Sprintf(`INSERT INTO scenario_entity_pack_link (id, scenario_id, pack_id, enabled, order_num)
			VALUES (gen_random_uuid(), '%s', :dst, true, 0)`, c.dst),
		register("item", `FROM game_item s WHERE s.id IN `+members("game_item")),
		tplCopy("game_item", "item", itemCols, map[string]string{"scenario_id": "NULL"}),
		register("npc", `FROM npc s WHERE s.id IN `+members("npc")),
		tplCopy("npc", "npc", npcCols, map[string]string{"scenario_id": "NULL"}),
		register("character", `FROM player_character s WHERE s.id IN `+members("player_character")),
		tplCopy("player_character", "character", heroCols, map[string]string{}),
		`INSERT INTO entity_pack_member (id, pack_id, entity_kind, entity_id)
			SELECT gen_random_uuid(), :dst, CASE kind WHEN 'item' THEN 'game_item' WHEN 'character' THEN 'player_character' ELSE kind END, new
			FROM clone_map`,
		`INSERT INTO item_ownership (id, item_id, npc_id, qty, equipped)
			SELECT gen_random_uuid(), mi.new, mo.new, coalesce(l.qty, 1), coalesce(l.equipped, false) FROM item_ownership l
			JOIN clone_map mo ON mo.old = l.npc_id AND mo.kind = 'npc' JOIN clone_map mi ON mi.old = l.item_id AND mi.kind = 'item'`,
		`INSERT INTO item_ownership (id, item_id, character_id, qty, equipped)
			SELECT gen_random_uuid(), mi.new, mo.new, coalesce(l.qty, 1), coalesce(l.equipped, false) FROM item_ownership l
			JOIN clone_map mo ON mo.old = l.character_id AND mo.kind = 'character' JOIN clone_map mi ON mi.old = l.item_id AND mi.kind = 'item'`,
		`INSERT INTO item_ownership (id, item_id, owner_item_id, qty, equipped)
			SELECT gen_random_uuid(), mi.new, mo.new, coalesce(l.qty, 1), coalesce(l.equipped, false) FROM item_ownership l
			JOIN clone_map mo ON mo.old = l.owner_item_id AND mo.kind = 'item' JOIN clone_map mi ON mi.old = l.item_id AND mi.kind = 'item'`,
		fmt.Sprintf(`UPDATE scene_exposure_template_npc l SET template_npc_id = m.new FROM clone_map m, scene_exposure se
			WHERE m.old = l.template_npc_id AND se.id = l.scene_exposure_id AND se.scenario_id = '%s'`, c.dst),
		fmt.Sprintf(`UPDATE scene_exposure_template_item l SET template_item_id = m.new FROM clone_map m, scene_exposure se
			WHERE m.old = l.template_item_id AND se.id = l.scene_exposure_id AND se.scenario_id = '%s'`, c.dst),
	)
}
