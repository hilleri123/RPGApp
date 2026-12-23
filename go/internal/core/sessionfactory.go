package core

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// inFactory — условие npcIn/itemIn/characterIn: шаблон этого вида из включённого набора сценария $2.
func inFactory(setKind string) string {
	return `id IN (SELECT m.entity_id FROM scenario_entity_pack_link l JOIN entity_pack_member m ON m.pack_id = l.pack_id
		WHERE l.scenario_id = $2 AND l.enabled IS TRUE AND m.entity_kind = '` + setKind + `')`
}

// Объект из фабрики (factory_manager.py): мастер заводит в игре копию шаблона из включённых
// наборов сущностей сценария — НПС, предмет или персонажа — и, если просил, кладёт её в закрытую
// часть сцены. Копия проходит проверку правилами (как с force: пишется и непрошедшая), получает
// теги игры и тег фронта, а copied_from указывает на шаблон.

// factoryKinds — вид объекта фабрики и его вид в наборе сущностей.
var factoryKinds = map[string]string{"npc": "npc", "item": "game_item", "character": "player_character"}

func parseFactoryAction(b *Body) (wsAction, bool) {
	role, kind, ok := actionBase(b)
	if !ok || role != "master" || kind != "create_factory_object" {
		return wsAction{}, false
	}
	objKind, ok1 := reqStr(b, "kind")
	id, ok2 := reqUUID(b, "object_id")
	scene := b.UUID("scene_id")
	if !ok1 || !ok2 || b.Err() != nil {
		return wsAction{}, false
	}
	fields := map[string][]string{"npc": {"npcs", "scenes"}, "item": {"items", "scenes"},
		"character": {"characters", "scenes"}}[objKind]
	return wsAction{role: "master", kind: kind, fields: fields, scenes: true,
		// Шаблон с предметами Python копирует с ошибкой (предметы клона не проходят его модель): пусть так и отвечает он.
		ready: func(ctx context.Context, s *Server, w *liveWorld) bool {
			column := map[string]string{"npc": "npc_id", "character": "character_id"}[objKind]
			if column == "" {
				return true
			}
			var owns bool
			err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM item_ownership o JOIN game_item ON game_item.id = o.item_id
				WHERE o.`+column+` = $1)`, id).Scan(&owns)
			return err == nil && !owns
		},
		run: func(ctx context.Context, s *Server, w *liveWorld, _ User) (bool, error) {
			return s.createFactoryObject(ctx, w, objKind, id, scene)
		}}, true
}

func (s *Server) createFactoryObject(ctx context.Context, w *liveWorld, kind string, template uuid.UUID, sceneID *uuid.UUID) (bool, error) {
	setKind, known := factoryKinds[kind]
	if !known {
		return false, nil
	}
	sc, err := s.scenario(ctx, s.DB, w.scenario)
	if err != nil {
		return false, err
	}
	// Шаблон — как его читает фабрика: поля карточки, data и теги.
	var f cardFields
	var npc npcOut
	var item itemOut
	var hero characterOut
	switch kind {
	case "npc":
		npc, err = s.npcIn(ctx, s.DB, inFactory(setKind), w.scenario, template, missing)
		f = cardFields{Name: npc.Name, Tags: npc.Tags, Data: npc.Data}
	case "item":
		item, err = s.itemIn(ctx, s.DB, inFactory(setKind), w.scenario, template, missing)
		f = cardFields{Name: item.Name, Tags: item.Tags, Data: item.Data}
	case "character":
		hero, err = s.characterIn(ctx, s.DB, inFactory(setKind), w.scenario, template, missing)
		f = cardFields{Name: hero.Name, Tags: hero.Tags, Data: hero.Data}
	}
	if errors.Is(err, missing) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	res, err := s.check(ctx, sc, map[string]string{"npc": "npc", "item": "item", "character": "character"}[kind], f)
	if err != nil {
		return false, err
	}
	if res.Result == nil {
		return false, errors.New("правила не вернули карточку")
	}
	fresh := uuid.New()
	insert := func(ctx context.Context, tx pgx.Tx) error {
		tags, err := GameTags(ctx, tx, w.scenario, res.Result.Tags)
		if err != nil {
			return err
		}
		switch kind {
		case "npc":
			if _, err := tx.Exec(ctx, `INSERT INTO npc (id, scenario_id, name, description_for_master, description_for_players,
				icon_url, img_url, data, tags, copied_from) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
				fresh, w.scenario, npc.Name, npc.DescriptionForMaster, npc.DescriptionForPlayers, npc.IconURL, npc.ImgURL,
				jsonText(res.Result.Data), jsonOrNull(tags), template); err != nil {
				return err
			}
			return FrontTags(ctx, tx, w.scenario, FrontNPC, fresh, nil, tags)
		case "item":
			if _, err := tx.Exec(ctx, `INSERT INTO game_item (id, scenario_id, name, description_for_master,
				description_for_players, icon_url, img_url, quest_html_mark, data, tags, copied_from)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
				fresh, w.scenario, item.Name, item.DescriptionForMaster, item.DescriptionForPlayers, item.IconURL,
				item.ImgURL, item.QuestHTMLMark, jsonText(res.Result.Data), jsonOrNull(tags), template); err != nil {
				return err
			}
			return FrontTags(ctx, tx, w.scenario, FrontItem, fresh, nil, tags)
		case "character":
			if _, err := tx.Exec(ctx, `INSERT INTO player_character (id, name, short_desc, story, icon_url, img_url,
				location_id, bound_user_id, data, tags, copied_from) VALUES ($1, $2, $3, $4, $5, $6, NULL, $7, $8, $9, $10)`,
				fresh, hero.Name, hero.ShortDesc, hero.Story, hero.IconURL, hero.ImgURL, hero.BoundUserID,
				jsonText(res.Result.Data), jsonOrNull(tags), template); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO character_scenario (character_id, scenario_id, origin)
				VALUES ($1, $2, 'native')`, fresh, w.scenario)
			return err
		}
		return nil
	}
	// Без сцены Python сцены не трогает; со сценой переписывает их все, даже если такой нет.
	if sceneID == nil {
		_, err := inTx(ctx, s, func(tx pgx.Tx) (bool, error) { return true, insert(ctx, tx) })
		return err == nil, err
	}
	return s.runScenes(ctx, w, func(ctx context.Context, sw *sceneWork) (bool, error) {
		if err := insert(ctx, sw.tx); err != nil {
			return false, err
		}
		target := sw.find(*sceneID)
		if target == nil {
			return true, nil
		}
		switch kind {
		case "character":
			target.CharacterIDs = append(target.CharacterIDs, fresh)
		default:
			if target.Private == nil {
				target.Private = &sceneSide{NpcIDs: []uuid.UUID{}, ItemIDs: []uuid.UUID{}, ObstacleIDs: []uuid.UUID{}}
			}
			if kind == "npc" {
				target.Private.NpcIDs = append(target.Private.NpcIDs, fresh)
			} else {
				target.Private.ItemIDs = append(target.Private.ItemIDs, fresh)
			}
		}
		return true, nil
	}, &[]string{})
}
