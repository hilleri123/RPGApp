package core

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Архив сценария (services/scenario_archive.py): JSON всех строк сценария и его медиа в ZIP.
// Загрузка заводит то, чего ещё нет, и пропускает то, что уже есть.

const archiveFormat = 1

// archTable — модель, как её видит архив: колонки в порядке модели, JSON-колонки и умолчания
// SQLAlchemy (пустое и непришедшее значение получает их).
type archTable struct {
	name     string
	cols     []string
	json     []string
	tz       []string // DateTime(timezone=True)
	naive    []string // DateTime без зоны
	defaults map[string]string
}

var (
	archScenario = archTable{name: "scenario", cols: []string{"id", "name", "intro", "max_players", "created", "edited_at",
		"rule_id_str", "icon_url", "color", "theme", "user_id", "scenario_starts_at", "source_scenario_id", "is_session_snapshot",
		"lifecycle_status", "launch_mode", "data", "tags"}, json: []string{"data", "tags"},
		tz:       []string{"created", "edited_at", "scenario_starts_at"},
		defaults: map[string]string{"created": "now()", "scenario_starts_at": "now()", "is_session_snapshot": "false"}}
	archLocation = archTable{name: "location", cols: []string{"id", "source_entity_id", "name", "description_for_master",
		"description_for_players", "is_shown", "is_start", "icon_url", "icon_path", "map_url", "image_map_path", "map_width",
		"map_height", "excalidraw_map_json", "sh3d_map_path", "extra_images", "data", "tags", "parent_location_id", "scenario_id"},
		json:     []string{"excalidraw_map_json", "extra_images", "data", "tags"},
		defaults: map[string]string{"is_shown": "false", "is_start": "false"}}
	archPolygon = archTable{name: "map_object_polygon", cols: []string{"id", "source_entity_id", "name", "name_is_manual",
		"source_location_id", "target_location_id", "internal_id", "is_shown", "is_filled", "is_line", "alpha", "color",
		"polygon_list", "icon", "icon_url"}, json: []string{"polygon_list"},
		defaults: map[string]string{"name_is_manual": "false", "is_shown": "true", "is_filled": "false", "is_line": "false"}}
	archNPC = archTable{name: "npc", cols: []string{"id", "source_entity_id", "copied_from", "name", "description_for_master",
		"description_for_players", "data", "rule_sheets", "tags", "icon_url", "img_url", "scenario_id"},
		json: []string{"data", "rule_sheets", "tags"}}
	archItem = archTable{name: "game_item", cols: []string{"id", "source_entity_id", "copied_from", "name",
		"description_for_master", "description_for_players", "icon_url", "img_url", "data", "rule_sheets", "tags",
		"quest_html_mark", "scenario_id"}, json: []string{"data", "rule_sheets", "tags"}}
	archHero = archTable{name: "player_character", cols: []string{"id", "source_entity_id", "copied_from", "name",
		"short_desc", "story", "data", "rule_sheets", "tags", "icon_url", "icon_path", "img_url", "img_path", "location_id",
		"bound_user_id"}, json: []string{"data", "rule_sheets", "tags"}}
	archOwnership = archTable{name: "item_ownership", cols: []string{"id", "item_id", "character_id", "npc_id",
		"owner_item_id", "qty", "equipped"}, defaults: map[string]string{"qty": "1", "equipped": "false"}}
	archInventory = archTable{name: "inventory", cols: []string{"id", "scenario_id", "name", "character_id", "npc_id", "data",
		"open_to_players", "is_default", "sort_order", "membership_token", "version", "changed_at"},
		json: []string{"data"}, tz: []string{"changed_at"},
		defaults: map[string]string{"name": "''", "data": "'{}'::json", "open_to_players": "false", "is_default": "false",
			"sort_order": "0", "membership_token": "gen_random_uuid()", "version": "1", "changed_at": "now()"}}
	archStack = archTable{name: "inventory_item", cols: []string{"id", "inventory_id", "item_id", "qty", "equipped",
		"stack_key"}, defaults: map[string]string{"qty": "1", "equipped": "false"}}
	archWallet = archTable{name: "wallet", cols: []string{"id", "character_id", "data", "version", "changed_at"},
		json: []string{"data"}, tz: []string{"changed_at"},
		defaults: map[string]string{"data": `'{"balances": {}}'::json`, "version": "1", "changed_at": "now()"}}
	archBeat = archTable{name: "story_beat", cols: []string{"id", "source_entity_id", "scenario_id", "name", "order_num",
		"text_for_master", "text_for_players", "img_url", "tags", "parent_story_beat_id"}, json: []string{"tags"},
		defaults: map[string]string{"order_num": "0"}}
	archExposure = archTable{name: "scene_exposure", cols: []string{"id", "source_entity_id", "scenario_id", "name",
		"order_num", "tags", "location_id", "story_beat_id"}, json: []string{"tags"},
		defaults: map[string]string{"order_num": "0"}}
	archObstacle = archTable{name: "obstacle", cols: []string{"id", "source_entity_id", "scenario_id", "name",
		"description_for_master", "description_for_players", "data", "rule_sheets", "tags"},
		json: []string{"data", "rule_sheets", "tags"}}
	archNote = archTable{name: "note", cols: []string{"id", "source_entity_id", "parent_note_id", "sort_order", "name",
		"text", "allowed_character_shown_json", "tags", "owner_user_id", "owner_role", "icon_url", "img_url", "scenario_id"},
		json: []string{"allowed_character_shown_json", "tags"}, defaults: map[string]string{"sort_order": "0"}}
	archCounter = archTable{name: "counter", cols: []string{"id", "source_entity_id", "name", "description", "tags", "value",
		"min_value", "max_value", "scenario_id", "character_id"}, json: []string{"tags"},
		defaults: map[string]string{"value": "0"}}
	archTodo = archTable{name: "scenario_todo", cols: []string{"id", "source_entity_id", "scenario_id", "element_type",
		"element_id", "element_name", "text", "note", "priority", "author_id", "page_url", "screenshot_url", "answer",
		"done_by", "is_done", "done_at", "created_at", "updated_at"}, tz: []string{"done_at", "created_at", "updated_at"},
		defaults: map[string]string{"element_type": "'other'", "priority": "'medium'", "is_done": "false",
			"created_at": "now()", "updated_at": "now()"}}
	archTrack = archTable{name: "audio_track", cols: []string{"id", "name", "description", "url", "duration", "file_size",
		"mime_type", "tags", "created_by", "created_at"}, json: []string{"tags"}, naive: []string{"created_at"}}
	archPack = archTable{name: "entity_pack", cols: []string{"id", "rule_id_str", "name", "tags"}, json: []string{"tags"},
		defaults: map[string]string{"tags": "'[]'::json"}}
	archMember     = archTable{name: "entity_pack_member", cols: []string{"id", "pack_id", "entity_kind", "entity_id"}}
	archPackLink   = archTable{name: "scenario_entity_pack_link", cols: []string{"id", "scenario_id", "pack_id", "enabled", "order_num", "tags"}, json: []string{"tags"}, defaults: map[string]string{"enabled": "true", "order_num": "0"}}
	archTplLink    = archTable{name: "scenario_template_entity_link", cols: []string{"id", "scenario_id", "entity_kind", "entity_id", "enabled", "order_num"}, defaults: map[string]string{"enabled": "true", "order_num": "0"}}
	archTplNPC     = archTable{name: "scene_exposure_template_npc", cols: []string{"id", "scene_exposure_id", "template_npc_id", "qty"}, defaults: map[string]string{"qty": "1"}}
	archTplItem    = archTable{name: "scene_exposure_template_item", cols: []string{"id", "scene_exposure_id", "template_item_id", "qty"}, defaults: map[string]string{"qty": "1"}}
	scenarioHidden = []string{"user_id", "edited_at", "is_session_snapshot", "lifecycle_status", "launch_mode", "source_scenario_id"}
	todoHidden     = []string{"author_id", "page_url", "screenshot_url"}
	urlFields      = []string{"icon_url", "img_url", "map_url", "url"}
	pathFields     = []string{"icon_path", "img_path", "image_map_path", "sh3d_map_path"}
)

