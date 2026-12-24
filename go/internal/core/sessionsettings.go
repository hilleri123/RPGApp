package core

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/jackc/pgx/v5"
)

// Настройки стола (settings_manager.set_settings, reset_settings): мастер меняет их целиком,
// они ложатся в документ Redis, а теги игры ещё и в game_session.default_tags.

// tableSettings — scheme.Settings в порядке полей модели.
type tableSettings struct {
	ShowActionToEveryone  bool     `json:"show_action_to_everyone"`
	MergeScenesForPlayers bool     `json:"merge_scenes_for_players"`
	AudioMode             string   `json:"audio_mode"`
	HideAudioName         bool     `json:"hide_audio_name"`
	AllowCharacterSwap    bool     `json:"allow_character_swap"`
	EditScenario          bool     `json:"edit_scenario"`
	MasterFilterTags      []string `json:"master_filter_tags"`
	SessionTags           []string `json:"session_tags"`
}

func defaultSettings() tableSettings {
	return tableSettings{AudioMode: "local", HideAudioName: true, MasterFilterTags: []string{}, SessionTags: []string{}}
}

// readSettings — Settings из сообщения: флаги нестрого, как bool у pydantic, строки и списки
// строк — строго; что pydantic разбирал бы нестрого, решает Python. tags — прислан ли session_tags.
func readSettings(raw json.RawMessage) (out tableSettings, tags bool, ok bool) {
	out = defaultSettings()
	var fields map[string]json.RawMessage
	if raw == nil || json.Unmarshal(raw, &fields) != nil || fields == nil {
		return out, false, false
	}
	flags := map[string]*bool{
		"show_action_to_everyone": &out.ShowActionToEveryone, "merge_scenes_for_players": &out.MergeScenesForPlayers,
		"hide_audio_name": &out.HideAudioName, "allow_character_swap": &out.AllowCharacterSwap, "edit_scenario": &out.EditScenario,
	}
	for key, target := range flags {
		if v, has := fields[key]; has {
			flag, bad := laxBool(v) // "yes" и 1 pydantic тоже примет и запишет true
			if bad != "" {
				return out, false, false
			}
			*target = flag
		}
	}
	if v, has := fields["audio_mode"]; has {
		if json.Unmarshal(v, &out.AudioMode) != nil || out.AudioMode != "local" && out.AudioMode != "observer" {
			return out, false, false
		}
	}
	for key, target := range map[string]*[]string{"master_filter_tags": &out.MasterFilterTags, "session_tags": &out.SessionTags} {
		if v, has := fields[key]; has {
			var list []string
			if isNull(v) || json.Unmarshal(v, &list) != nil {
				return out, false, false
			}
			if list == nil {
				list = []string{}
			}
			*target = list
		}
	}
	_, tags = fields["session_tags"]
	return out, tags, true
}

func parseSettingsAction(b *Body) (wsAction, bool) {
	role, kind, ok := actionBase(b)
	if !ok || role != "master" {
		return wsAction{}, false
	}
	var settings tableSettings
	var tags bool
	switch kind {
	case "set_settings":
		if settings, tags, ok = readSettings(b.Raw("settings")); !ok {
			return wsAction{}, false
		}
	case "set_default_settings":
		settings = defaultSettings()
	default:
		return wsAction{}, false
	}
	if b.Err() != nil {
		return wsAction{}, false
	}
	return wsAction{role: "master", kind: kind, fields: []string{"settings", "scenes", "actions"},
		run: func(ctx context.Context, s *Server, w *liveWorld, _ User) (bool, error) {
			next := settings
			if tags {
				saved, err := inTx(ctx, s, func(tx pgx.Tx) ([]string, error) { return saveSessionTags(ctx, tx, w, next.SessionTags) })
				if err != nil {
					return false, err
				}
				next.SessionTags = saved
			} else {
				// Вкладка со старым клиентом тегов не присылает: это не просьба их снять.
				next.SessionTags = append([]string{}, w.sessionTags...)
			}
			body, err := json.Marshal(next)
			if err != nil {
				return false, err
			}
			return true, s.Redis.Do(ctx, "JSON.SET", sessionKey(w.session, w.launched), ".settings", string(body)).Err()
		}}, true
}

// saveSessionTags — _save_session_tags: теги без повторов и только из пула сценария; изменились — в игру.
func saveSessionTags(ctx context.Context, tx pgx.Tx, w *liveWorld, wanted []string) ([]string, error) {
	pool, err := poolTagKeys(ctx, tx, w.scenario)
	if err != nil {
		return nil, err
	}
	tags := []string{}
	for _, t := range wanted {
		if pool[t] && !slices.Contains(tags, t) {
			tags = append(tags, t)
		}
	}
	var raw *string
	err = tx.QueryRow(ctx, `SELECT default_tags::text FROM game_session WHERE id = $1`, w.session).Scan(&raw)
	if err != nil {
		if err == pgx.ErrNoRows {
			return tags, nil
		}
		return nil, err
	}
	before := []string{}
	if raw != nil && truthyJSON(*raw) {
		_ = json.Unmarshal([]byte(*raw), &before)
	}
	if !slices.Equal(before, tags) {
		text, _ := json.Marshal(tags)
		if _, err := tx.Exec(ctx, `UPDATE game_session SET default_tags = $2::text::json WHERE id = $1`, w.session, string(text)); err != nil {
			return nil, err
		}
	}
	return tags, nil
}
