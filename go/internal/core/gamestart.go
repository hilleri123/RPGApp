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

// Старт игры — app/services/launched_scenario_service.py: подход к запущенному сценарию
// (start_approach) или первый запуск заготовки (launch_and_start_approach). Игра получает строку
// game_session, игроков с их персонажами и состояние в Redis (launched:{id}), которое дальше
// ведёт стол.

// gameLobby — то из лобби, что нужно старту.
type gameLobby struct {
	ID     uuid.UUID `json:"id"`
	Name   string    `json:"name"`
	Master struct {
		ID uuid.UUID `json:"id"`
	} `json:"master"`
	Players  []lobbySeat `json:"players"`
	Scenario *struct {
		ID   *uuid.UUID `json:"id"`
		Name *string    `json:"name"`
	} `json:"scenario"`
	LaunchedScenarioID *uuid.UUID `json:"launched_scenario_id"`
	PartyID            *uuid.UUID `json:"party_id"`
	SessionTags        []string   `json:"session_tags"`
	CampaignID         *uuid.UUID `json:"campaign_id"`
	TelegramTopicID    *int64     `json:"telegram_topic_id"`
	TelegramChatID     *int64     `json:"telegram_chat_id"`
	TelegramThreadID   *int64     `json:"telegram_thread_id"`
}

// lobbySeat — игрок лобби.
type lobbySeat struct {
	User struct {
		ID uuid.UUID `json:"id"`
	} `json:"user"`
	Name        string     `json:"name"`
	Color       *string    `json:"color"`
	IconURL     *string    `json:"icon_url"`
	ImgURL      *string    `json:"img_url"`
	CharacterID *uuid.UUID `json:"character_id"`
	IsReady     *bool      `json:"is_ready"`
}

// startRefusal — ValueError у Python: текст уходит мастеру как есть.
type startRefusal string

func (e startRefusal) Error() string { return string(e) }

// campaignMeta — шаг кампании, по которому идёт игра.
type campaignMeta struct {
	ID        uuid.UUID
	Step      int
	Name      string
	Total     int
	Carryover json.RawMessage // перенос с прошлого шага; nil — нечего переносить
}

type startPlan struct {
	lobby    gameLobby
	launched *uuid.UUID // подход к запущенному сценарию
	party    *uuid.UUID
	prep     uuid.UUID // иначе — первый запуск этой заготовки
	campaign *campaignMeta
	prior    *uuid.UUID
}

const movedFor = 24 * time.Hour

// startGame — игра по плану. Возвращает id новой игры.
func (s *Server) startGame(ctx context.Context, plan startPlan) (uuid.UUID, error) {
	session, err := inTx(ctx, s, func(tx pgx.Tx) (uuid.UUID, error) {
		if plan.launched != nil {
			return s.startApproach(ctx, tx, plan)
		}
		return s.launchAndStart(ctx, tx, plan)
	})
	if err != nil {
		return session, err
	}
	// lobby_became_game: комнату Переговорки сервис стола перенесёт в игру сам.
	if err := s.Redis.Set(ctx, "table:moved:"+plan.lobby.ID.String(), session.String(), movedFor).Err(); err != nil {
		s.Log.Warn("не отметить, что лобби стало игрой", "lobby", plan.lobby.ID, "err", err)
	}
	return session, nil
}

// launchedState — запущенный сценарий для подхода (get_launched_scenario).
func launchedState(ctx context.Context, tx pgx.Tx, id uuid.UUID) (name string, rule *string, starts *time.Time, err error) {
	var snapshot bool
	var status *string
	err = tx.QueryRow(ctx, `SELECT name, rule_id_str, scenario_starts_at, coalesce(is_session_snapshot, false), lifecycle_status
		FROM scenario WHERE id = $1`, id).Scan(&name, &rule, &starts, &snapshot, &status)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !snapshot) {
		return "", nil, nil, startRefusal(fmt.Sprintf("launched scenario not found: %s", id))
	}
	if err == nil && status != nil && *status == "closed" {
		return "", nil, nil, startRefusal(fmt.Sprintf("launched scenario is closed: %s", id))
	}
	return name, rule, starts, err
}