// archRow — строка модели как словарь, ключи — колонки.
type archRow = map[string]any

func (s *Server) archiveRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /scenarios/{scenario_id}/export/archive", s.exportArchive)
	mux.HandleFunc("GET /scenarios/{scenario_id}/export/pdf", s.exportPDF)
	mux.HandleFunc("POST /scenarios/import/archive", s.importArchive)
}

// ── пути медиа ───────────────────────────────────────────────────────────────

// mediaRelative — relative_from_media_root: путь файла внутри MEDIA_ROOT, если строка на него
// похожа. Чужой адрес (со схемой, но без /media/) Python портил бы в media://https:/…; Go его не трогает.
func (m *Media) mediaRelative(raw string) (string, bool) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return "", false
	}
	if rest, ok := strings.CutPrefix(text, "media://"); ok {
		return strings.TrimLeft(rest, "/"), true
	}
	marker := strings.TrimRight(m.URLPrefix, "/") + "/"
	if i := strings.Index(text, marker); i >= 0 {
		return strings.TrimLeft(text[i+len(marker):], "/"), true
	}
	if strings.Contains(text, "://") {
		return "", false
	}
	root := filepath.Clean(m.Root)
	inside := func(p string) (string, bool) {
		rel, err := filepath.Rel(root, p)
		if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
			return "", false
		}
		return filepath.ToSlash(rel), true
	}
	if filepath.IsAbs(text) {
		if rel, ok := inside(filepath.Clean(text)); ok {
			return rel, true
		}
	}
	base := path.Base(text)
	dot := strings.LastIndex(base, ".")
	if strings.Contains(text, "/") || (dot > 0 && dot < len(base)-1) {
		candidate := filepath.Join(root, text)
		if filepath.IsAbs(text) {
			candidate = filepath.Clean(text)
		}
		if rel, ok := inside(candidate); ok {
			return rel, true
		}
		return strings.TrimLeft(text, "/"), true
	}
	return "", false
}

func (m *Media) toRef(v string) string {
	if rel, ok := m.mediaRelative(v); ok {
		return "media://" + rel
	}
	return v
}

func (m *Media) publicURL(v string) string {
	if rel, ok := m.mediaRelative(v); ok {
		return m.BaseURL + m.URLPrefix + "/" + rel
	}
	return v
}

func (m *Media) diskPath(v string) string {
	if rel, ok := m.mediaRelative(v); ok {
		return filepath.Join(m.Root, rel)
	}
	return v
}

// rewriteMedia — rewrite_media_fields: адреса и пути медиа в media://… при выгрузке и обратно при загрузке.
func (m *Media) rewriteMedia(row archRow, export bool) {
	conv := func(v string, isPath bool) string {
		switch {
		case export:
			return m.toRef(v)
		case isPath:
			return m.diskPath(v)
		default:
			return m.publicURL(v)
		}
	}
	for key, value := range row {
		switch {
		case containsStr(urlFields, key) || containsStr(pathFields, key):
			if v, ok := value.(string); ok {
				row[key] = conv(v, containsStr(pathFields, key))
			}
		case key == "extra_images":
			list, ok := value.([]any)
			if !ok {
				continue
			}
			for i, img := range list {
				item, ok := img.(map[string]any)
				if !ok {
					continue
				}
				copied := make(map[string]any, len(item))
				for k, v := range item {
					copied[k] = v
				}
				if v, ok := copied["url"].(string); ok {
					copied["url"] = conv(v, false)
				}
				if v, ok := copied["path"].(string); ok {
					copied["path"] = conv(v, true)
				}
				list[i] = copied
			}
		}
	}
}

// collectMedia — collect_media_refs_from_value по полям медиа строки.
func (m *Media) collectMedia(rows []archRow, found map[string]bool) {
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case string:
			if rel, ok := m.mediaRelative(x); ok && rel != "" {
				found[rel] = true
			}
		case map[string]any:
			for _, e := range x {
				walk(e)
			}
		case []any:
			for _, e := range x {
				walk(e)
			}
		}
	}
	for _, row := range rows {
		for key, value := range row {
			if containsStr(urlFields, key) || containsStr(pathFields, key) || key == "extra_images" {
				walk(value)
			}
		}
	}
}

// ── выгрузка ─────────────────────────────────────────────────────────────────

// pyIso — datetime.isoformat() у Python: микросекунды, только если они есть.
func pyIso(t time.Time, zone bool) string {
	if zone {
		t = t.UTC()
	}
	out := t.Format("2006-01-02T15:04:05")
	if us := t.Nanosecond() / 1000; us != 0 {
		out += fmt.Sprintf(".%06d", us)
	}
	if zone {
		out += "+00:00"
	}
	return out
}

// dumpRows — строки модели по условию (where на $1) как _row_to_dict, без колонок hide.
func (s *Server) dumpRows(ctx context.Context, q querier, t archTable, hide []string, where string, arg any) ([]archRow, error) {
	cols := make([]string, 0, len(t.cols))
	for _, c := range t.cols {
		if !containsStr(hide, c) {
			cols = append(cols, `"`+c+`"`)
		}
	}
	rows, err := q.Query(ctx, `SELECT row_to_json(t)::text FROM (SELECT `+strings.Join(cols, ", ")+` FROM `+t.name+
		` WHERE `+where+` ORDER BY id) t`, arg)
	if err != nil {
		return nil, err
	}
	raw, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	out := make([]archRow, 0, len(raw))
	for _, text := range raw {
		var row archRow
		if err := decodeNumbers([]byte(text), &row); err != nil {
			return nil, err
		}
		for _, c := range append(append([]string{}, t.tz...), t.naive...) {
			v, ok := row[c].(string)
			if !ok {
				continue
			}
			if tm, err := parsePGTime(v); err == nil {
				row[c] = pyIso(tm, containsStr(t.tz, c))
			}
		}
		if row["rule_sheets"] == nil {
			delete(row, "rule_sheets") // правила не меняли — архив такой же, как раньше
		}
		s.Media.rewriteMedia(row, true)
		out = append(out, row)
	}
	return out, nil
}

// parsePGTime — время из row_to_json: со смещением или без.
func parsePGTime(v string) (time.Time, error) {
	if tm, err := time.Parse(time.RFC3339Nano, v); err == nil {
		return tm, nil
	}
	if tm, err := time.Parse("2006-01-02T15:04:05.999999999Z07", v); err == nil {
		return tm, nil
	}
	return time.Parse("2006-01-02T15:04:05.999999999", v)
}

func rowIDs(rows []archRow, key string) []uuid.UUID {
	var out []uuid.UUID
	for _, r := range rows {
		if v, ok := r[key].(string); ok {
			if id, err := uuid.Parse(v); err == nil {
				out = append(out, id)
			}
		}
	}
	return out
}

// idList — uuid-колонка строк связи по владельцу.
func idList(ctx context.Context, q querier, sql string, owner uuid.UUID) ([]string, error) {
	rows, err := q.Query(ctx, sql, owner)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, id.String())
	}
	return out, err
}

type archiveFile struct {
	name string
	body any
}

