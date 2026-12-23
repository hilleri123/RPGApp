package core

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Экспозиция сцены (exposition_manager.py): мастер применяет к сцене заготовку из локации или
// сюжетной точки. НПС и свободные предметы встают в закрытую часть сцены, шаблоны копируются как
// из фабрики, препятствия — копией с новым id, музыка — в очередь плеера. Если заготовка взята
// у подлокации сцены, всё ложится в её контейнер, иначе — в корень.

func parseExpositionAction(b *Body) (wsAction, bool) {
	role, kind, ok := actionBase(b)
	if !ok || role != "master" || kind != "apply_exposition" {
		return wsAction{}, false
	}
	scene, ok1 := reqUUID(b, "scene_id")
	exposure, ok2 := reqUUID(b, "exposition_id")
	fromLoc, fromBeat := b.UUID("from_location_id"), b.UUID("from_story_beat")
	if !ok1 || !ok2 || b.Err() != nil {
		return wsAction{}, false
	}
	extra := &[]string{}
	return wsAction{role: "master", kind: kind, fields: []string{"scenes"}, scenes: true, runtime: true, extra: extra,
		// Шаблон НПС с предметами Python копирует с ошибкой (предметы копии не проходят его модель).
		ready: func(ctx context.Context, s *Server, w *liveWorld) bool {
			var owns bool
			err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM scene_exposure_template_npc t
				JOIN item_ownership o ON o.npc_id = t.template_npc_id JOIN game_item ON game_item.id = o.item_id
				WHERE t.scene_exposure_id = $1)`, exposure).Scan(&owns)
			return err == nil && !owns
		},
		run: func(ctx context.Context, s *Server, w *liveWorld, _ User) (bool, error) {
			return s.applyExposition(ctx, w, scene, exposure, fromLoc, fromBeat, extra)
		}}, true
}

// exposureSource — откуда взята заготовка: она сама и строка причины для очереди музыки.
type exposureSource struct {
	exposure innerExposure
	links    []audioLinkOut
	reason   queueReason
}

// findExposure — _find_exposure: сначала у локации, затем у сюжетной точки. Локации нет — отказ,
// даже если точка указана.
func (s *Server) findExposure(ctx context.Context, w *liveWorld, id uuid.UUID, fromLoc, fromBeat *uuid.UUID) (*exposureSource, error) {
	look := func(column, table string, owner uuid.UUID) (*exposureSource, error) {
		found, err := exposuresOf(ctx, s.DB, column, []uuid.UUID{owner})
		if err != nil {
			return nil, err
		}
		for _, e := range found[owner] {
			if e.ID != nil && *e.ID == id {
				return &exposureSource{exposure: innerExposures([]exposureOut{e})[0], links: e.AudioTracks}, nil
			}
		}
		return nil, nil
	}
	var src *exposureSource
	var err error
	if fromLoc != nil {
		if !w.has("location", *fromLoc) {
			return nil, nil
		}
		if src, err = look("location_id", "location", *fromLoc); err != nil || src != nil {
			return s.withReason(ctx, w, src, fromLoc, fromBeat, err)
		}
	}
	if fromBeat != nil {
		if !w.has("story_beat", *fromBeat) {
			return nil, nil
		}
		src, err = look("story_beat_id", "story_beat", *fromBeat)
	}
	return s.withReason(ctx, w, src, fromLoc, fromBeat, err)
}

// withReason — _build_audio_reason: источник — локация, если её прислали, иначе сюжетная точка.
func (s *Server) withReason(ctx context.Context, w *liveWorld, src *exposureSource, fromLoc, fromBeat *uuid.UUID, err error) (*exposureSource, error) {
	if err != nil || src == nil {
		return nil, err
	}
	src.reason = queueReason{Type: "exposure_applied", ExposureID: *src.exposure.ID, ExposureName: src.exposure.Name}
	table, owner := "location", fromLoc
	src.reason.SourceType = "location"
	if fromLoc == nil {
		table, owner = "story_beat", fromBeat
		src.reason.SourceType = "story_beat"
	}
	src.reason.SourceID = *owner
	var name string
	err = s.DB.QueryRow(ctx, `SELECT name FROM `+table+` WHERE id = $1 AND scenario_id = $2`, *owner, w.scenario).Scan(&name)
	if err == pgx.ErrNoRows {
		name, err = owner.String(), nil
	}
	src.reason.SourceName = name
	return src, err
}

// locationTree — _location_tree_ids: локация и все её потомки.
func (s *Server) locationTree(ctx context.Context, w *liveWorld, root uuid.UUID) (map[uuid.UUID]bool, error) {
	rows, err := s.DB.Query(ctx, `SELECT id, parent_location_id FROM location WHERE scenario_id = $1`, w.scenario)
	if err != nil {
		return nil, err
	}
	children := map[uuid.UUID][]uuid.UUID{}
	for rows.Next() {
		var id uuid.UUID
		var parent *uuid.UUID
		if err := rows.Scan(&id, &parent); err != nil {
			rows.Close()
			return nil, err
		}
		if parent != nil {
			children[*parent] = append(children[*parent], id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	tree := map[uuid.UUID]bool{}
	stack := []uuid.UUID{root}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if tree[cur] {
			continue
		}
		tree[cur] = true
		stack = append(stack, children[cur]...)
	}
	return tree, nil
}

// bucketFor — _bucket_for: контейнер локации внутри сцены, новый — с пустыми списками.
func (sc *sceneInner) bucketFor(location uuid.UUID) *sceneBucket {
	sc.syncProjection()
	for _, b := range sc.Containers {
		if b.LocationID == location {
			return b
		}
	}
	b := &sceneBucket{LocationID: location, CharacterIDs: []uuid.UUID{}, Public: newSide(), Private: newSide()}
	sc.Containers = append(sc.Containers, b)
	if location == sc.LocationID {
		sc.Public, sc.Private = b.Public, b.Private
	}
	return b
}

func (s *Server) applyExposition(ctx context.Context, w *liveWorld, sceneID, exposureID uuid.UUID,
	fromLoc, fromBeat *uuid.UUID, extra *[]string) (bool, error) {
	src, err := s.findExposure(ctx, w, exposureID, fromLoc, fromBeat)
	if err != nil || src == nil {
		return false, err
	}
	ex := src.exposure
	var queued bool
	ok, err := s.runScenes(ctx, w, func(ctx context.Context, sw *sceneWork) (bool, error) {
		sc := sw.find(sceneID)
		if sc == nil {
			return false, nil
		}
		if sc.Private == nil {
			sc.Private = newSide()
		}
		target := sc.LocationID
		if fromLoc != nil {
			tree, err := s.locationTree(ctx, w, sc.LocationID)
			if err != nil {
				return false, err
			}
			if tree[*fromLoc] {
				target = *fromLoc
			}
		}
		bucket := sc.bucketFor(target)
		if bucket.Private == nil {
			bucket.Private = newSide()
		}
		side := bucket.Private
		if bucket.LocationID == sc.LocationID {
			sc.Private = side
		}
		haveNPC, haveItem := idSet(side.NpcIDs), idSet(side.ItemIDs)
		for _, id := range ex.NPCIDs {
			if !haveNPC[id] {
				side.NpcIDs = append(side.NpcIDs, id)
				haveNPC[id] = true
			}
		}
		for _, id := range ex.ItemIDs {
			// _is_free_item: только свободный предмет стола.
			if sw.w.has("game_item", id) && !haveItem[id] {
				side.ItemIDs = append(side.ItemIDs, id)
				haveItem[id] = true
			}
		}
		var tpl *templateCloner
		for _, kind := range []string{"npc", "item"} {
			list := ex.TemplateNPCIDs
			if kind == "item" {
				list = ex.TemplateItemIDs
			}
			for _, id := range list {
				if tpl == nil {
					tpl = &templateCloner{s: s, w: w}
				}
				fresh, found, err := tpl.clone(ctx, sw.tx, kind, id)
				if err != nil {
					return false, err
				}
				if !found {
					continue
				}
				if kind == "npc" {
					side.NpcIDs = append(side.NpcIDs, fresh)
					sw.extra = appendOnce(sw.extra, "npcs")
				} else {
					side.ItemIDs = append(side.ItemIDs, fresh)
					sw.extra = appendOnce(sw.extra, "items")
				}
			}
		}
		for _, ob := range ex.Obstacles {
			ob.ID = uuid.New()
			raw, err := json.Marshal(ob)
			if err != nil {
				return false, err
			}
			norm, err := normalizeObstacle(raw)
			if err != nil {
				return false, err
			}
			// Python кладёт копию только в obstacles: obstacle_ids он не трогает.
			side.Obstacles = append(side.Obstacles, norm)
		}
		if bucket.LocationID == sc.LocationID {
			sc.Private = side
		}
		name, id := sc.Name, sc.ID
		src.reason.SceneName, src.reason.SceneID = &name, &id
		added, err := s.queueExposureAudio(ctx, sw.tx, w, src)
		if err != nil {
			return false, err
		}
		if added {
			queued = true
			sw.extra = appendOnce(sw.extra, "audio_queue")
		}
		return true, sw.recompute(ctx, sc)
	}, extra)
	if err != nil || !ok {
		return false, err
	}
	if queued {
		// set_field("audio_queue"): очередью владеет база, в документе она пуста.
		_ = s.Redis.Do(ctx, "JSON.SET", sessionKey(w.session, w.launched), ".audio_queue", "[]").Err()
	}
	return true, nil
}

// queueExposureAudio — apply_exposure_audio: треки заготовки в конец очереди плеера.
func (s *Server) queueExposureAudio(ctx context.Context, tx pgx.Tx, w *liveWorld, src *exposureSource) (bool, error) {
	if len(src.links) == 0 {
		return false, nil
	}
	var count int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM session_audio_queue WHERE session_id = $1`, w.session).Scan(&count); err != nil {
		return false, err
	}
	now := time.Now()
	for i, link := range src.links {
		l := audioLinkInner(link)
		t := link.AudioTrack
		e := queueEntry{ID: uuid.New(), AudioTrackID: l.AudioTrackID, TrackName: t.Name, TrackURL: t.URL,
			Volume: l.Volume, Loop: l.Loop, FadeIn: l.FadeIn, FadeOut: l.FadeOut, AddedAt: pyTime(now),
			PresetID: l.PresetID, PresetName: l.PresetName, StartSec: l.StartSec, EndSec: l.EndSec,
			Reason: src.reason, Position: count + i}
		if t.Duration != nil {
			d := pyFloat(*t.Duration)
			e.TrackDuration = &d
		}
		text, err := json.Marshal(e)
		if err != nil {
			return false, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO session_audio_queue (id, session_id, position, body)
			VALUES ($1, $2, $3, $4::text::json)`, e.ID, w.session, e.Position, string(text)); err != nil {
			return false, err
		}
	}
	return true, nil
}

func appendOnce(list []string, name string) []string {
	for _, v := range list {
		if v == name {
			return list
		}
	}
	return append(list, name)
}
