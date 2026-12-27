package core

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Заготовки сцен (scene_exposure) у локаций и узлов сюжета: как их отдаёт и сохраняет Python
// (SceneExposureOut, SceneExposurePreview, sync_scene_exposures в routes/_helpers.py).

// pyFloat — дробное число, записанное как у Python: 10 → 10.0. Иначе разошлась бы версия карточки.
type pyFloat float64

func (f pyFloat) MarshalJSON() ([]byte, error) {
	if math.IsInf(float64(f), 0) || math.IsNaN(float64(f)) {
		return nil, fmt.Errorf("число %v Python записал бы как Infinity или NaN", float64(f))
	}
	return []byte(pyFloatRepr(float64(f))), nil
}

// pyFloatRepr — repr(float) у Python: кратчайшие цифры; показатель — только при 10^16 и больше
// или меньше 10^-4, и не короче двух знаков (1e+16, 1e-05); целое — с .0.
func pyFloatRepr(f float64) string {
	if f == 0 {
		if math.Signbit(f) {
			return "-0.0"
		}
		return "0.0"
	}
	s := strconv.FormatFloat(f, 'e', -1, 64)
	sign := ""
	if s[0] == '-' {
		sign, s = "-", s[1:]
	}
	mant, expText, _ := strings.Cut(s, "e")
	exp, _ := strconv.Atoi(expText)
	digits := strings.Replace(mant, ".", "", 1)
	switch {
	case exp < -4 || exp >= 16:
		out := digits[:1]
		if len(digits) > 1 {
			out += "." + digits[1:]
		}
		expSign := "+"
		if exp < 0 {
			expSign, exp = "-", -exp
		}
		return sign + out + fmt.Sprintf("e%s%02d", expSign, exp)
	case exp < 0:
		return sign + "0." + strings.Repeat("0", -exp-1) + digits
	case len(digits) <= exp+1:
		return sign + digits + strings.Repeat("0", exp+1-len(digits)) + ".0"
	default:
		return sign + digits[:exp+1] + "." + digits[exp+1:]
	}
}

type templateNPCLink struct {
	TemplateNPC npcListItem `json:"template_npc"`
	Qty         int         `json:"qty"`
}

type templateItemLink struct {
	TemplateItem itemWithOwner `json:"template_item"`
	Qty          int           `json:"qty"`
}

type obstacleOut struct {
	Name                  string         `json:"name"`
	Tags                  []string       `json:"tags"`
	DescriptionForMaster  *string        `json:"description_for_master"`
	DescriptionForPlayers *string        `json:"description_for_players"`
	Data                  map[string]any `json:"data"`
	ID                    uuid.UUID      `json:"id"`
}

type audioTrackOut struct {
	ID          uuid.UUID  `json:"id"`
	Name        string     `json:"name"`
	Description *string    `json:"description"`
	URL         string     `json:"url"`
	Duration    *int       `json:"duration"`
	FileSize    *int       `json:"file_size"`
	MimeType    *string    `json:"mime_type"`
	Tags        []string   `json:"tags"`
	CreatedBy   *uuid.UUID `json:"created_by"`
	// Заготовки трека — только в списке и карточке трека, в связях их нет.
	Presets *[]audioPresetOut `json:"presets,omitempty"`
}

type audioLinkOut struct {
	AudioTrackID uuid.UUID       `json:"audio_track_id"`
	Volume       pyFloat         `json:"volume"`
	Loop         bool            `json:"loop"`
	FadeIn       pyFloat         `json:"fade_in"`
	FadeOut      pyFloat         `json:"fade_out"`
	OrderNum     int             `json:"order_num"`
	PresetID     *uuid.UUID      `json:"preset_id"`
	Preset       *audioPresetOut `json:"preset"`
	AudioTrack   audioTrackOut   `json:"audio_track"`
}