// archivePayload — build_archive_payload: файлы JSON по порядку, медиа и предупреждения.
func (s *Server) archivePayload(ctx context.Context, sc Scenario) ([]archiveFile, []string, []string, error) {
	q := s.DB
	id := sc.ID
	scenario, err := s.dumpRows(ctx, q, archScenario, scenarioHidden, "id = $1", id)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(scenario) == 0 {
		return nil, nil, nil, failure{status: http.StatusNotFound, detail: "scenario not found: " + id.String()}
	}
	dump := func(t archTable, where string, arg any, hide ...string) []archRow {
		if err != nil {
			return nil
		}
		var rows []archRow
		rows, err = s.dumpRows(ctx, q, t, hide, where, arg)
		return orEmpty(rows)
	}
	locations := dump(archLocation, "scenario_id = $1", id)
	polygons := dump(archPolygon, "source_location_id IN (SELECT id FROM location WHERE scenario_id = $1)", id)
	npcs := dump(archNPC, "scenario_id = $1", id)
	items := dump(archItem, "scenario_id = $1", id)
	heroes := dump(archHero, "id IN (SELECT character_id FROM character_scenario WHERE scenario_id = $1)", id)
	npcIDs, itemIDs, heroIDs := rowIDs(npcs, "id"), rowIDs(items, "id"), rowIDs(heroes, "id")
	ownership := dump(archOwnership, `npc_id = ANY($1) OR character_id = ANY($1) OR item_id = ANY($1) OR owner_item_id = ANY($1)`,
		append(append(append([]uuid.UUID{}, npcIDs...), heroIDs...), itemIDs...))
	var inventories []archRow
	if err == nil {
		inventories, err = s.dumpInventories(ctx, q, append(append([]uuid.UUID{}, npcIDs...), heroIDs...), id)
	}
	stacks := dump(archStack, "inventory_id = ANY($1)", rowIDs(inventories, "id"))
	wallets := dump(archWallet, "character_id = ANY($1)", heroIDs)
	beats := dump(archBeat, "scenario_id = $1", id)
	if err != nil {
		return nil, nil, nil, err
	}

	beatLinks := make([]any, 0, len(beats))
	for _, beat := range rowIDs(beats, "id") {
		locs, err := idList(ctx, q, `SELECT location_id FROM story_beat_location WHERE story_beat_id = $1 ORDER BY location_id`, beat)
		if err != nil {
			return nil, nil, nil, err
		}
		npcList, err := idList(ctx, q, `SELECT npc_id FROM story_beat_npc WHERE story_beat_id = $1 ORDER BY npc_id`, beat)
		if err != nil {
			return nil, nil, nil, err
		}
		beatLinks = append(beatLinks, map[string]any{"story_beat_id": beat.String(), "location_ids": locs, "npc_ids": npcList})
	}

	// Заготовки сцен локаций, потом сцен сюжета: у кого есть оба владельца, та попадает дважды.
	exposures := dump(archExposure, "location_id = ANY($1)", rowIDs(locations, "id"))
	exposures = append(exposures, dump(archExposure, "story_beat_id = ANY($1)", rowIDs(beats, "id"))...)
	if err != nil {
		return nil, nil, nil, err
	}
	exposureLinks, trackIDs, err := s.exposureArchiveLinks(ctx, q, rowIDs(exposures, "id"))
	if err != nil {
		return nil, nil, nil, err
	}
	tracks := dump(archTrack, "id = ANY($1)", trackIDs, "created_by")
	obstacles := dump(archObstacle, "scenario_id = $1", id)
	notes := dump(archNote, "scenario_id = $1", id)
	counters := dump(archCounter, "scenario_id = $1", id)
	todos := dump(archTodo, "scenario_id = $1", id, todoHidden...)
	packLinks := dump(archPackLink, "scenario_id = $1", id)
	packs := dump(archPack, "id = ANY($1)", rowIDs(packLinks, "pack_id"))
	members := dump(archMember, "pack_id = ANY($1)", rowIDs(packs, "id"))
	var tplNPCIDs, tplItemIDs, tplHeroIDs []uuid.UUID
	for _, m := range members {
		mid, perr := uuid.Parse(fmt.Sprint(m["entity_id"]))
		if perr != nil {
			continue
		}
		switch m["entity_kind"] {
		case "npc":
			tplNPCIDs = append(tplNPCIDs, mid)
		case "game_item":
			tplItemIDs = append(tplItemIDs, mid)
		case "player_character":
			tplHeroIDs = append(tplHeroIDs, mid)
		}
	}
	tplNPCs := dump(archNPC, "id = ANY($1)", tplNPCIDs)
	tplOwn := dump(archOwnership, "npc_id = ANY($1)", rowIDs(tplNPCs, "id"))
	tplItems := dump(archItem, "id = ANY($1)", tplItemIDs)
	tplOwn = append(tplOwn, dump(archOwnership, "owner_item_id = ANY($1)", rowIDs(tplItems, "id"))...)
	tplHeroes := dump(archHero, "id = ANY($1)", tplHeroIDs)
	tplOwn = append(tplOwn, dump(archOwnership, "character_id = ANY($1)", rowIDs(tplHeroes, "id"))...)
	tplLinks := dump(archTplLink, "scenario_id = $1", id)
	if err != nil {
		return nil, nil, nil, err
	}

	files := []archiveFile{
		{"scenario.json", scenario[0]},
		{"locations.json", locations},
		{"map_polygons.json", polygons},
		{"npcs.json", npcs},
		{"items.json", items},
		{"characters.json", heroes},
		{"item_ownership.json", ownership},
		{"inventories.json", inventories},
		{"inventory_items.json", stacks},
		{"wallets.json", wallets},
		{"story_beats.json", beats},
		{"story_beat_links.json", beatLinks},
		{"scene_exposures.json", exposures},
		{"scene_exposure_links.json", exposureLinks},
		{"obstacles.json", obstacles},
		{"notes.json", notes},
		{"counters.json", counters},
		{"todos.json", todos},
		{"audio_tracks.json", tracks},
		{"entity_packs.json", map[string]any{
			"packs": packs, "members": members, "scenario_links": packLinks, "template_entity_links": tplLinks,
			"template_npcs": tplNPCs, "template_items": tplItems, "template_characters": tplHeroes,
			"template_item_ownership": tplOwn,
		}},
	}

	found := map[string]bool{}
	for _, f := range files {
		switch body := f.body.(type) {
		case []archRow:
			s.Media.collectMedia(body, found)
		case map[string]any:
			if f.name != "entity_packs.json" {
				s.Media.collectMedia([]archRow{body}, found)
				continue
			}
			for _, key := range []string{"template_npcs", "template_items", "template_characters"} {
				s.Media.collectMedia(body[key].([]archRow), found)
			}
		}
	}
	rels := make([]string, 0, len(found))
	for rel := range found {
		rels = append(rels, rel)
	}
	sort.Strings(rels)
	media := []string{}
	meta := []any{}
	warnings := []string{}
	for _, rel := range rels {
		disk := filepath.Join(s.Media.Root, rel)
		info, statErr := os.Stat(disk)
		if statErr != nil || !info.Mode().IsRegular() {
			warnings = append(warnings, "missing media file: "+rel)
			continue
		}
		sum := sha256.New()
		size, readErr := copyFile(sum, disk)
		if readErr != nil {
			return nil, nil, nil, readErr
		}
		media = append(media, rel)
		meta = append(meta, map[string]any{"path": rel, "sha256": hex.EncodeToString(sum.Sum(nil)), "size": size})
	}
	names := make([]string, len(files))
	for i, f := range files {
		names[i] = f.name
	}
	files = append(files, archiveFile{"manifest.json", map[string]any{
		"format_version":   archiveFormat,
		"exported_at":      pyIso(time.Now(), true),
		"rule_id_str":      sc.RuleID,
		"root_scenario_id": id.String(),
		"app_hint":         "nri-scenario-archive",
		"files":            names,
		"media":            meta,
		"warnings":         warnings,
	}})
	return files, media, warnings, nil
}

