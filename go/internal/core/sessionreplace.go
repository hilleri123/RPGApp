package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Замена персонажа игроком (player_replace_character, character_manager.replace_character): игрок
// берёт персонажа сценария или своей одобренной заявки. Прежний персонаж уходит из сцен и
// возвращается игроку заявкой, а если стол не разрешает обмен — и из сценария.

func parseReplaceAction(b *Body) (wsAction, bool) {
	role, kind, ok := actionBase(b)
	if !ok || role != "player" || kind != "player_replace_character" {
		return wsAction{}, false
	}
	character, okC := reqUUID(b, "character_id")
	app := b.UUID("application_id")
	if !okC || b.Err() != nil {
		return wsAction{}, false
	}
	extra := &[]string{}
	return wsAction{role: "player", kind: kind, fields: []string{}, scenes: true, extra: extra, ready: playersReady,
		run: func(ctx context.Context, s *Server, w *liveWorld, u User) (bool, error) {
			return s.replaceCharacter(ctx, w, u.ID, character, app, extra)
		}}, true
}

func (s *Server) replaceCharacter(ctx context.Context, w *liveWorld, user, character uuid.UUID, app *uuid.UUID, extra *[]string) (bool, error) {
	players, err := s.docPlayers(ctx, w)
	if err != nil {
		return false, err
	}
	at := -1
	for i, p := range players {
		if p.user != nil && *p.user == user {
			at = i
			break
		}
	}
	if at < 0 {
		return false, nil
	}
	old := players[at].character
	if old != nil && *old == character {
		return true, nil // тот же персонаж: Python отвечает «да» и ничего не рассылает
	}
	for i, p := range players {
		if i != at && p.character != nil && *p.character == character {
			return false, nil // персонаж уже у другого игрока
		}
	}
	attach := !w.has("player_character", character)
	if attach {
		// Персонажа нет в сценарии: взять его можно только по своей одобренной заявке. Python здесь
		// привязывал к сценарию любого персонажа по id, даже чужого, — Go так не делает.
		if app == nil {
			return false, nil
		}
		var owner uuid.UUID
		var status, system string
		var pc *uuid.UUID
		err := s.DB.QueryRow(ctx, `SELECT user_id, status::text, player_character_id, rule_id_str FROM character_application WHERE id = $1`,
			*app).Scan(&owner, &status, &pc, &system)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		// Персонаж других правил за этим столом не заиграет: в списке замены таких нет, отказываем и по прямому сообщению.
		if owner != user || status != "approved" || pc == nil || *pc != character || w.rule != "" && system != w.rule {
			return false, nil
		}
	}
	source := "scenario"
	if app != nil {
		source = "application"
	}
	var settings struct {
		AllowSwap bool `json:"allow_character_swap"`
	}
	if text, err := s.Redis.Do(ctx, "JSON.GET", sessionKey(w.session, w.launched), ".settings").Text(); err == nil {
		_ = json.Unmarshal([]byte(text), &settings)
	}
	rule := ""
	// inner.rule_id_str: get_inner кладёт поля сценария поверх документа.
	if err := s.DB.QueryRow(ctx, `SELECT coalesce(rule_id_str, '') FROM scenario WHERE id = $1`, w.scenario).Scan(&rule); err != nil {
		return false, err
	}

	var snapText []byte
	ok, err := inTx(ctx, s, func(tx pgx.Tx) (bool, error) {
		if attach {
			apps := map[uuid.UUID]*lobbyApp{*app: {id: *app, character: &character, user: user}}
			if err := attachApplications(ctx, tx, w.scenario, apps); err != nil {
				return false, err
			}
		}
		c, err := s.characterIn(ctx, tx, inScenarioHero, w.scenario, character, missing)
		if errors.Is(err, missing) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		body, err := json.Marshal(innerCharacterOf(c))
		if err != nil {
			return false, err
		}
		text := string(body)
		snapshot := parseOrdered(&text)
		if snapshot == nil {
			return false, fmt.Errorf("снимок персонажа не объект")
		}
		captured, _ := json.Marshal(pyIso(time.Now(), true))
		if snapText, err = json.Marshal(snapshot.with("captured_at", json.RawMessage(captured))); err != nil {
			return false, err
		}
		if old != nil {
			if err := returnToPool(ctx, tx, w, user, *old, rule, settings.AllowSwap); err != nil {
				return false, err
			}
		}
		_, err = tx.Exec(ctx, `UPDATE player SET character_id = $3, character_source_type = $4, character_snapshot = $5::text::json
			WHERE id = (SELECT id FROM player WHERE game_session_id = $1 AND user_id = $2 ORDER BY ctid LIMIT 1)`,
			w.session, user, character, source, string(snapText))
		return err == nil, err
	})
	if err != nil || !ok {
		return false, err
	}
	if old != nil {
		// _remove_character_from_scenes: сцены пишутся, только если персонаж где-то стоял.
		if _, err := s.runScenes(ctx, w, func(ctx context.Context, sw *sceneWork) (bool, error) {
			changed := false
			for _, sc := range sw.scenes {
				if sc.removeCharacter(*old) {
					changed = true
				}
			}
			return changed, nil
		}, extra); err != nil {
			return false, err
		}
	}
	// _update_runtime_player пересобирает игрока моделью PlayerWithCharacter: снимок становится
	// PlayerCharacter (без captured_at), а character_snapshot и character_source_type модель
	// отбрасывает — в документе их нет. Остальные игроки уже в виде модели (ready).
	hero, err := mPlayerCharacter.conv(snapText)
	if err != nil {
		return false, fmt.Errorf("снимок персонажа не по модели: %w", err)
	}
	if err := s.canonPlayers(ctx, w); err != nil {
		return false, err
	}
	key, path := sessionKey(w.session, w.launched), fmt.Sprintf(".players[%d]", at)
	id, _ := json.Marshal(character.String())
	for _, f := range []struct{ field, value string }{{"character_id", string(id)}, {"character", string(hero)}} {
		if err := s.Redis.Do(ctx, "JSON.SET", key, path+"."+f.field, f.value).Err(); err != nil {
			return false, err
		}
	}
	*extra = append(*extra, "characters", "scenes", "players", "self_player")
	_, err = inTx(ctx, s, func(tx pgx.Tx) (bool, error) {
		for _, c := range []*uuid.UUID{&character, old} {
			if c == nil {
				continue
			}
			if _, err := tx.Exec(ctx, `INSERT INTO object_change (object_type, object_id, version, op, session_id, changed_at)
				VALUES ('player_character', $1, 0, 'updated', $2, now())`, *c, w.session); err != nil {
				return false, err
			}
		}
		return true, nil
	})
	return true, err
}