// noActiveApproach — assert_no_active_approach: одну копию две партии сразу не играют.
func (s *Server) noActiveApproach(ctx context.Context, launched uuid.UUID) error {
	active, err := s.closeLostApproaches(ctx, launched)
	if err != nil {
		return err
	}
	if active != nil {
		return startRefusal(fmt.Sprintf("launched scenario %s already has active approach %s", launched, *active))
	}
	return nil
}

func (s *Server) startApproach(ctx context.Context, tx pgx.Tx, plan startPlan) (uuid.UUID, error) {
	launched := *plan.launched
	name, rule, starts, err := launchedState(ctx, tx, launched)
	if err != nil {
		return uuid.Nil, err
	}
	if err := s.noActiveApproach(ctx, launched); err != nil {
		return uuid.Nil, err
	}
	var party uuid.UUID
	if plan.party == nil {
		if party, err = defaultParty(ctx, tx, launched); err != nil {
			return uuid.Nil, err
		}
	} else {
		var owner uuid.UUID
		err := tx.QueryRow(ctx, `SELECT launched_scenario_id FROM scenario_party WHERE id = $1`, *plan.party).Scan(&owner)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && owner != launched) {
			return uuid.Nil, startRefusal("party does not belong to launched scenario")
		}
		if err != nil {
			return uuid.Nil, err
		}
		party = *plan.party
	}
	apps, heroes, err := lobbyHeroes(ctx, tx, plan.lobby, launched)
	if err != nil {
		return uuid.Nil, err
	}
	// Персонажи заявок после прошлой игры отвязаны от копии: возвращаем.
	if err := attachApplications(ctx, tx, launched, apps); err != nil {
		return uuid.Nil, err
	}
	session, created, err := newGameSession(ctx, tx, plan, launched, name, party)
	if err != nil {
		return uuid.Nil, err
	}
	players, err := s.seatPlayers(ctx, tx, session, plan.lobby, nil, apps, heroes)
	if err != nil {
		return uuid.Nil, err
	}
	g := gameRuntime{launched: launched, session: session, rule: rule, name: gameName(plan.lobby, name), created: created,
		master: plan.lobby.Master.ID, players: players, party: party, tags: plan.lobby.SessionTags, starts: starts}
	if err := s.writeRuntime(ctx, tx, g, true); err != nil {
		return uuid.Nil, err
	}
	if c := plan.campaign; c != nil {
		if err := s.patchCampaign(ctx, launched, *c); err != nil {
			return uuid.Nil, err
		}
	}
	return session, rememberTelegram(ctx, tx, plan.lobby, session)
}

func (s *Server) launchAndStart(ctx context.Context, tx pgx.Tx, plan startPlan) (uuid.UUID, error) {
	apps, heroes, err := lobbyHeroes(ctx, tx, plan.lobby, plan.prep)
	if err != nil {
		return uuid.Nil, err
	}
	title := plan.lobby.Name
	if title == "" {
		title = "Session"
	}
	c, err := launchClone(ctx, tx, plan.prep, title, "multi_party")
	if err != nil {
		return uuid.Nil, err
	}
	launched := c.dst
	// Персонажи заявок едут в копию сами, без клона: id тот же.
	if err := attachApplications(ctx, tx, launched, apps); err != nil {
		return uuid.Nil, err
	}
	for _, a := range apps {
		if a.character != nil {
			if _, err := tx.Exec(ctx, `INSERT INTO clone_map (old, new, kind) VALUES ($1, $1, 'character')
				ON CONFLICT (old) DO NOTHING`, *a.character); err != nil {
				return uuid.Nil, err
			}
		}
	}
	if plan.campaign != nil && len(plan.campaign.Carryover) > 0 {
		if err := s.carryOver(ctx, tx, launched, plan.campaign.Carryover); err != nil {
			return uuid.Nil, err
		}
	}
	if err := s.adoptForeign(ctx, tx, launched); err != nil {
		return uuid.Nil, err
	}
	party, err := defaultParty(ctx, tx, launched)
	if err != nil {
		return uuid.Nil, err
	}
	if err := s.noActiveApproach(ctx, launched); err != nil {
		return uuid.Nil, err
	}
	var name string
	var rule *string
	var starts *time.Time
	if err := tx.QueryRow(ctx, `SELECT name, rule_id_str, scenario_starts_at FROM scenario WHERE id = $1`, launched).
		Scan(&name, &rule, &starts); err != nil {
		return uuid.Nil, err
	}
	session, created, err := newGameSession(ctx, tx, plan, launched, name, party)
	if err != nil {
		return uuid.Nil, err
	}
	remap := func(old uuid.UUID) *uuid.UUID {
		var id uuid.UUID
		if tx.QueryRow(ctx, `SELECT new FROM clone_map WHERE old = $1`, old).Scan(&id) != nil {
			return nil
		}
		return &id
	}
	players, err := s.seatPlayers(ctx, tx, session, plan.lobby, remap, apps, heroes)
	if err != nil {
		return uuid.Nil, err
	}
	g := gameRuntime{launched: launched, session: session, rule: rule, name: gameName(plan.lobby, name), created: created,
		master: plan.lobby.Master.ID, players: players, party: party, tags: plan.lobby.SessionTags, starts: starts}
	if err := s.writeRuntime(ctx, tx, g, false); err != nil {
		return uuid.Nil, err
	}
	if err := rememberTelegram(ctx, tx, plan.lobby, session); err != nil {
		return uuid.Nil, err
	}
	if c := plan.campaign; c != nil {
		if err := s.patchCampaign(ctx, launched, *c); err != nil {
			return uuid.Nil, err
		}
	}
	return session, nil
}