func (s *Server) dumpInventories(ctx context.Context, q querier, owners []uuid.UUID, scenario uuid.UUID) ([]archRow, error) {
	var out []archRow
	byOwner, err := s.dumpRows(ctx, q, archInventory, nil, "npc_id = ANY($1) OR character_id = ANY($1)", owners)
	if err != nil {
		return nil, err
	}
	shared, err := s.dumpRows(ctx, q, archInventory, nil, "scenario_id = $1 AND character_id IS NULL AND npc_id IS NULL", scenario)
	if err != nil {
		return nil, err
	}
	out = append(append(out, byOwner...), shared...)
	return orEmpty(out), nil
}

// exposureArchiveLinks — scene_exposure_links.json и id звуков заготовок сцен.
func (s *Server) exposureArchiveLinks(ctx context.Context, q querier, ids []uuid.UUID) ([]any, []uuid.UUID, error) {
	out := make([]any, 0, len(ids))
	var tracks []uuid.UUID
	for _, se := range ids {
		npcs, err := idList(ctx, q, `SELECT npc_id FROM scene_exposure_npc WHERE scene_exposure_id = $1 ORDER BY npc_id`, se)
		if err != nil {
			return nil, nil, err
		}
		items, err := idList(ctx, q, `SELECT item_id FROM scene_exposure_item WHERE scene_exposure_id = $1 ORDER BY item_id`, se)
		if err != nil {
			return nil, nil, err
		}
		obstacles, err := idList(ctx, q, `SELECT obstacle_id FROM scene_exposure_obstacle WHERE scene_exposure_id = $1 ORDER BY obstacle_id`, se)
		if err != nil {
			return nil, nil, err
		}
		qtyLinks := func(table, col string) ([]any, error) {
			rows, err := q.Query(ctx, `SELECT id, `+col+`, qty FROM `+table+` WHERE scene_exposure_id = $1 ORDER BY id`, se)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			list := []any{}
			for rows.Next() {
				var id, ref uuid.UUID
				var qty int
				if err := rows.Scan(&id, &ref, &qty); err != nil {
					return nil, err
				}
				list = append(list, map[string]any{"id": id.String(), col: ref.String(), "qty": qty})
			}
			return list, rows.Err()
		}
		tplNPCs, err := qtyLinks("scene_exposure_template_npc", "template_npc_id")
		if err != nil {
			return nil, nil, err
		}
		tplItems, err := qtyLinks("scene_exposure_template_item", "template_item_id")
		if err != nil {
			return nil, nil, err
		}
		rows, err := q.Query(ctx, `SELECT audio_track_id, volume, loop, fade_in, fade_out, order_num, preset_id
			FROM scene_exposure_audio WHERE scene_exposure_id = $1 ORDER BY order_num, audio_track_id`, se)
		if err != nil {
			return nil, nil, err
		}
		audio := []map[string]any{}
		var presets []uuid.UUID
		for rows.Next() {
			var track uuid.UUID
			var preset *uuid.UUID
			var volume, fadeIn, fadeOut float64
			var loop bool
			var order int
			if err := rows.Scan(&track, &volume, &loop, &fadeIn, &fadeOut, &order, &preset); err != nil {
				rows.Close()
				return nil, nil, err
			}
			if !containsUUID(tracks, track) {
				tracks = append(tracks, track)
			}
			entry := map[string]any{"audio_track_id": track.String(), "volume": volume, "loop": loop,
				"fade_in": fadeIn, "fade_out": fadeOut, "order_num": order}
			if preset != nil {
				entry["preset_id"] = *preset
				presets = append(presets, *preset)
			}
			audio = append(audio, entry)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, nil, err
		}
		// Заготовка едет внутри связи: на другом сервере её находят по имени у трека или заводят.
		if len(presets) > 0 {
			by, err := presetsByID(ctx, q, presets)
			if err != nil {
				return nil, nil, err
			}
			for _, entry := range audio {
				if id, ok := entry["preset_id"].(uuid.UUID); ok {
					delete(entry, "preset_id")
					if p, ok := by[id]; ok {
						entry["preset"] = p
					}
				}
			}
		}
		out = append(out, map[string]any{"scene_exposure_id": se.String(), "npc_ids": npcs, "item_ids": items,
			"obstacle_ids": obstacles, "template_npcs": tplNPCs, "template_items": tplItems, "audio": audio})
	}
	return out, tracks, nil
}

func containsUUID(list []uuid.UUID, id uuid.UUID) bool {
	for _, x := range list {
		if x == id {
			return true
		}
	}
	return false
}

// exportable — _exportable: в выгрузке тайны мастера, игроку стола её не отдаём.
func (s *Server) exportable(w http.ResponseWriter, r *http.Request) (Scenario, error) {
	u, err := s.master(w, r)
	if err != nil {
		return Scenario{}, err
	}
	sc, err := s.scenarioFromPath(r)
	if err != nil {
		return sc, err
	}
	_, err = s.RequireScenario(r.Context(), u, sc, PermRead, false)
	return sc, err
}

// copyFile — содержимое файла в dst, не держа его в памяти.
func copyFile(dst io.Writer, path string) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	return io.Copy(dst, f)
}