type exposureOut struct {
	ID                *uuid.UUID         `json:"id"`
	Name              string             `json:"name"`
	Tags              []string           `json:"tags"`
	OrderNum          int                `json:"order_num"`
	LocationID        *uuid.UUID         `json:"location_id"`
	StoryBeatID       *uuid.UUID         `json:"story_beat_id"`
	Items             []itemWithOwner    `json:"items"`
	NPCs              []npcListItem      `json:"npcs"`
	TemplateNPCLinks  []templateNPCLink  `json:"template_npc_links"`
	TemplateItemLinks []templateItemLink `json:"template_item_links"`
	Obstacles         []obstacleOut      `json:"obstacles"`
	AudioTracks       []audioLinkOut     `json:"audio_tracks"`
}

// exposurePreview — короткая сводка заготовки для списка (SceneExposurePreview).
type exposurePreview struct {
	ID                   uuid.UUID `json:"id"`
	Name                 string    `json:"name"`
	OrderNum             int       `json:"order_num"`
	Tags                 []string  `json:"tags"`
	NPCNormal            int       `json:"npc_normal"`
	NPCEnemy             int       `json:"npc_enemy"`
	NPCDead              int       `json:"npc_dead"`
	NPCEnemyDead         int       `json:"npc_enemy_dead"`
	TemplateNPCNormal    int       `json:"template_npc_normal"`
	TemplateNPCEnemy     int       `json:"template_npc_enemy"`
	TemplateNPCDead      int       `json:"template_npc_dead"`
	TemplateNPCEnemyDead int       `json:"template_npc_enemy_dead"`
	TemplateNPCQty       int       `json:"template_npc_qty"`
	ItemCount            int       `json:"item_count"`
	TemplateItemQty      int       `json:"template_item_qty"`
	ObstacleCount        int       `json:"obstacle_count"`
	AudioCount           int       `json:"audio_count"`
}

// exposureRow — заготовка без содержимого.
type exposureRow struct {
	id, owner           uuid.UUID
	name                string
	tags                []string
	order               int
	location, storyBeat *uuid.UUID
}

// exposureRows — заготовки владельцев (column: location_id или story_beat_id) по порядку.
func exposureRows(ctx context.Context, q querier, column string, owners []uuid.UUID) ([]exposureRow, error) {
	rows, err := q.Query(ctx, `SELECT id, `+column+`, name, tags, order_num, location_id, story_beat_id
		FROM scene_exposure WHERE `+column+` = ANY($1) ORDER BY order_num, name, id`, owners)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (exposureRow, error) {
		var e exposureRow
		err := r.Scan(&e.id, &e.owner, &e.name, &e.tags, &e.order, &e.location, &e.storyBeat)
		return e, err
	})
}

func exposureIDs(list []exposureRow) []uuid.UUID {
	ids := make([]uuid.UUID, len(list))
	for i, e := range list {
		ids[i] = e.id
	}
	return ids
}

// npcsOf — НПС заготовок через таблицу связи (link: scene_exposure_npc или шаблоны).
func exposureNPCs(ctx context.Context, q querier, sql string, exposures []uuid.UUID) (map[uuid.UUID][]npcListItem, map[uuid.UUID][]int, error) {
	rows, err := q.Query(ctx, sql, exposures)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	out, qty := map[uuid.UUID][]npcListItem{}, map[uuid.UUID][]int{}
	for rows.Next() {
		var e uuid.UUID
		var n npcListItem
		var count *int
		if err := rows.Scan(&e, &count, &n.ID, &n.Name, &n.Tags, &n.DescriptionForMaster, &n.DescriptionForPlayers,
			&n.IconURL, &n.ImgURL); err != nil {
			return nil, nil, err
		}
		n.IconURL, n.ImgURL = httpURL(n.IconURL), httpURL(n.ImgURL)
		// Внутри заготовки Python сцены самого НПС не загружает: список пуст.
		n.ExposureNames = []string{}
		out[e] = append(out[e], n)
		qty[e] = append(qty[e], qtyOf(count))
	}
	return out, qty, rows.Err()
}

func qtyOf(n *int) int {
	if n == nil || *n == 0 {
		return 1
	}
	return *n
}