func gameName(lobby gameLobby, fallback string) string {
	if lobby.Name != "" {
		return lobby.Name
	}
	return fallback
}

// newGameSession — строка игры. created — её время создания, оно же уходит в состояние стола.
func newGameSession(ctx context.Context, tx pgx.Tx, plan startPlan, launched uuid.UUID, launchedName string,
	party uuid.UUID) (uuid.UUID, time.Time, error) {
	id := uuid.New()
	created := time.Now().UTC()
	tags := plan.lobby.SessionTags
	if tags == nil {
		tags = []string{}
	}
	var campaign *uuid.UUID
	var step *int
	if plan.campaign != nil {
		campaign, step = &plan.campaign.ID, &plan.campaign.Step
	}
	master := &plan.lobby.Master.ID
	if *master == uuid.Nil {
		master = nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO game_session (id, name, scenario_id, launched_scenario_id, party_id, master_id,
			created_at, is_active, status, campaign_id, campaign_step_index, prior_session_id, default_tags)
		VALUES ($1, $2, $3, $3, $4, $5, $6, true, 'active', $7, $8, $9, $10::json)`,
		id, gameName(plan.lobby, launchedName), launched, party, master, created, campaign, step, plan.prior, jsonText(tags))
	return id, created, err
}

// rememberTelegram — группа, где создали лобби: туда придут итоги (remember_telegram_chat).
func rememberTelegram(ctx context.Context, tx pgx.Tx, lobby gameLobby, session uuid.UUID) error {
	if lobby.TelegramChatID == nil || *lobby.TelegramChatID == 0 {
		return nil
	}
	thread := lobby.TelegramThreadID
	if thread != nil && *thread == 0 {
		thread = nil
	}
	_, err := tx.Exec(ctx, `UPDATE game_session SET telegram_chat_id = $2, telegram_thread_id = $3 WHERE id = $1`,
		session, *lobby.TelegramChatID, thread)
	return err
}

// lobbyApp — заявка, по которой игрок берёт персонажа.
type lobbyApp struct {
	id        uuid.UUID
	character *uuid.UUID
	user      uuid.UUID
}

// lobbyHeroes — персонажи, которых игроки лобби берут в игру (_load_lobby_character_lookups).
// id приходит от клиента: заявку берём только у её владельца, персонажа — только из этого сценария.
// apps — по id заявки и по id её персонажа; heroes — персонажи сценария.
func lobbyHeroes(ctx context.Context, tx pgx.Tx, lobby gameLobby, scenario uuid.UUID) (map[uuid.UUID]*lobbyApp, map[uuid.UUID]bool, error) {
	owner := map[uuid.UUID]uuid.UUID{}
	var ids []uuid.UUID
	for _, p := range lobby.Players {
		if p.CharacterID != nil && p.User.ID != uuid.Nil {
			if _, seen := owner[*p.CharacterID]; !seen {
				ids = append(ids, *p.CharacterID)
			}
			owner[*p.CharacterID] = p.User.ID
		}
	}
	apps, heroes := map[uuid.UUID]*lobbyApp{}, map[uuid.UUID]bool{}
	if len(ids) == 0 {
		return apps, heroes, nil
	}
	rows, err := tx.Query(ctx, `SELECT id, player_character_id, user_id FROM character_application
		WHERE id = ANY($1) OR player_character_id = ANY($1) ORDER BY ctid`, ids)
	if err != nil {
		return nil, nil, err
	}
	found, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*lobbyApp, error) {
		var a lobbyApp
		var user *uuid.UUID
		err := r.Scan(&a.id, &a.character, &user)
		if user != nil {
			a.user = *user
		}
		return &a, err
	})
	if err != nil {
		return nil, nil, err
	}
	for _, a := range found {
		who, ok := owner[a.id]
		if !ok && a.character != nil {
			who, ok = owner[*a.character]
		}
		if !ok || a.user != who {
			continue
		}
		apps[a.id] = a
		if a.character != nil {
			apps[*a.character] = a
		}
	}
	var rest []uuid.UUID
	for _, id := range ids {
		if apps[id] == nil {
			rest = append(rest, id)
		}
	}
	if len(rest) > 0 {
		rows, err := tx.Query(ctx, `SELECT character_id FROM character_scenario WHERE scenario_id = $1 AND character_id = ANY($2)`,
			scenario, rest)
		if err != nil {
			return nil, nil, err
		}
		list, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		if err != nil {
			return nil, nil, err
		}
		for _, id := range list {
			heroes[id] = true
		}
	}
	return apps, heroes, nil
}

// attachApplications — attach_application_characters_to_scenario: персонаж заявки входит в сценарий,
// закреплён за игроком, его предметы теперь предметы этого сценария.
func attachApplications(ctx context.Context, tx pgx.Tx, scenario uuid.UUID, apps map[uuid.UUID]*lobbyApp) error {
	seen := map[uuid.UUID]bool{}
	for _, key := range sortedKeys(apps) {
		a := apps[key]
		if seen[a.id] {
			continue
		}
		seen[a.id] = true
		if a.character == nil {
			character, err := syncApplicationCharacter(ctx, tx, a.id)
			if err != nil {
				return err
			}
			a.character = &character
		}
		pc := *a.character
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM player_character WHERE id = $1)`, pc).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			continue
		}
		if _, err := tx.Exec(ctx, `INSERT INTO character_scenario (character_id, scenario_id, origin) VALUES ($1, $2, 'application')
			ON CONFLICT (character_id, scenario_id) DO UPDATE SET origin = 'application'
			WHERE character_scenario.origin <> 'native'`, pc, scenario); err != nil {
			return err
		}
		if a.user != uuid.Nil {
			if _, err := tx.Exec(ctx, `UPDATE player_character SET bound_user_id = $2 WHERE id = $1`, pc, a.user); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE game_item SET scenario_id = $2,
				tags = CASE WHEN coalesce(tags::jsonb, '[]') ? 'application_bound' THEN coalesce(tags, '[]')
					ELSE (coalesce(CASE WHEN json_typeof(tags) = 'array' THEN tags::jsonb END, '[]') || '["application_bound"]')::json END
			WHERE id IN (SELECT ii.item_id FROM inventory_item ii JOIN inventory i ON i.id = ii.inventory_id WHERE i.character_id = $1
				UNION SELECT item_id FROM item_ownership WHERE character_id = $1)`, pc, scenario); err != nil {
			return err
		}
	}
	return nil
}

func sortedKeys[V any](m map[uuid.UUID]V) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].String() < out[j-1].String(); j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// seatedPlayer — игрок игры: строка player и то, что о нём знает стол.
type seatedPlayer struct {
	lobbyPlayer
	Character *lobbyCharacter `json:"character"`
}

// seatPlayers — игроки из лобби (_build_players_from_lobby). remap — новый id персонажа в копии
// при первом запуске; nil — подход, id те же.
func (s *Server) seatPlayers(ctx context.Context, tx pgx.Tx, session uuid.UUID, lobby gameLobby,
	remap func(uuid.UUID) *uuid.UUID, apps map[uuid.UUID]*lobbyApp, heroes map[uuid.UUID]bool) ([]seatedPlayer, error) {
	out := []seatedPlayer{}
	for _, p := range lobby.Players {
		var source *string
		var character *uuid.UUID
		var snapshot ordered
		var bound *uuid.UUID
		captured := time.Now().UTC().Format("2006-01-02T15:04:05.000000") + "+00:00"
		if cid := p.CharacterID; cid != nil {
			newID := cid
			if remap != nil {
				newID = remap(*cid)
			}
			if a := apps[*cid]; a != nil && a.character != nil {
				kind := "application"
				source, character, bound = &kind, a.character, a.character
				dict, err := characterDict(ctx, tx, a.id)
				if err != nil {
					return nil, err
				}
				snapshot = dict.set("id", *a.character).set("captured_at", captured)
			} else if heroes[*cid] && newID != nil {
				kind := "scenario"
				source, character, bound = &kind, newID, newID
				var name string
				var short, story, tags, data, icon, img *string
				if err := tx.QueryRow(ctx, `SELECT name, short_desc, story, tags::text, data::text, icon_url, img_url
					FROM player_character WHERE id = $1`, *cid).Scan(&name, &short, &story, &tags, &data, &icon, &img); err != nil {
					return nil, err
				}
				snapshot = ordered{}.set("id", *newID).set("name", name).set("short_desc", short).set("story", story).
					with("tags", truthyRaw(tags, "[]")).with("data", truthyRaw(data, "{}")).
					set("icon_url", icon).set("img_url", img).set("captured_at", captured)
			}
		}
		if bound != nil {
			if _, err := tx.Exec(ctx, `UPDATE player_character SET bound_user_id = $2 WHERE id = $1`, *bound, p.User.ID); err != nil {
				return nil, err
			}
		}
		color := "#ffffff"
		if p.Color != nil && *p.Color != "" {
			color = *p.Color
		}
		id := uuid.New()
		var snap any
		if snapshot != nil {
			raw, _ := json.Marshal(snapshot)
			snap = string(raw)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO player (id, game_session_id, user_id, name, color, icon_url, img_url,
				character_source_type, character_id, character_snapshot)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10::json)`,
			id, session, p.User.ID, p.Name, color, p.IconURL, p.ImgURL, source, character, snap); err != nil {
			return nil, err
		}
		u, err := s.userByID(ctx, tx, p.User.ID)
		if err != nil {
			return nil, err
		}
		no := false
		seat := seatedPlayer{lobbyPlayer: lobbyPlayer{CharacterID: character, Name: p.Name, ID: id, JoinedAt: nowStamp(),
			User: u.out(), IsReady: &no, IsActive: true, Color: &color, IconURL: httpURL(p.IconURL), ImgURL: httpURL(p.ImgURL)}}
		if snapshot != nil {
			raw, _ := json.Marshal(snapshot)
			c, err := normCharacter(raw)
			if err != nil {
				return nil, err
			}
			seat.Character = &c
		}
		out = append(out, seat)
	}
	return out, nil
}