func (s *Server) exportArchive(w http.ResponseWriter, r *http.Request) {
	sc, err := s.exportable(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	var name string
	if err := s.DB.QueryRow(ctx, `SELECT name FROM scenario WHERE id = $1`, sc.ID).Scan(&name); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	files, media, _, err := s.archivePayload(ctx, sc)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	// Архив собирается на диске: музыки в сценарии бывает больше, чем у ядра памяти.
	tmp, err := os.CreateTemp("", "scenario-*.zip")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	zw := zip.NewWriter(tmp)
	for _, f := range files {
		fw, err := zw.Create(f.name)
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		enc := json.NewEncoder(fw)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		if err := enc.Encode(f.body); err != nil {
			s.answer(w, r, nil, err)
			return
		}
	}
	for _, rel := range media {
		fw, err := zw.Create("media/" + rel)
		if err == nil {
			_, err = copyFile(fw, filepath.Join(s.Media.Root, rel))
		}
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
	}
	err = zw.Close()
	size, seekErr := tmp.Seek(0, io.SeekCurrent)
	if err == nil {
		err = seekErr
	}
	if err == nil {
		_, err = tmp.Seek(0, io.SeekStart)
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	var slug []rune
	if name == "" {
		name = "scenario"
	}
	for _, c := range name {
		if unicode.IsLetter(c) || unicode.IsNumber(c) || c == '-' || c == '_' {
			slug = append(slug, c)
		} else {
			slug = append(slug, '_')
		}
		if len(slug) == 48 {
			break
		}
	}
	filename := fmt.Sprintf("scenario_%s_%s.zip", string(slug), sc.ID)
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="scenario_%s.zip"; filename*=UTF-8''%s`,
		sc.ID, pyQuote(filename)))
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, tmp)
}

// ── загрузка ─────────────────────────────────────────────────────────────────

type importReport struct {
	Imported bool           `json:"imported"`
	Reason   *string        `json:"reason"`
	ID       *string        `json:"id"`
	Created  map[string]int `json:"created"`
	Skipped  map[string]int `json:"skipped"`
	Warnings []string       `json:"warnings"`
}

type archiveError string

func (e archiveError) Error() string { return string(e) }

type importer struct {
	s      *Server
	ctx    context.Context
	tx     pgx.Tx
	zip    *zip.Reader
	root   uuid.UUID
	owner  uuid.UUID
	report *importReport
}

func (im *importer) created(key string) { im.report.Created[key]++ }
func (im *importer) skipped(key string) { im.report.Skipped[key]++ }

// readJSON — _read_zip_json: файла нет — fallback.
func (im *importer) readJSON(name string, fallback any) (any, error) {
	var file *zip.File
	for _, f := range im.zip.File {
		if f.Name == name {
			file = f // как у zipfile: при повторе имени берётся последний
		}
	}
	if file == nil {
		return fallback, nil
	}
	rc, err := file.Open()
	if err != nil {
		return nil, archiveError("Файл не является ZIP-архивом")
	}
	defer rc.Close()
	raw, err := io.ReadAll(rc)
	if err != nil {
		return nil, archiveError("Файл не является ZIP-архивом")
	}
	var out any
	if err := decodeNumbers(raw, &out); err != nil {
		return nil, archiveError("Некорректный " + name)
	}
	return out, nil
}

func (im *importer) list(name string) ([]any, error) {
	v, err := im.readJSON(name, []any{})
	if err != nil {
		return nil, err
	}
	out, _ := v.([]any)
	return out, nil
}

func (im *importer) exists(table string, id uuid.UUID) (bool, error) {
	var ok bool
	err := im.tx.QueryRow(im.ctx, `SELECT EXISTS (SELECT 1 FROM `+table+` WHERE id = $1)`, id).Scan(&ok)
	return ok, err
}

// existsAny — id из строки; пустое — нет.
func (im *importer) existsAny(table string, v any) (bool, error) {
	id, ok := v.(uuid.UUID)
	if !ok {
		return false, nil
	}
	return im.exists(table, id)
}

// parseID — _parse_uuid: пусто — nil, иначе uuid или ошибка.
func parseID(v any) (any, error) {
	switch x := v.(type) {
	case nil:
		return nil, nil
	case string:
		if x == "" {
			return nil, nil
		}
		id, err := uuid.Parse(x)
		if err != nil {
			return nil, fmt.Errorf("badly formed uuid %q", x)
		}
		return id, nil
	case uuid.UUID:
		return x, nil
	}
	return nil, fmt.Errorf("badly formed uuid %v", v)
}

// prepare — _prepare_entity + _filter_columns: колонки модели без id и hide, *_id как uuid, медиа обратно в адреса.
func (im *importer) prepare(t archTable, raw map[string]any, hide ...string) (archRow, error) {
	data := archRow{}
	for k, v := range raw {
		if k == "id" || containsStr(hide, k) || !containsStr(t.cols, k) {
			continue
		}
		data[k] = v
	}
	im.s.Media.rewriteMedia(data, false)
	for k, v := range data {
		// internal_id полигона — строка, а не uuid: Python падал бы на нём.
		if strings.HasSuffix(k, "_id") && k != "internal_id" {
			id, err := parseID(v)
			if err != nil {
				return nil, err
			}
			data[k] = id
		}
	}
	return data, nil
}

// insert — строка модели t с id из data; непришедшее и пустое получает умолчание модели,
// пустой JSON пишется как JSON null, как у SQLAlchemy.
func (im *importer) insert(t archTable, id uuid.UUID, data archRow) error {
	given := map[string]any{}
	cols := []string{`"id"`}
	exprs := []string{"$1"}
	for _, c := range t.cols {
		if c == "id" {
			continue
		}
		v, present := data[c]
		def, hasDef := t.defaults[c]
		switch {
		case present && v != nil:
			given[c] = v
			cols, exprs = append(cols, `"`+c+`"`), append(exprs, `r."`+c+`"`)
		case hasDef:
			cols, exprs = append(cols, `"`+c+`"`), append(exprs, def)
		case present && containsStr(t.json, c):
			cols, exprs = append(cols, `"`+c+`"`), append(exprs, `'null'::json`)
		}
	}
	raw, err := json.Marshal(given)
	if err != nil {
		return err
	}
	_, err = im.tx.Exec(im.ctx, `INSERT INTO `+t.name+` (`+strings.Join(cols, ", ")+`) SELECT `+strings.Join(exprs, ", ")+
		` FROM json_populate_record(NULL::`+t.name+`, $2::text::json) r`, id, string(raw))
	return err
}

// createIfMissing — _create_if_missing: есть — пропуск, нет — новая строка.
func (im *importer) createIfMissing(t archTable, id uuid.UUID, data archRow, key string) (bool, error) {
	ok, err := im.exists(t.name, id)
	if err != nil {
		return false, err
	}
	if ok {
		im.skipped(key)
		return false, nil
	}
	if err := im.insert(t, id, data); err != nil {
		return false, err
	}
	im.created(key)
	return true, nil
}

// rowsOf — словари списка с годным id.
func rowsOf(list []any) []map[string]any {
	var out []map[string]any
	for _, v := range list {
		if m, ok := v.(map[string]any); ok && m["id"] != nil {
			out = append(out, m)
		}
	}
	return out
}

func rawID(raw map[string]any) (uuid.UUID, bool, error) {
	v, err := parseID(raw["id"])
	if err != nil || v == nil {
		return uuid.Nil, false, err
	}
	return v.(uuid.UUID), true, nil
}

// ingest — ingest_list: строки файла, force поверх, с пропуском уже существующих.
func (im *importer) ingest(name string, t archTable, key string, force archRow, hide ...string) ([]map[string]any, error) {
	list, err := im.list(name)
	if err != nil {
		return nil, err
	}
	rows := rowsOf(list)
	for _, raw := range rows {
		id, ok, err := rawID(raw)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		data, err := im.prepare(t, raw, hide...)
		if err != nil {
			return nil, err
		}
		for k, v := range force {
			data[k] = v
		}
		if _, err := im.createIfMissing(t, id, data, key); err != nil {
			return nil, err
		}
	}
	return rows, nil
}

// setParents — родитель, которого не было при заведении строки, ставится потом.
func (im *importer) setParents(rows []map[string]any, table, column string) error {
	for _, raw := range rows {
		if raw[column] == nil || raw[column] == "" {
			continue
		}
		id, ok, err := rawID(raw)
		if err != nil || !ok {
			return err
		}
		parent, err := parseID(raw[column])
		if err != nil || parent == nil {
			return err
		}
		if _, err := im.tx.Exec(im.ctx, `UPDATE `+table+` SET `+column+` = $2 WHERE id = $1 AND `+column+` IS NULL
			AND EXISTS (SELECT 1 FROM `+table+` WHERE id = $2)`, id, parent); err != nil {
			return err
		}
	}
	return nil
}

// tableLink — _ensure_table_link: строка связи без id.
func (im *importer) tableLink(table string, cols []string, vals []any, key string) error {
	where := make([]string, len(cols))
	for i, c := range cols {
		where[i] = fmt.Sprintf("%s = $%d", c, i+1)
	}
	var ok bool
	if err := im.tx.QueryRow(im.ctx, `SELECT EXISTS (SELECT 1 FROM `+table+` WHERE `+strings.Join(where, " AND ")+`)`,
		vals...).Scan(&ok); err != nil {
		return err
	}
	if ok {
		im.skipped(key)
		return nil
	}
	marks := make([]string, len(cols))
	for i := range cols {
		marks[i] = fmt.Sprintf("$%d", i+1)
	}
	if _, err := im.tx.Exec(im.ctx, `INSERT INTO `+table+` (`+strings.Join(cols, ", ")+`) VALUES (`+strings.Join(marks, ", ")+`)`,
		vals...); err != nil {
		return err
	}
	im.created(key)
	return nil
}

func numberOr(v any, fallback float64) float64 {
	if n, ok := v.(json.Number); ok {
		if f, err := n.Float64(); err == nil {
			return f
		}
	}
	return fallback
}

// manifest — ManifestV1: проверяем то, что проверяет pydantic.
type manifest struct {
	version  int
	rule     *string
	root     uuid.UUID
	warnings []string
}

func readManifest(v any) (manifest, error) {
	var m manifest
	raw, ok := v.(map[string]any)
	if !ok {
		return m, archiveError("В архиве нет manifest.json")
	}
	var problems []string
	bad := func(field, msg string) { problems = append(problems, field+"\n  "+msg) }
	switch x := raw["format_version"].(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			m.version = int(n)
		} else if f, err := x.Float64(); err == nil && f == float64(int(f)) {
			m.version = int(f)
		} else {
			bad("format_version", "Input should be a valid integer")
		}
	case string:
		var n int
		if _, err := fmt.Sscan(strings.TrimSpace(x), &n); err == nil {
			m.version = n
		} else {
			bad("format_version", "Input should be a valid integer, unable to parse string as an integer")
		}
	case nil:
		if _, has := raw["format_version"]; has {
			bad("format_version", "Input should be a valid integer")
		} else {
			bad("format_version", "Field required")
		}
	default:
		bad("format_version", "Input should be a valid integer")
	}
	switch x := raw["root_scenario_id"].(type) {
	case string:
		id, err := uuid.Parse(x)
		if err != nil {
			bad("root_scenario_id", "Input should be a valid UUID")
		}
		m.root = id
	case nil:
		if _, has := raw["root_scenario_id"]; has {
			bad("root_scenario_id", "UUID input should be a string, bytes or UUID object")
		} else {
			bad("root_scenario_id", "Field required")
		}
	default:
		bad("root_scenario_id", "UUID input should be a string, bytes or UUID object")
	}
	for _, f := range []string{"exported_at", "rule_id_str", "app_hint"} {
		switch x := raw[f].(type) {
		case nil:
		case string:
			if f == "rule_id_str" {
				m.rule = &x
			}
		default:
			bad(f, "Input should be a valid string")
		}
	}
	for _, f := range []string{"files", "media", "warnings"} {
		v, has := raw[f]
		if !has {
			continue
		}
		list, ok := v.([]any)
		if !ok {
			bad(f, "Input should be a valid list")
			continue
		}
		for i, e := range list {
			switch f {
			case "media":
				if _, ok := e.(map[string]any); !ok {
					bad(fmt.Sprintf("%s.%d", f, i), "Input should be a valid dictionary")
				}
			default:
				str, ok := e.(string)
				if !ok {
					bad(fmt.Sprintf("%s.%d", f, i), "Input should be a valid string")
				} else if f == "warnings" {
					m.warnings = append(m.warnings, str)
				}
			}
		}
	}
	if len(problems) > 0 {
		word := "errors"
		if len(problems) == 1 {
			word = "error"
		}
		return m, archiveError(fmt.Sprintf("Некорректный manifest.json: %d validation %s for ManifestV1\n%s",
			len(problems), word, strings.Join(problems, "\n")))
	}
	return m, nil
}

func (s *Server) importArchive(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	var header *multipart.FileHeader
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") && r.ParseMultipartForm(maxUpload) == nil {
		if files := r.MultipartForm.File["file"]; len(files) > 0 {
			header = files[len(files)-1]
		}
	}
	if header == nil {
		s.answer(w, r, nil, failure{status: http.StatusUnprocessableEntity, problems: []problem{
			{Type: "missing", Loc: []any{"body", "file"}, Msg: "Field required"}}})
		return
	}
	if header.Filename == "" || !strings.HasSuffix(strings.ToLower(header.Filename), ".zip") {
		s.answer(w, r, nil, failure{status: http.StatusBadRequest, detail: "Ожидается .zip файл"})
		return
	}
	f, err := header.Open()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	defer f.Close()
	if header.Size == 0 {
		s.answer(w, r, nil, failure{status: http.StatusBadRequest, detail: "Пустой файл"})
		return
	}
	report, err := s.importZip(r.Context(), f, header.Size, u.ID)
	var bad archiveError
	if errors.As(err, &bad) {
		err = failure{status: http.StatusBadRequest, detail: string(bad)}
	}
	s.answer(w, r, report, err)
}

// importZip — import_scenario_archive одной транзакцией; не завели сценарий — откат.
func (s *Server) importZip(ctx context.Context, body io.ReaderAt, size int64, owner uuid.UUID) (*importReport, error) {
	zr, err := zip.NewReader(body, size)
	if err != nil {
		return nil, archiveError("Файл не является ZIP-архивом")
	}
	report := &importReport{Created: map[string]int{}, Skipped: map[string]int{}, Warnings: []string{}}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // после Commit ничего не делает
	im := &importer{s: s, ctx: ctx, tx: tx, zip: zr, owner: owner, report: report}
	if err := im.run(); err != nil {
		return nil, err
	}
	if !report.Imported {
		return report, nil
	}
	return report, tx.Commit(ctx)
}

func (im *importer) run() error {
	raw, err := im.readJSON("manifest.json", nil)
	if err != nil {
		return err
	}
	m, err := readManifest(raw)
	if err != nil {
		return err
	}
	if m.version != archiveFormat {
		return archiveError(fmt.Sprintf("Неподдерживаемая format_version=%d (ожидается %d)", m.version, archiveFormat))
	}
	im.root = m.root
	rootText := m.root.String()
	im.report.ID = &rootText
	if ok, err := im.exists("scenario", m.root); err != nil || ok {
		reason := "scenario_exists"
		im.report.Reason = &reason
		im.report.Warnings = append(im.report.Warnings, m.warnings...)
		return err
	}
	scenarioRaw, err := im.readJSON("scenario.json", nil)
	if err != nil {
		return err
	}
	sc, ok := scenarioRaw.(map[string]any)
	if !ok {
		return archiveError("В архиве нет scenario.json")
	}
	rule := sc["rule_id_str"]
	if !truthy(rule) && m.rule != nil {
		rule = *m.rule
	}
	if truthy(rule) {
		if _, known := Systems[fmt.Sprint(rule)]; !known {
			im.report.Warnings = append(im.report.Warnings, fmt.Sprintf("rules not found on target stand: %v", rule))
		}
	} else {
		im.report.Warnings = append(im.report.Warnings, "В архиве не указана система правил: выберите её в настройках сценария")
	}
	data, err := im.prepare(archScenario, sc, append(scenarioHidden, "created")...)
	if err != nil {
		return err
	}
	data["user_id"], data["is_session_snapshot"] = im.owner, false
	data["source_scenario_id"], data["lifecycle_status"], data["launch_mode"] = nil, nil, nil
	if err := im.insert(archScenario, im.root, data); err != nil {
		return err
	}
	im.created("scenario")

	own := archRow{"scenario_id": im.root}
	if _, err := im.ingest("obstacles.json", archObstacle, "obstacles", own); err != nil {
		return err
	}
	places, err := im.ingest("locations.json", archLocation, "locations", own, "parent_location_id")
	if err != nil {
		return err
	}
	if err := im.setParents(places, "location", "parent_location_id"); err != nil {
		return err
	}
	if _, err := im.ingest("map_polygons.json", archPolygon, "map_polygons", nil); err != nil {
		return err
	}
	if _, err := im.ingest("npcs.json", archNPC, "npcs", own); err != nil {
		return err
	}
	if _, err := im.ingest("items.json", archItem, "items", own); err != nil {
		return err
	}
	heroes, err := im.ingest("characters.json", archHero, "characters", nil)
	if err != nil {
		return err
	}
	for _, raw := range heroes {
		id, ok, err := rawID(raw)
		if err != nil {
			return err
		}
		if ok {
			if _, err := im.tx.Exec(im.ctx, `INSERT INTO character_scenario (character_id, scenario_id, origin)
				VALUES ($1, $2, 'native') ON CONFLICT (character_id, scenario_id) DO UPDATE SET origin = 'native'`,
				id, im.root); err != nil {
				return err
			}
		}
	}
	if err := im.ownership(); err != nil {
		return err
	}
	if err := im.containers(); err != nil {
		return err
	}
	if _, err := im.ingest("notes.json", archNote, "notes", own); err != nil {
		return err
	}
	if _, err := im.ingest("counters.json", archCounter, "counters", own); err != nil {
		return err
	}
	beats, err := im.ingest("story_beats.json", archBeat, "story_beats", own, "parent_story_beat_id")
	if err != nil {
		return err
	}
	if err := im.setParents(beats, "story_beat", "parent_story_beat_id"); err != nil {
		return err
	}
	if err := im.beatLinks(); err != nil {
		return err
	}
	if _, err := im.ingest("scene_exposures.json", archExposure, "scene_exposures", own); err != nil {
		return err
	}
	if _, err := im.ingest("audio_tracks.json", archTrack, "audio_tracks", archRow{"created_by": im.owner},
		"created_by", "created_at"); err != nil {
		return err
	}
	if err := im.exposureLinks(); err != nil {
		return err
	}
	if err := im.packs(); err != nil {
		return err
	}
	if _, err := im.ingest("todos.json", archTodo, "todos", own, todoHidden...); err != nil {
		return err
	}
	if err := TouchEdited(im.ctx, im.tx, im.root); err != nil {
		return err
	}
	if err := im.mediaFiles(); err != nil {
		return err
	}
	im.report.Imported = true
	im.report.Warnings = append(im.report.Warnings, m.warnings...)
	return nil
}

// ownership — item_ownership.json: владение персонажем или НПС уходит в его основной контейнер.
func (im *importer) ownership() error {
	list, err := im.list("item_ownership.json")
	if err != nil {
		return err
	}
	for _, raw := range rowsOf(list) {
		id, ok, err := rawID(raw)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		data, err := im.prepare(archOwnership, raw)
		if err != nil {
			return err
		}
		item, _ := data["item_id"].(uuid.UUID)
		if okItem, err := im.existsAny("game_item", data["item_id"]); err != nil {
			return err
		} else if !okItem {
			im.skipped("item_ownership")
			continue
		}
		owned := false
		for _, o := range []struct{ field, table string }{
			{"character_id", "player_character"}, {"npc_id", "npc"}, {"owner_item_id", "game_item"},
		} {
			if data[o.field] == nil {
				continue
			}
			found, err := im.existsAny(o.table, data[o.field])
			if err != nil {
				return err
			}
			if found {
				owned = true
			} else {
				data[o.field] = nil
			}
		}
		if !owned {
			im.skipped("item_ownership")
			continue
		}
		hero, isHero := data["character_id"].(uuid.UUID)
		npc, isNPC := data["npc_id"].(uuid.UUID)
		if isHero || isNPC {
			link, err := linkOf(im.ctx, im.tx, item)
			if err != nil {
				return err
			}
			if link == nil {
				if isHero && isNPC {
					return errors.New("Нужен ровно один владелец: персонаж или НПС")
				}
				column, owner := "character_id", hero
				if isNPC {
					column, owner = "npc_id", npc
				}
				root := im.root
				container, err := defaultContainer(im.ctx, im.tx, &root, column, owner)
				if err != nil {
					return err
				}
				var qty *int
				if n, ok := data["qty"].(json.Number); ok {
					if v, err := n.Int64(); err == nil {
						q := int(v)
						qty = &q
					}
				}
				var equipped *bool
				if b, ok := data["equipped"].(bool); ok {
					equipped = &b
				}
				if _, err := placeItem(im.ctx, im.tx, item, container, qty, equipped); err != nil {
					return err
				}
				im.created("item_ownership")
			}
			continue
		}
		if _, err := im.createIfMissing(archOwnership, id, data, "item_ownership"); err != nil {
			return err
		}
	}
	return nil
}

// containers — контейнеры, кошельки и стопки.
func (im *importer) containers() error {
	list, err := im.list("inventories.json")
	if err != nil {
		return err
	}
	for _, raw := range rowsOf(list) {
		id, ok, err := rawID(raw)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		data, err := im.prepare(archInventory, raw)
		if err != nil {
			return err
		}
		data["scenario_id"] = im.root
		for _, o := range []struct{ field, table string }{{"character_id", "player_character"}, {"npc_id", "npc"}} {
			if data[o.field] == nil {
				continue
			}
			found, err := im.existsAny(o.table, data[o.field])
			if err != nil {
				return err
			}
			if !found {
				data[o.field] = nil
			}
		}
		if truthy(data["is_default"]) {
			taken := false
			column, owner := "", data["character_id"]
			if owner != nil {
				column = "character_id"
			} else if data["npc_id"] != nil {
				column, owner = "npc_id", data["npc_id"]
			}
			if column != "" {
				if err := im.tx.QueryRow(im.ctx, `SELECT EXISTS (SELECT 1 FROM inventory WHERE is_default AND `+column+` = $1)`,
					owner).Scan(&taken); err != nil {
					return err
				}
			}
			if taken || column == "" {
				data["is_default"] = false
			}
		}
		if _, has := data["data"]; !has {
			data["data"] = map[string]any{}
		}
		if _, err := im.createIfMissing(archInventory, id, data, "inventories"); err != nil {
			return err
		}
	}

	if list, err = im.list("wallets.json"); err != nil {
		return err
	}
	for _, raw := range rowsOf(list) {
		id, okID, err := rawID(raw)
		if err != nil {
			return err
		}
		data, err := im.prepare(archWallet, raw)
		if err != nil {
			return err
		}
		hero := data["character_id"]
		found, err := im.existsAny("player_character", hero)
		if err != nil {
			return err
		}
		if !okID || !found {
			im.skipped("wallets")
			continue
		}
		var taken bool
		if err := im.tx.QueryRow(im.ctx, `SELECT EXISTS (SELECT 1 FROM wallet WHERE character_id = $1)`, hero).Scan(&taken); err != nil {
			return err
		}
		if taken {
			im.skipped("wallets")
			continue
		}
		if _, has := data["data"]; !has {
			data["data"] = map[string]any{"balances": map[string]any{}}
		}
		if _, err := im.createIfMissing(archWallet, id, data, "wallets"); err != nil {
			return err
		}
	}

	if list, err = im.list("inventory_items.json"); err != nil {
		return err
	}
	for _, raw := range rowsOf(list) {
		id, okID, err := rawID(raw)
		if err != nil {
			return err
		}
		data, err := im.prepare(archStack, raw)
		if err != nil {
			return err
		}
		item, isItem := data["item_id"].(uuid.UUID)
		usable := okID && isItem
		if usable {
			if usable, err = im.existsAny("game_item", item); err != nil {
				return err
			}
		}
		if usable {
			if usable, err = im.existsAny("inventory", data["inventory_id"]); err != nil {
				return err
			}
		}
		if usable {
			link, err := linkOf(im.ctx, im.tx, item)
			if err != nil {
				return err
			}
			usable = link == nil
		}
		if !usable {
			im.skipped("inventory_items")
			continue
		}
		if _, err := im.createIfMissing(archStack, id, data, "inventory_items"); err != nil {
			return err
		}
	}
	return nil
}

// links — id связей из списка; годные и существующие.
func (im *importer) links(v any, table string) ([]uuid.UUID, error) {
	list, _ := v.([]any)
	var out []uuid.UUID
	for _, e := range list {
		id, err := parseID(e)
		if err != nil {
			return nil, err
		}
		if id == nil {
			continue
		}
		found, err := im.existsAny(table, id)
		if err != nil {
			return nil, err
		}
		if found {
			out = append(out, id.(uuid.UUID))
		}
	}
	return out, nil
}

func (im *importer) beatLinks() error {
	list, err := im.list("story_beat_links.json")
	if err != nil {
		return err
	}
	for _, v := range list {
		link, ok := v.(map[string]any)
		if !ok {
			continue
		}
		beat, err := parseID(link["story_beat_id"])
		if err != nil {
			return err
		}
		found, err := im.existsAny("story_beat", beat)
		if err != nil {
			return err
		}
		if !found {
			im.skipped("story_beat_links")
			continue
		}
		for _, l := range []struct{ key, table, col string }{
			{"location_ids", "location", "location_id"}, {"npc_ids", "npc", "npc_id"},
		} {
			ids, err := im.links(link[l.key], l.table)
			if err != nil {
				return err
			}
			for _, id := range ids {
				if err := im.tableLink("story_beat_"+strings.TrimSuffix(l.col, "_id"), []string{"story_beat_id", l.col},
					[]any{beat, id}, "story_beat_links"); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (im *importer) exposureLinks() error {
	list, err := im.list("scene_exposure_links.json")
	if err != nil {
		return err
	}
	for _, v := range list {
		link, ok := v.(map[string]any)
		if !ok {
			continue
		}
		se, err := parseID(link["scene_exposure_id"])
		if err != nil {
			return err
		}
		found, err := im.existsAny("scene_exposure", se)
		if err != nil {
			return err
		}
		if !found {
			im.skipped("scene_exposure_links")
			continue
		}
		for _, l := range []struct{ key, table, link, col string }{
			{"npc_ids", "npc", "scene_exposure_npc", "npc_id"},
			{"item_ids", "game_item", "scene_exposure_item", "item_id"},
			{"obstacle_ids", "obstacle", "scene_exposure_obstacle", "obstacle_id"},
		} {
			ids, err := im.links(link[l.key], l.table)
			if err != nil {
				return err
			}
			for _, id := range ids {
				if err := im.tableLink(l.link, []string{"scene_exposure_id", l.col}, []any{se, id}, "scene_exposure_links"); err != nil {
					return err
				}
			}
		}
		for _, l := range []struct {
			key, ref, table string
			t               archTable
			report          string
		}{
			{"template_npcs", "template_npc_id", "npc", archTplNPC, "scene_exposure_template_npcs"},
			{"template_items", "template_item_id", "game_item", archTplItem, "scene_exposure_template_items"},
		} {
			entries, _ := link[l.key].([]any)
			for _, e := range entries {
				entry, ok := e.(map[string]any)
				if !ok {
					continue
				}
				ref, err := parseID(entry[l.ref])
				if err != nil {
					return err
				}
				found, err := im.existsAny(l.table, ref)
				if err != nil {
					return err
				}
				if !found {
					im.skipped(l.report)
					continue
				}
				linkID, err := parseID(entry["id"])
				if err != nil {
					return err
				}
				if linkID != nil {
					taken, err := im.exists(l.t.name, linkID.(uuid.UUID))
					if err != nil {
						return err
					}
					if taken {
						im.skipped(l.report)
						continue
					}
				} else {
					linkID = uuid.New()
				}
				qty := 1
				if truthy(entry["qty"]) {
					qty = int(numberOr(entry["qty"], 1))
				}
				if err := im.insert(l.t, linkID.(uuid.UUID), archRow{"scene_exposure_id": se, l.ref: ref,
					"qty": json.Number(fmt.Sprint(qty))}); err != nil {
					return err
				}
				im.created(l.report)
			}
		}
		audio, _ := link["audio"].([]any)
		for _, e := range audio {
			entry, ok := e.(map[string]any)
			if !ok {
				continue
			}
			track, err := parseID(entry["audio_track_id"])
			if err != nil {
				return err
			}
			found, err := im.existsAny("audio_track", track)
			if err != nil {
				return err
			}
			if !found {
				im.skipped("scene_exposure_audio")
				continue
			}
			var taken bool
			if err := im.tx.QueryRow(im.ctx, `SELECT EXISTS (SELECT 1 FROM scene_exposure_audio
				WHERE scene_exposure_id = $1 AND audio_track_id = $2)`, se, track).Scan(&taken); err != nil {
				return err
			}
			if taken {
				im.skipped("scene_exposure_audio")
				continue
			}
			loop := true
			if v, has := entry["loop"]; has {
				loop = truthy(v)
			}
			var preset *uuid.UUID
			if id, ok := track.(uuid.UUID); ok {
				if preset, err = im.importPreset(id, entry["preset"]); err != nil {
					return err
				}
			}
			if _, err := im.tx.Exec(im.ctx, `INSERT INTO scene_exposure_audio (scene_exposure_id, audio_track_id, volume, loop,
				fade_in, fade_out, order_num, preset_id) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, se, track,
				numberOr(entry["volume"], 0.5), loop, numberOr(entry["fade_in"], 2.0), numberOr(entry["fade_out"], 2.0),
				int(numberOr(entry["order_num"], 0)), preset); err != nil {
				return err
			}
			im.created("scene_exposure_audio")
		}
	}
	return nil
}