func exposureItems(ctx context.Context, q querier, sql string, exposures []uuid.UUID) (map[uuid.UUID][]itemWithOwner, map[uuid.UUID][]int, error) {
	rows, err := q.Query(ctx, sql, exposures)
	if err != nil {
		return nil, nil, err
	}
	type pair struct {
		exposure uuid.UUID
		qty      int
		item     itemRow
	}
	found, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (pair, error) {
		var p pair
		var count *int
		it, err := scanItem(r, &p.exposure, &count)
		p.item, p.qty = it, qtyOf(count)
		return p, err
	})
	if err != nil {
		return nil, nil, err
	}
	ids := make([]uuid.UUID, len(found))
	for i, p := range found {
		ids[i] = p.item.ID
	}
	who, err := itemOwners(ctx, q, ids)
	if err != nil {
		return nil, nil, err
	}
	out, qty := map[uuid.UUID][]itemWithOwner{}, map[uuid.UUID][]int{}
	for _, p := range found {
		it := p.item
		out[p.exposure] = append(out[p.exposure], itemWithOwner{Name: it.Name, Tags: it.Tags,
			DescriptionForMaster: it.DescriptionForMaster, DescriptionForPlayers: it.DescriptionForPlayers,
			IconURL: it.IconURL, ImgURL: it.ImgURL, QuestHTMLMark: it.QuestHTMLMark, ID: it.ID,
			Owner: who[it.ID], ExposureNames: []string{}})
		qty[p.exposure] = append(qty[p.exposure], p.qty)
	}
	return out, qty, nil
}

const npcListColumns = `n.id, n.name, n.tags, n.description_for_master, n.description_for_players, n.icon_url, n.img_url`

// exposuresOf — заготовки владельцев целиком, по владельцу.
func exposuresOf(ctx context.Context, q querier, column string, owners []uuid.UUID) (map[uuid.UUID][]exposureOut, error) {
	list, err := exposureRows(ctx, q, column, owners)
	if err != nil {
		return nil, err
	}
	out := map[uuid.UUID][]exposureOut{}
	if len(list) == 0 {
		return out, nil
	}
	ids := exposureIDs(list)
	npcs, _, err := exposureNPCs(ctx, q, `SELECT l.scene_exposure_id, NULL::int, `+npcListColumns+`
		FROM scene_exposure_npc l JOIN npc n ON n.id = l.npc_id WHERE l.scene_exposure_id = ANY($1) ORDER BY n.name, n.id`, ids)
	if err != nil {
		return nil, err
	}
	tplNPCs, tplNPCQty, err := exposureNPCs(ctx, q, `SELECT l.scene_exposure_id, l.qty, `+npcListColumns+`
		FROM scene_exposure_template_npc l JOIN npc n ON n.id = l.template_npc_id WHERE l.scene_exposure_id = ANY($1)
		ORDER BY n.name, l.id`, ids)
	if err != nil {
		return nil, err
	}
	items, _, err := exposureItems(ctx, q, `SELECT `+itemColumns+`, l.scene_exposure_id, NULL::int
		FROM scene_exposure_item l JOIN game_item ON game_item.id = l.item_id WHERE l.scene_exposure_id = ANY($1)
		ORDER BY game_item.name, game_item.id`, ids)
	if err != nil {
		return nil, err
	}
	tplItems, tplItemQty, err := exposureItems(ctx, q, `SELECT `+itemColumns+`, l.scene_exposure_id, l.qty
		FROM scene_exposure_template_item l JOIN game_item ON game_item.id = l.template_item_id
		WHERE l.scene_exposure_id = ANY($1) ORDER BY game_item.name, l.id`, ids)
	if err != nil {
		return nil, err
	}
	obstacles, err := exposureObstacles(ctx, q, ids)
	if err != nil {
		return nil, err
	}
	audio, err := exposureAudio(ctx, q, ids)
	if err != nil {
		return nil, err
	}
	for _, e := range list {
		id := e.id
		x := exposureOut{ID: &id, Name: e.name, Tags: e.tags, OrderNum: e.order, LocationID: e.location,
			StoryBeatID: e.storyBeat, Items: orEmpty(items[id]), NPCs: orEmpty(npcs[id]),
			Obstacles: orEmpty(obstacles[id]), AudioTracks: orEmpty(audio[id]),
			TemplateNPCLinks: []templateNPCLink{}, TemplateItemLinks: []templateItemLink{}}
		for i, n := range tplNPCs[id] {
			x.TemplateNPCLinks = append(x.TemplateNPCLinks, templateNPCLink{TemplateNPC: n, Qty: tplNPCQty[id][i]})
		}
		for i, it := range tplItems[id] {
			x.TemplateItemLinks = append(x.TemplateItemLinks, templateItemLink{TemplateItem: it, Qty: tplItemQty[id][i]})
		}
		out[e.owner] = append(out[e.owner], x)
	}
	return out, nil
}