// returnToPool — _return_character_to_application_pool: прежний персонаж становится одобренной
// заявкой игрока, если такой ещё нет. Без разрешения на обмен он уходит и из сценария.
func returnToPool(ctx context.Context, tx pgx.Tx, w *liveWorld, user, old uuid.UUID, rule string, allowSwap bool) error {
	var name string
	var shortDesc, story, tags, data, icon, img *string
	err := tx.QueryRow(ctx, `SELECT name, short_desc, story, tags::text, data::text, icon_url, img_url FROM player_character
		WHERE id = $1`, old).Scan(&name, &shortDesc, &story, &tags, &data, &icon, &img)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var has bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM character_application WHERE player_character_id = $1 AND user_id = $2)`,
		old, user).Scan(&has); err != nil {
		return err
	}
	if !has {
		// tags or [], data or {}: пустое и отсутствующее Python пишет одинаково.
		appTags, appData := "[]", "{}"
		if tags != nil && *tags != "null" && *tags != "[]" {
			appTags = *tags
		}
		if data != nil && *data != "null" && *data != "{}" {
			appData = *data
		}
		if _, err := tx.Exec(ctx, `INSERT INTO character_application (id, user_id, rule_id_str, name, short_desc, story, tags, data,
				icon_url, img_url, status, submitted_at, source_kind, source_session_id, is_result_snapshot, player_character_id,
				created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7::json, $8::json, $9, $10, 'approved', now(), 'session_swap', $11, false, $12, now(), now())`,
			uuid.New(), user, rule, name, shortDesc, story, appTags, appData, icon, img, w.session, old); err != nil {
			return err
		}
	}
	if allowSwap {
		return nil
	}
	if _, err := tx.Exec(ctx, `DELETE FROM character_scenario WHERE character_id = $1 AND scenario_id = $2`, old, w.scenario); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE player_character SET location_id = NULL WHERE id = $1`, old)
	return err
}