func (im *importer) packs() error {
	blob, err := im.readJSON("entity_packs.json", map[string]any{})
	if err != nil {
		return err
	}
	packs, ok := blob.(map[string]any)
	if !ok {
		return nil
	}
	each := func(key string, t archTable, report string, check func(archRow) (bool, error), force archRow) error {
		list, _ := packs[key].([]any)
		for _, raw := range rowsOf(list) {
			id, ok, err := rawID(raw)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			data, err := im.prepare(t, raw)
			if err != nil {
				return err
			}
			for k, v := range force {
				data[k] = v
			}
			if check != nil {
				fine, err := check(data)
				if err != nil {
					return err
				}
				if !fine {
					im.skipped(report)
					continue
				}
			}
			if _, err := im.createIfMissing(t, id, data, report); err != nil {
				return err
			}
		}
		return nil
	}
	refExists := func(field, table string) func(archRow) (bool, error) {
		return func(d archRow) (bool, error) { return im.existsAny(table, d[field]) }
	}
	noScenario := archRow{"scenario_id": nil}
	if err := each("template_items", archItem, "template_items", nil, noScenario); err != nil {
		return err
	}
	if err := each("template_npcs", archNPC, "template_npcs", nil, noScenario); err != nil {
		return err
	}
	if err := each("template_characters", archHero, "template_characters", nil, nil); err != nil {
		return err
	}
	if err := each("template_item_ownership", archOwnership, "template_item_ownership", refExists("item_id", "game_item"), nil); err != nil {
		return err
	}
	if err := each("packs", archPack, "entity_packs", nil, nil); err != nil {
		return err
	}
	if err := each("members", archMember, "entity_pack_members", refExists("pack_id", "entity_pack"), nil); err != nil {
		return err
	}
	packLink := func(d archRow) (bool, error) {
		found, err := im.existsAny("entity_pack", d["pack_id"])
		if err == nil && !found {
			pack := "None"
			if d["pack_id"] != nil {
				pack = fmt.Sprint(d["pack_id"])
			}
			im.report.Warnings = append(im.report.Warnings, "entity pack missing for scenario link: "+pack)
		}
		return found, err
	}
	root := archRow{"scenario_id": im.root}
	if err := each("scenario_links", archPackLink, "scenario_entity_pack_links", packLink, root); err != nil {
		return err
	}
	return each("template_entity_links", archTplLink, "scenario_template_entity_links", nil, root)
}

// writeNew — новый файл из потока; недописанный убирается, иначе следующая загрузка сочла бы его готовым.
func writeNew(dest string, src io.Reader) error {
	f, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, src)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(dest)
	}
	return err
}

// mediaFiles — файлы media/… в MEDIA_ROOT; уже лежащие не перезаписываются.
func (im *importer) mediaFiles() error {
	root := filepath.Clean(im.s.Media.Root)
	for _, f := range im.zip.File {
		rel, ok := strings.CutPrefix(f.Name, "media/")
		if !ok || f.FileInfo().IsDir() || strings.HasSuffix(f.Name, "/") || rel == "" {
			continue
		}
		bad := false
		for _, part := range strings.Split(rel, "/") {
			if part == ".." {
				bad = true
			}
		}
		dest := filepath.Join(root, rel)
		if bad || !strings.HasPrefix(dest, root+string(filepath.Separator)) {
			continue
		}
		if _, err := os.Stat(dest); err == nil {
			im.skipped("media_files")
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		err = writeNew(dest, rc)
		rc.Close()
		if err != nil {
			return err
		}
		im.created("media_files")
	}
	return nil
}