func orEmpty[T any](list []T) []T {
	if list == nil {
		return []T{}
	}
	return list
}

func exposureObstacles(ctx context.Context, q querier, ids []uuid.UUID) (map[uuid.UUID][]obstacleOut, error) {
	rows, err := q.Query(ctx, `SELECT l.scene_exposure_id, o.id, o.name, o.tags, o.description_for_master,
		o.description_for_players, o.data::text
		FROM scene_exposure_obstacle l JOIN obstacle o ON o.id = l.obstacle_id
		WHERE l.scene_exposure_id = ANY($1) ORDER BY o.name, o.id`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[uuid.UUID][]obstacleOut{}
	for rows.Next() {
		var e uuid.UUID
		var o obstacleOut
		var data *string
		if err := rows.Scan(&e, &o.ID, &o.Name, &o.Tags, &o.DescriptionForMaster, &o.DescriptionForPlayers, &data); err != nil {
			return nil, err
		}
		o.Data = jsonObject(data)
		out[e] = append(out[e], o)
	}
	return out, rows.Err()
}

func exposureAudio(ctx context.Context, q querier, ids []uuid.UUID) (map[uuid.UUID][]audioLinkOut, error) {
	rows, err := q.Query(ctx, `SELECT l.scene_exposure_id, l.audio_track_id, l.volume, l.loop, l.fade_in, l.fade_out,
		l.order_num, l.preset_id, t.id, t.name, t.description, t.url, t.duration, t.file_size, t.mime_type, t.tags, t.created_by
		FROM scene_exposure_audio l JOIN audio_track t ON t.id = l.audio_track_id
		WHERE l.scene_exposure_id = ANY($1) ORDER BY l.order_num, t.name, t.id`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[uuid.UUID][]audioLinkOut{}
	for rows.Next() {
		var e uuid.UUID
		var a audioLinkOut
		var volume, fadeIn, fadeOut float64
		t := &a.AudioTrack
		if err := rows.Scan(&e, &a.AudioTrackID, &volume, &a.Loop, &fadeIn, &fadeOut, &a.OrderNum, &a.PresetID,
			&t.ID, &t.Name, &t.Description, &t.URL, &t.Duration, &t.FileSize, &t.MimeType, &t.Tags, &t.CreatedBy); err != nil {
			return nil, err
		}
		a.Volume, a.FadeIn, a.FadeOut = pyFloat(volume), pyFloat(fadeIn), pyFloat(fadeOut)
		out[e] = append(out[e], a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	return out, linkPresets(ctx, q, out)
}

// linkPresets дописывает связям их заготовки.
func linkPresets(ctx context.Context, q querier, links map[uuid.UUID][]audioLinkOut) error {
	var ids []uuid.UUID
	for _, list := range links {
		for _, l := range list {
			if l.PresetID != nil {
				ids = append(ids, *l.PresetID)
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := q.Query(ctx, `SELECT `+presetCols+` FROM audio_preset p WHERE p.id = ANY($1)`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	by := map[uuid.UUID]audioPresetOut{}
	for rows.Next() {
		p, err := scanPreset(rows)
		if err != nil {
			return err
		}
		by[p.ID] = p
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, list := range links {
		for i := range list {
			if id := list[i].PresetID; id != nil {
				if p, ok := by[*id]; ok {
					list[i].Preset = &p
				}
			}
		}
	}
	return nil
}

// exposurePreviews — сводки заготовок по владельцу, по порядку.
func exposurePreviews(ctx context.Context, q querier, column string, owners []uuid.UUID) (map[uuid.UUID][]exposurePreview, error) {
	list, err := exposureRows(ctx, q, column, owners)
	if err != nil {
		return nil, err
	}
	out := map[uuid.UUID][]exposurePreview{}
	if len(list) == 0 {
		return out, nil
	}
	ids := exposureIDs(list)
	byID := map[uuid.UUID]*exposurePreview{}
	previews := make([]exposurePreview, len(list))
	for i, e := range list {
		previews[i] = exposurePreview{ID: e.id, Name: e.name, OrderNum: e.order, Tags: e.tags}
		byID[e.id] = &previews[i]
	}
	rows, err := q.Query(ctx, `
		SELECT l.scene_exposure_id, false, 1, n.tags::text FROM scene_exposure_npc l JOIN npc n ON n.id = l.npc_id
		WHERE l.scene_exposure_id = ANY($1)
		UNION ALL
		SELECT l.scene_exposure_id, true, l.qty, n.tags::text FROM scene_exposure_template_npc l
		LEFT JOIN npc n ON n.id = l.template_npc_id WHERE l.scene_exposure_id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var e uuid.UUID
		var template bool
		var count *int
		var tags *string
		if err := rows.Scan(&e, &template, &count, &tags); err != nil {
			rows.Close()
			return nil, err
		}
		p, n := byID[e], qtyOf(count)
		dead := tags != nil && slices.Contains(tagList(*tags), "dead")
		enemy := tags != nil && slices.Contains(tagList(*tags), "enemy")
		counters := [4]*int{&p.NPCNormal, &p.NPCEnemy, &p.NPCDead, &p.NPCEnemyDead}
		if template {
			counters = [4]*int{&p.TemplateNPCNormal, &p.TemplateNPCEnemy, &p.TemplateNPCDead, &p.TemplateNPCEnemyDead}
			p.TemplateNPCQty += n
		}
		switch {
		case dead && enemy:
			*counters[3] += n
		case enemy:
			*counters[1] += n
		case dead:
			*counters[2] += n
		default:
			*counters[0] += n
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows, err = q.Query(ctx, `
		SELECT scene_exposure_id, 'item', 1 FROM scene_exposure_item WHERE scene_exposure_id = ANY($1)
		UNION ALL SELECT scene_exposure_id, 'template_item', qty FROM scene_exposure_template_item WHERE scene_exposure_id = ANY($1)
		UNION ALL SELECT scene_exposure_id, 'obstacle', 1 FROM scene_exposure_obstacle WHERE scene_exposure_id = ANY($1)
		UNION ALL SELECT scene_exposure_id, 'audio', 1 FROM scene_exposure_audio WHERE scene_exposure_id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var e uuid.UUID
		var kind string
		var count *int
		if err := rows.Scan(&e, &kind, &count); err != nil {
			return nil, err
		}
		p := byID[e]
		switch kind {
		case "item":
			p.ItemCount++
		case "template_item":
			p.TemplateItemQty += qtyOf(count)
		case "obstacle":
			p.ObstacleCount++
		case "audio":
			p.AudioCount++
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, e := range list {
		out[e.owner] = append(out[e.owner], previews[i])
	}
	return out, nil
}

// tagList — теги из JSON-колонки; не список — пусто.
func tagList(raw string) []string {
	var out []string
	_ = decodeNumbers([]byte(raw), &out)
	return out
}

// ── сохранение ─────────────────────────────────────────────────────────────────

type qtyLink struct {
	id  uuid.UUID
	qty int
}

type obstacleIn struct {
	id                    *uuid.UUID
	name, master, players *string
	tags                  []string
	data                  map[string]any
}

type audioIn struct {
	track                   uuid.UUID
	volume, fadeIn, fadeOut float64
	loop                    bool
	order                   int
	preset                  *uuid.UUID
}

// exposureIn — заготовка из карточки (SceneExposureCreate).
type exposureIn struct {
	id                          *uuid.UUID
	name                        string
	order                       int
	npcs, items                 []uuid.UUID
	templateNPCs, templateItems []qtyLink
	obstacles                   []obstacleIn
	audio                       []audioIn
}

func readQtyLinks(b *Body, name string) []qtyLink {
	var out []qtyLink
	for _, l := range b.Objects(name) {
		l.Required("id")
		id := l.UUID("id")
		qty := l.Int("qty", 1)
		if id != nil {
			out = append(out, qtyLink{id: *id, qty: qty})
		}
	}
	return out
}

func readExposures(b *Body) []exposureIn {
	var out []exposureIn
	for _, e := range b.Objects("scene_exposures") {
		x := exposureIn{id: e.UUID("id")}
		e.Required("name")
		if name := e.Str("name", false); name != nil {
			x.name = *name
		}
		e.Strs("tags")
		x.order = e.Int("order_num", 0)
		e.UUID("location_id")
		e.UUID("story_beat_id")
		x.npcs = e.UUIDs("npc_ids")
		x.items = e.UUIDs("item_ids")
		x.templateNPCs = readQtyLinks(e, "template_npc_ids")
		x.templateItems = readQtyLinks(e, "template_item_ids")
		for _, o := range e.Objects("obstacles") {
			o.Required("name")
			in := obstacleIn{id: o.UUID("id"), name: o.Str("name", false), tags: o.Strs("tags"),
				master: o.Str("description_for_master", true), players: o.Str("description_for_players", true),
				data: o.Object("data")}
			x.obstacles = append(x.obstacles, in)
		}
		for _, a := range e.Objects("audio_ids") {
			a.Required("audio_track_id")
			in := audioIn{volume: a.Float("volume", 0.5), loop: a.Bool("loop", true), fadeIn: a.Float("fade_in", 2),
				fadeOut: a.Float("fade_out", 2), order: a.Int("order_num", 0), preset: a.UUID("preset_id")}
			if id := a.UUID("audio_track_id"); id != nil {
				in.track = *id
			}
			x.audio = append(x.audio, in)
		}
		out = append(out, x)
	}
	return out
}

var errBadRequest = func(detail string) error { return failure{status: http.StatusBadRequest, detail: detail} }

// templateIDs — шаблоны, доступные сценарию: из включённых наборов и привязанные напрямую. Наборы чужих правил
// тоже считаются: заготовка, где их шаблон остался после смены правил, должна сохраняться.
func templateIDs(ctx context.Context, tx pgx.Tx, scenario uuid.UUID, kind string) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	err := tx.QueryRow(ctx, `SELECT coalesce(array_agg(DISTINCT id), '{}') FROM (
			SELECT m.entity_id AS id FROM entity_pack_member m
			JOIN scenario_entity_pack_link p ON p.pack_id = m.pack_id AND p.enabled
			WHERE p.scenario_id = $1 AND m.entity_kind = $2
			UNION SELECT entity_id FROM scenario_template_entity_link
			WHERE scenario_id = $1 AND entity_kind = $2 AND enabled) t`, scenario, kind).Scan(&ids)
	return ids, err
}

// checkTemplates — все шаблоны доступны сценарию и это действительно шаблоны (без сценария).
func checkTemplates(ctx context.Context, tx pgx.Tx, scenario uuid.UUID, kind, table, what string, links []qtyLink) error {
	if len(links) == 0 {
		return nil
	}
	allowed, err := templateIDs(ctx, tx, scenario, kind)
	if err != nil {
		return err
	}
	ids := make([]uuid.UUID, len(links))
	for i, l := range links {
		if !slices.Contains(allowed, l.id) {
			return errBadRequest("Some template " + what + " not available for scenario")
		}
		ids[i] = l.id
	}
	var found int
	if err := tx.QueryRow(ctx, `SELECT count(DISTINCT id) FROM `+table+` WHERE id = ANY($1) AND scenario_id IS NULL`, ids).
		Scan(&found); err != nil {
		return err
	}
	if found != len(distinct(ids)) {
		return errBadRequest("Some template " + what + " not found in scenario")
	}
	return nil
}

func distinct(ids []uuid.UUID) []uuid.UUID {
	var out []uuid.UUID
	for _, id := range ids {
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

func countInScenario(ctx context.Context, tx pgx.Tx, table string, scenario uuid.UUID, ids []uuid.UUID) (int, error) {
	var n int
	err := tx.QueryRow(ctx, `SELECT count(*) FROM `+table+` WHERE scenario_id = $1 AND id = ANY($2)`, scenario, ids).Scan(&n)
	return n, err
}

// syncExposures приводит заготовки владельца к карточке: лишние удаляет, остальные переписывает.
// Ровно один из location и storyBeat задан. Теги заготовки сохранение не трогает, как у Python.
func syncExposures(ctx context.Context, tx pgx.Tx, r *http.Request, scenario uuid.UUID, column string, owner uuid.UUID, list []exposureIn) error {
	var keep []uuid.UUID
	for _, e := range list {
		if e.id != nil {
			keep = append(keep, *e.id)
		}
	}
	had, err := ownerObstacles(ctx, tx, column, owner)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM scene_exposure WHERE `+column+` = $1 AND NOT (id = ANY($2))`,
		owner, keepList(keep)); err != nil {
		return err
	}
	free := slices.Clone(had)
	var location, storyBeat *uuid.UUID
	if column == "location_id" {
		location = &owner
	} else {
		storyBeat = &owner
	}
	for _, e := range list {
		if npcs := distinct(e.npcs); len(npcs) > 0 {
			if n, err := countInScenario(ctx, tx, "npc", scenario, npcs); err != nil {
				return err
			} else if n != len(npcs) {
				return errBadRequest("Some NPC not found in scenario")
			}
		}
		if items := distinct(e.items); len(items) > 0 {
			if n, err := countInScenario(ctx, tx, "game_item", scenario, items); err != nil {
				return err
			} else if n != len(items) {
				return errBadRequest("Some items not found in scenario")
			}
		}
		if err := checkTemplates(ctx, tx, scenario, "npc", "npc", "NPC", e.templateNPCs); err != nil {
			return err
		}
		if err := checkTemplates(ctx, tx, scenario, "game_item", "game_item", "items", e.templateItems); err != nil {
			return err
		}
		for _, o := range e.obstacles {
			if o.name == nil || strings.TrimSpace(*o.name) == "" {
				return errBadRequest("Obstacle.name is required")
			}
		}

		var id uuid.UUID
		if e.id != nil {
			id = *e.id
			tag, err := tx.Exec(ctx, `UPDATE scene_exposure SET name = $4, order_num = $5, location_id = $6, story_beat_id = $7
				WHERE id = $1 AND scenario_id = $2 AND `+column+` = $3`, id, scenario, owner, e.name, e.order, location, storyBeat)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return errBadRequest(fmt.Sprintf("SceneExposure %s not found for this owner", id))
			}
			for _, table := range []string{"scene_exposure_npc", "scene_exposure_item", "scene_exposure_obstacle",
				"scene_exposure_template_npc", "scene_exposure_template_item"} {
				if _, err := tx.Exec(ctx, `DELETE FROM `+table+` WHERE scene_exposure_id = $1`, id); err != nil {
					return err
				}
			}
		} else {
			id = uuid.New()
			if _, err := tx.Exec(ctx, `INSERT INTO scene_exposure (id, scenario_id, name, order_num, location_id, story_beat_id)
				VALUES ($1, $2, $3, $4, $5, $6)`, id, scenario, e.name, e.order, location, storyBeat); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO scene_exposure_npc (scene_exposure_id, npc_id)
			SELECT $1, unnest($2::uuid[])`, id, distinct(e.npcs)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO scene_exposure_item (scene_exposure_id, item_id)
			SELECT $1, unnest($2::uuid[])`, id, distinct(e.items)); err != nil {
			return err
		}
		// Количество у повторённого шаблона — последнее присланное, как у Python.
		for _, t := range []struct {
			table, column string
			links         []qtyLink
		}{{"scene_exposure_template_npc", "template_npc_id", e.templateNPCs},
			{"scene_exposure_template_item", "template_item_id", e.templateItems}} {
			last := map[uuid.UUID]int{}
			for _, l := range t.links {
				last[l.id] = l.qty
			}
			for _, l := range t.links {
				if _, err := tx.Exec(ctx, `INSERT INTO `+t.table+` (id, scene_exposure_id, `+t.column+`, qty)
					VALUES ($1, $2, $3, $4)`, uuid.New(), id, l.id, last[l.id]); err != nil {
					return err
				}
			}
		}
		// Препятствие, которое уже было у владельца, правится на месте. Python каждый раз заводил его заново, а
		// прежняя строка оставалась в сценарии навсегда и ехала в каждую его копию.
		for _, o := range e.obstacles {
			if at := indexOf(free, o.id); at >= 0 {
				free = slices.Delete(free, at, at+1)
				if _, err := tx.Exec(ctx, `UPDATE obstacle SET name = $2, description_for_master = $3,
					description_for_players = $4, data = $5, tags = $6 WHERE id = $1`,
					*o.id, strings.TrimSpace(*o.name), o.master, o.players, jsonText(o.data), jsonText(orEmpty(o.tags))); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `INSERT INTO scene_exposure_obstacle (scene_exposure_id, obstacle_id) VALUES ($1, $2)`,
					id, *o.id); err != nil {
					return err
				}
				continue
			}
			oid := uuid.New()
			tags, err := NewTags(ctx, tx, r, scenario, orEmpty(o.tags))
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO obstacle (id, scenario_id, name, description_for_master,
				description_for_players, data, tags) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
				oid, scenario, strings.TrimSpace(*o.name), o.master, o.players, jsonText(o.data), jsonText(tags)); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO scene_exposure_obstacle (scene_exposure_id, obstacle_id) VALUES ($1, $2)`,
				id, oid); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `DELETE FROM scene_exposure_audio WHERE scene_exposure_id = $1`, id); err != nil {
			return err
		}
		for _, a := range e.audio {
			if err := presetOfTrack(ctx, tx, a.preset, a.track); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO scene_exposure_audio (scene_exposure_id, audio_track_id, volume, loop,
				fade_in, fade_out, order_num, preset_id) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
				id, a.track, a.volume, a.loop, a.fadeIn, a.fadeOut, a.order, a.preset); err != nil {
				return err
			}
		}
	}
	return dropLooseObstacles(ctx, tx, had)
}

func indexOf(ids []uuid.UUID, id *uuid.UUID) int {
	if id == nil {
		return -1
	}
	return slices.Index(ids, *id)
}

// ownerObstacles — препятствия заготовок локации или сюжетной точки.
func ownerObstacles(ctx context.Context, tx pgx.Tx, column string, owner uuid.UUID) ([]uuid.UUID, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT l.obstacle_id FROM scene_exposure_obstacle l
		JOIN scene_exposure e ON e.id = l.scene_exposure_id WHERE e.`+column+` = $1`, owner)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

// dropLooseObstacles стирает те из ids, которых больше нет ни в одной заготовке: вне заготовок препятствия
// сценария нигде не видны.
func dropLooseObstacles(ctx context.Context, tx pgx.Tx, ids []uuid.UUID) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `DELETE FROM obstacle o WHERE o.id = ANY($1)
		AND NOT EXISTS (SELECT 1 FROM scene_exposure_obstacle l WHERE l.obstacle_id = o.id)`, ids)
	return err
}

// keepList — пустой список для NOT (id = ANY(...)) без NULL.
func keepList(ids []uuid.UUID) []uuid.UUID {
	if ids == nil {
		return []uuid.UUID{}
	}
	return ids
}