// truthyRaw — JSON колонки как есть; пустое или NULL — как `or []` у Python.
func truthyRaw(raw *string, empty string) json.RawMessage {
	if raw == nil {
		return json.RawMessage(empty)
	}
	var v any
	if json.Unmarshal([]byte(*raw), &v) != nil || !anyTruthy(v) {
		return json.RawMessage(empty)
	}
	return json.RawMessage(*raw)
}

// gameRuntime — то, из чего собирается состояние стола.
type gameRuntime struct {
	launched, session uuid.UUID
	rule              *string
	name              string
	created           time.Time
	master            uuid.UUID
	players           []seatedPlayer
	party             uuid.UUID
	tags              []string
	starts            *time.Time
}

func launchedKey(id uuid.UUID) string { return "launched:" + id.String() }

// writeRuntime — состояние стола (SessionRuntimeState) в Redis. resume — подход к миру, который
// остался с прошлого раза: сцены, время и журнал остаются, меняются игра, партия и игроки.
func (s *Server) writeRuntime(ctx context.Context, tx pgx.Tx, g gameRuntime, resume bool) error {
	key := launchedKey(g.launched)
	m, err := s.userByID(ctx, tx, g.master)
	if err != nil {
		return err
	}
	tags := g.tags
	if tags == nil {
		tags = []string{}
	}
	created := pyTime(g.created)
	if resume {
		exists, err := s.Redis.Exists(ctx, key).Result()
		if err != nil {
			return err
		}
		if exists == 1 {
			for _, set := range []struct {
				path string
				val  any
			}{{"$.id", g.session}, {"$.approach_session_id", g.session}, {"$.party_id", g.party}, {"$.name", g.name},
				{"$.settings.session_tags", tags}, {"$.created_at", created}, {"$.master", m.out()}, {"$.players", g.players}} {
				raw, err := json.Marshal(set.val)
				if err != nil {
					return err
				}
				if err := s.Redis.Do(ctx, "JSON.SET", key, set.path, string(raw)).Err(); err != nil {
					return err
				}
			}
			return s.musicToWeb(ctx, key)
		}
	}
	rule := ""
	if g.rule != nil {
		rule = *g.rule
	}
	starts := pyTimeOrNil(g.starts)
	doc := ordered{}.set("id", g.session).set("scenario_id", g.launched).set("rule_id_str", rule).set("name", g.name).
		set("created_at", created).set("master", m.out()).set("players", g.players).
		with("data", json.RawMessage("{}")).with("logs", json.RawMessage("[]")).with("notifications", json.RawMessage("[]")).
		with("scenes", json.RawMessage("[]")).with("map_overlays", json.RawMessage("[]")).with("actions", json.RawMessage("[]")).
		with("observers", json.RawMessage("[]")).
		set("settings", ordered{}.set("show_action_to_everyone", false).set("merge_scenes_for_players", false).
			set("audio_mode", "local").set("hide_audio_name", true).set("allow_character_swap", false).
			set("edit_scenario", false).with("master_filter_tags", json.RawMessage("[]")).set("session_tags", tags)).
		with("audio_queue", json.RawMessage("[]")).
		set("audio_player", ordered{}.set("current_entry_id", nil).set("playing", false).with("volume", json.RawMessage("1.0")).
			with("position_sec", json.RawMessage("0.0")).set("position_at", nil).set("via", "web")).
		set("timeline", ordered{}.set("scenario_started_at", starts).set("current_time", starts).
			with("events", json.RawMessage("[]"))).
		with("errors", json.RawMessage("[]")).with("seen", json.RawMessage("[]")).
		with("dispatches", json.RawMessage("[]")).with("message_replies", json.RawMessage("[]")).
		set("campaign_id", nil).set("campaign_step_index", nil).set("campaign_name", nil).set("campaign_total_steps", nil).
		set("launched_scenario_id", g.launched).set("approach_session_id", g.session).set("party_id", g.party).
		set("presented_entity", nil)
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	return s.Redis.Do(ctx, "JSON.SET", key, "$", string(raw)).Err()
}

// musicToWeb — мир мог остаться с вечера, когда музыка шла в комнату: снова в браузеры (route_music).
func (s *Server) musicToWeb(ctx context.Context, key string) error {
	var via []string
	raw, err := s.Redis.Do(ctx, "JSON.GET", key, "$.audio_player.via").Text()
	if err != nil {
		return err
	}
	if json.Unmarshal([]byte(raw), &via) == nil && len(via) == 1 && via[0] == "web" {
		return nil
	}
	token := uuid.NewString()
	if err := s.lock(ctx, "lock:"+key, token); err != nil {
		return err
	}
	defer releaseIfMine.Run(context.Background(), s.Redis, []string{"lock:" + key}, token) //nolint:errcheck // истечёт сама
	return s.Redis.Do(ctx, "JSON.SET", key, "$.audio_player.via", `"web"`).Err()
}

// patchCampaign — шаг кампании в состоянии стола (_patch_runtime_campaign_meta).
func (s *Server) patchCampaign(ctx context.Context, launched uuid.UUID, c campaignMeta) error {
	key := launchedKey(launched)
	exists, err := s.Redis.Exists(ctx, key).Result()
	if err != nil || exists == 0 {
		return err
	}
	for path, v := range map[string]any{"$.campaign_id": c.ID, "$.campaign_step_index": c.Step,
		"$.campaign_name": c.Name, "$.campaign_total_steps": c.Total} {
		raw, _ := json.Marshal(v)
		if err := s.Redis.Do(ctx, "JSON.SET", key, path, string(raw)).Err(); err != nil {
			return err
		}
	}
	return nil
}
