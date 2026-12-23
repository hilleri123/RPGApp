package core

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Действия в лобби — CurrentLobbyManager на Python (app/managers/lobby_manager.py). Каждое
// отвечает, изменилось ли лобби: тогда его разошлют всем. Вызывающий держит lockLobby.

// errLobbyBroken — лобби не читается так, как его читает Python: там действие падало и сокет
// закрывался с 1011. Так же поступает и Go.
var errLobbyBroken = errors.New("лобби не читается")

func (s *Server) lobbyList(ctx context.Context, id, field string) ([]ordered, error) {
	raw, err := s.lobbyField(ctx, id, field)
	if err != nil || raw == nil {
		return nil, err
	}
	return objects(raw), nil
}

func (s *Server) setLobbyList(ctx context.Context, id, field string, items []ordered) error {
	if items == nil {
		items = []ordered{}
	}
	return s.setLobbyField(ctx, id, field, items)
}

func userOfPlayer(p ordered) string { return p.object("user").str("id") }

// ── сценарий ──────────────────────────────────────────────────────────────────

// canRun — мастер лобби берёт в игру только сценарий, который ему доступен на чтение.
func (s *Server) canRun(ctx context.Context, u User, sc Scenario) (bool, error) {
	_, err := s.RequireScenario(ctx, u, sc, PermRead, true)
	var f failure
	if errors.As(err, &f) {
		return false, nil
	}
	return err == nil, err
}

// heroesOf — персонажи сценария целиком, как PlayerCharacterOut.
func (s *Server) heroesOf(ctx context.Context, q querier, scenario uuid.UUID) ([]characterOut, error) {
	rows, err := q.Query(ctx, `SELECT character_id FROM character_scenario WHERE scenario_id = $1 ORDER BY ctid`, scenario)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return nil, err
	}
	out := []characterOut{}
	for _, id := range ids {
		c, err := s.characterIn(ctx, q, inScenarioHero, scenario, id, characterNotFound)
		if errors.Is(err, characterNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

func poolTagKeys(ctx context.Context, q querier, scenario uuid.UUID) (map[string]bool, error) {
	rows, err := q.Query(ctx, `SELECT key FROM scenario_tag WHERE scenario_id = $1 AND kind <> 'front'`, scenario)
	if err != nil {
		return nil, err
	}
	keys, err := pgx.CollectRows(rows, pgx.RowTo[string])
	out := map[string]bool{}
	for _, k := range keys {
		out[k] = true
	}
	return out, err
}

// suggestedTags — теги прошлой игры по этому сценарию или по его запущенной копии.
func suggestedTags(ctx context.Context, q querier, scenario uuid.UUID) ([]string, error) {
	var raw *string
	err := q.QueryRow(ctx, `SELECT gs.default_tags::text FROM game_session gs JOIN scenario c ON c.id = gs.scenario_id
		WHERE (c.id = $1 OR c.source_scenario_id = $1) AND gs.default_tags IS NOT NULL
		ORDER BY gs.created_at DESC LIMIT 1`, scenario).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	var last []string
	if raw != nil {
		_ = json.Unmarshal([]byte(*raw), &last)
	}
	out := []string{}
	if len(last) == 0 {
		return out, nil
	}
	pool, err := poolTagKeys(ctx, q, scenario)
	for _, key := range last {
		if pool[key] {
			out = append(out, key)
		}
	}
	return out, err
}

func (s *Server) selectScenario(ctx context.Context, id string, u User, scenarioID uuid.UUID) (bool, error) {
	sc, err := s.scenario(ctx, s.DB, scenarioID)
	if errors.Is(err, scenarioNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// Запущенная копия выбирается отдельным действием: тут только заготовка.
	if sc.IsSnapshot {
		return false, nil
	}
	if ok, err := s.canRun(ctx, u, sc); !ok || err != nil {
		return false, err
	}
	heroes, err := s.heroesOf(ctx, s.DB, scenarioID)
	if err != nil {
		return false, err
	}
	payload, err := s.scenarioByID(ctx, s.DB, scenarioID)
	if err != nil {
		return false, err
	}
	tags, err := suggestedTags(ctx, s.DB, scenarioID)
	if err != nil {
		return false, err
	}
	players, err := s.lobbyList(ctx, id, "players")
	if err != nil {
		return false, err
	}
	reset := []lobbyPlayer{}
	for _, p := range players {
		raw, _ := json.Marshal(p)
		player, err := normPlayer(raw)
		if err != nil {
			return false, errLobbyBroken
		}
		no := false
		player.CharacterID, player.ApplicationID, player.IsReady = nil, nil, &no
		reset = append(reset, player)
	}
	for _, f := range []struct {
		name  string
		value any
	}{{"scenario", payload}, {"characters", heroes}, {"campaign_id", nil},
		// Без сброса старт поднимал бы ранее выбранный запущенный сценарий, хотя в лобби уже показана эта заготовка.
		{"launched_scenario_id", nil}, {"party_id", nil}, {"session_tags", tags},
		{"imported_characters", []any{}}, {"players", reset}} {
		if err := s.setLobbyField(ctx, id, f.name, f.value); err != nil {
			return false, err
		}
	}
	return true, nil
}

// lobbyBinding — кем человек играл в этом запущенном сценарии и каким цветом.
type lobbyBinding struct {
	character   *uuid.UUID
	application *uuid.UUID
	dict        ordered
	color       string
}

func sameUUID(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// characterDict — персонаж заявки для imported_characters (character_dict_from_application).
func characterDict(ctx context.Context, q querier, application uuid.UUID) (ordered, error) {
	var appID uuid.UUID
	var pcRef *uuid.UUID
	var name string
	var shortDesc, story, icon, img, tags, data *string
	var pcID, location *uuid.UUID
	var pcName, pcShort, pcStory, pcIcon, pcImg, pcTags, pcData *string
	err := q.QueryRow(ctx, `SELECT a.id, a.player_character_id, a.name, a.short_desc, a.story, a.icon_url, a.img_url,
			a.tags::text, a.data::text, pc.id, pc.name, pc.short_desc, pc.story, pc.icon_url, pc.img_url, pc.tags::text,
			pc.data::text, pc.location_id
		FROM character_application a LEFT JOIN player_character pc ON pc.id = a.player_character_id WHERE a.id = $1`,
		application).Scan(&appID, &pcRef, &name, &shortDesc, &story, &icon, &img, &tags, &data,
		&pcID, &pcName, &pcShort, &pcStory, &pcIcon, &pcImg, &pcTags, &pcData, &location)
	if err != nil {
		return nil, err
	}
	orEmpty := func(raw *string, empty string) json.RawMessage {
		if raw == nil {
			return json.RawMessage(empty)
		}
		var v any
		if json.Unmarshal([]byte(*raw), &v) != nil || !anyTruthy(v) {
			return json.RawMessage(empty)
		}
		return json.RawMessage(*raw)
	}
	nonEmpty := func(v *string) *string {
		if v == nil || *v == "" {
			return nil
		}
		return v
	}
	if pcID != nil {
		items := []ordered{}
		containers, err := ownerContainers(ctx, q, "character_id", *pcID)
		if err != nil {
			return nil, err
		}
		for _, c := range containers {
			for _, it := range c.Items {
				items = append(items, ordered{}.set("id", it.ID).set("name", it.Name).set("qty", it.Qty).
					set("equipped", it.Equipped))
			}
		}
		return ordered{}.set("id", *pcID).set("application_id", appID).set("name", pcName).
			set("short_desc", pcShort).set("story", pcStory).set("icon_url", nonEmpty(pcIcon)).
			set("img_url", nonEmpty(pcImg)).with("tags", orEmpty(pcTags, "[]")).with("data", orEmpty(pcData, "{}")).
			set("owned_items", items).set("location_id", location), nil
	}
	id := appID
	if pcRef != nil {
		id = *pcRef
	}
	return ordered{}.set("id", id).set("application_id", appID).set("name", name).
		set("short_desc", shortDesc).set("story", story).set("icon_url", nonEmpty(icon)).
		set("img_url", nonEmpty(img)).with("tags", orEmpty(tags, "[]")).with("data", orEmpty(data, "{}")).
		with("owned_items", json.RawMessage("[]")).set("location_id", nil), nil
}

// appsOfCharacters — заявки этих персонажей: персонаж → заявка (последняя строка побеждает, как dict у Python).
func appsOfCharacters(ctx context.Context, tx pgx.Tx, characters []uuid.UUID, sync bool) (map[uuid.UUID]uuid.UUID, error) {
	out := map[uuid.UUID]uuid.UUID{}
	if len(characters) == 0 {
		return out, nil
	}
	rows, err := tx.Query(ctx, `SELECT id, player_character_id FROM character_application
		WHERE player_character_id = ANY($1) ORDER BY ctid`, characters)
	if err != nil {
		return nil, err
	}
	type pair struct{ app, character uuid.UUID }
	pairs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (pair, error) {
		var p pair
		err := row.Scan(&p.app, &p.character)
		return p, err
	})
	if err != nil {
		return nil, err
	}
	for _, p := range pairs {
		character := p.character
		if sync {
			if character, err = syncApplicationCharacter(ctx, tx, p.app); err != nil {
				return nil, err
			}
		}
		out[character] = p.app
	}
	return out, nil
}

// launchedBindings — кого кем подставить в лобби запущенного сценария
// (_bindings_for_launched_scenario): привязанные персонажи, прошлый подход, настройки игрока.
func (s *Server) launchedBindings(ctx context.Context, launched uuid.UUID) (map[string]*lobbyBinding, error) {
	return inTx(ctx, s, func(tx pgx.Tx) (map[string]*lobbyBinding, error) {
		bindings := map[string]*lobbyBinding{}
		rows, err := tx.Query(ctx, `SELECT id, bound_user_id FROM player_character
			WHERE id IN (SELECT character_id FROM character_scenario WHERE scenario_id = $1) AND bound_user_id IS NOT NULL
			ORDER BY ctid`, launched)
		if err != nil {
			return nil, err
		}
		type bound struct{ character, user uuid.UUID }
		boundRows, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (bound, error) {
			var b bound
			err := row.Scan(&b.character, &b.user)
			return b, err
		})
		if err != nil {
			return nil, err
		}
		for _, b := range boundRows {
			character := b.character
			bindings[b.user.String()] = &lobbyBinding{character: &character}
		}

		// Прошлый подход: персонажи из заявок к сценарию не привязаны.
		var last uuid.UUID
		err = tx.QueryRow(ctx, `SELECT id FROM game_session WHERE launched_scenario_id = $1
			ORDER BY created_at DESC LIMIT 1`, launched).Scan(&last)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if err == nil {
			rows, err := tx.Query(ctx, `SELECT user_id, character_id FROM player
				WHERE game_session_id = $1 AND character_id IS NOT NULL ORDER BY ctid`, last)
			if err != nil {
				return nil, err
			}
			type seat struct {
				user      *uuid.UUID
				character uuid.UUID
			}
			seats, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (seat, error) {
				var p seat
				err := row.Scan(&p.user, &p.character)
				return p, err
			})
			if err != nil {
				return nil, err
			}
			characters := make([]uuid.UUID, 0, len(seats))
			for _, p := range seats {
				characters = append(characters, p.character)
			}
			apps, err := appsOfCharacters(ctx, tx, characters, true)
			if err != nil {
				return nil, err
			}
			for _, p := range seats {
				uid := "None"
				if p.user != nil {
					uid = p.user.String()
				}
				if bindings[uid] != nil {
					continue
				}
				character := p.character
				entry := &lobbyBinding{character: &character}
				if app, ok := apps[character]; ok {
					entry.application = &app
					if entry.dict, err = characterDict(ctx, tx, app); err != nil {
						return nil, err
					}
				}
				bindings[uid] = entry
			}
		}

		rows, err = tx.Query(ctx, `SELECT user_id, character_id, color FROM launched_scenario_player
			WHERE launched_scenario_id = $1 ORDER BY ctid`, launched)
		if err != nil {
			return nil, err
		}
		type pref struct {
			user      uuid.UUID
			character *uuid.UUID
			color     *string
		}
		prefs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (pref, error) {
			var p pref
			err := row.Scan(&p.user, &p.character, &p.color)
			return p, err
		})
		if err != nil {
			return nil, err
		}
		for _, p := range prefs {
			entry := bindings[p.user.String()]
			if entry == nil {
				entry = &lobbyBinding{}
			}
			if !sameUUID(entry.character, p.character) {
				entry.character, entry.application, entry.dict = p.character, nil, nil
			}
			if p.color != nil && *p.color != "" {
				entry.color = *p.color
			}
			bindings[p.user.String()] = entry
		}

		// Привязанный к сценарию персонаж может оказаться персонажем заявки.
		var characters []uuid.UUID
		for _, b := range bindings {
			if b.character != nil {
				characters = append(characters, *b.character)
			}
		}
		apps, err := appsOfCharacters(ctx, tx, characters, false)
		if err != nil {
			return nil, err
		}
		for _, b := range bindings {
			if b.character == nil {
				continue
			}
			if app, ok := apps[*b.character]; ok {
				b.application = &app
				if b.dict, err = characterDict(ctx, tx, app); err != nil {
					return nil, err
				}
			}
		}
		return bindings, nil
	})
}

func hasID(list []ordered, id string) bool {
	for _, c := range list {
		if c.str("id") == id {
			return true
		}
	}
	return false
}

func (s *Server) applyBindings(ctx context.Context, id string, bindings map[string]*lobbyBinding) error {
	players, err := s.lobbyList(ctx, id, "players")
	if err != nil || len(players) == 0 {
		return err
	}
	imported, err := s.lobbyList(ctx, id, "imported_characters")
	if err != nil {
		return err
	}
	out := []lobbyPlayer{}
	for _, p := range players {
		raw, _ := json.Marshal(p)
		player, err := normPlayer(raw)
		if err != nil {
			return errLobbyBroken
		}
		binding := bindings[player.User.ID.String()]
		if binding != nil && binding.character != nil {
			player.CharacterID, player.ApplicationID = binding.character, binding.application
			if binding.dict != nil && !hasID(imported, binding.dict.str("id")) {
				imported = append(imported, binding.dict)
			}
		} else {
			player.CharacterID, player.ApplicationID = nil, nil
		}
		if binding != nil && binding.color != "" {
			color := binding.color
			player.Color = &color
		}
		out = append(out, player)
	}
	if err := s.setLobbyField(ctx, id, "players", out); err != nil {
		return err
	}
	return s.setLobbyList(ctx, id, "imported_characters", imported)
}

func (s *Server) selectLaunched(ctx context.Context, id string, u User, launched uuid.UUID) (bool, error) {
	sc, err := s.scenario(ctx, s.DB, launched)
	if errors.Is(err, scenarioNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !sc.IsSnapshot {
		return false, nil
	}
	var status *string
	if err := s.DB.QueryRow(ctx, `SELECT lifecycle_status FROM scenario WHERE id = $1`, launched).Scan(&status); err != nil {
		return false, err
	}
	if status != nil && *status == "closed" {
		return false, nil
	}
	if ok, err := s.canRun(ctx, u, sc); !ok || err != nil {
		return false, err
	}
	heroes, err := s.heroesOf(ctx, s.DB, launched)
	if err != nil {
		return false, err
	}
	payload, err := s.scenarioByID(ctx, s.DB, launched)
	if err != nil {
		return false, err
	}
	bindings, err := s.launchedBindings(ctx, launched)
	if err != nil {
		return false, err
	}
	tags, err := suggestedTags(ctx, s.DB, launched)
	if err != nil {
		return false, err
	}
	for _, f := range []struct {
		name  string
		value any
	}{{"scenario", payload}, {"characters", heroes}, {"launched_scenario_id", launched}, {"campaign_id", nil},
		{"party_id", nil}, {"session_tags", tags}} {
		if err := s.setLobbyField(ctx, id, f.name, f.value); err != nil {
			return false, err
		}
	}
	return true, s.applyBindings(ctx, id, bindings)
}

func (s *Server) selectTags(ctx context.Context, id string, tags []string) (bool, error) {
	scenario, err := s.lobbyField(ctx, id, "scenario")
	if err != nil {
		return false, err
	}
	text := string(scenario)
	sc := parseOrdered(&text)
	if len(sc) == 0 {
		return false, nil
	}
	scenarioID, err := uuid.Parse(sc.str("id"))
	if err != nil {
		return false, errLobbyBroken
	}
	pool, err := poolTagKeys(ctx, s.DB, scenarioID)
	if err != nil {
		return false, err
	}
	out, seen := []string{}, map[string]bool{}
	for _, key := range tags {
		if !seen[key] && pool[key] {
			out = append(out, key)
		}
		seen[key] = true
	}
	return true, s.setLobbyField(ctx, id, "session_tags", out)
}

// selectParty — партия должна принадлежать выбранному запущенному сценарию: иначе старт падал бы на чужой партии.
func (s *Server) selectParty(ctx context.Context, id string, party uuid.UUID) (bool, error) {
	launched, err := s.lobbyField(ctx, id, "launched_scenario_id")
	if err != nil {
		return false, err
	}
	var chosen string
	if launched == nil || json.Unmarshal(launched, &chosen) != nil || chosen == "" {
		return false, nil
	}
	var owner uuid.UUID
	err = s.DB.QueryRow(ctx, `SELECT launched_scenario_id FROM scenario_party WHERE id = $1`, party).Scan(&owner)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && owner.String() != chosen) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, s.setLobbyField(ctx, id, "party_id", party)
}

func (s *Server) selectCampaign(ctx context.Context, id string, u User, campaign uuid.UUID) (bool, error) {
	var master uuid.UUID
	var launched *uuid.UUID
	var step int
	var carryover *string
	err := s.DB.QueryRow(ctx, `SELECT master_id, launched_scenario_id, current_step_index, carryover_state::text
		FROM campaign WHERE id = $1`, campaign).Scan(&master, &launched, &step, &carryover)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if master != u.ID && !u.IsAdmin {
		return false, nil
	}
	rows, err := s.DB.Query(ctx, `SELECT scenario_id FROM campaign_scenario WHERE campaign_id = $1 ORDER BY order_num, ctid`,
		campaign)
	if err != nil {
		return false, err
	}
	links, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return false, err
	}
	if len(links) == 0 {
		return false, nil
	}
	var ok bool
	if launched == nil {
		at := min(step, len(links)-1)
		if at < 0 {
			at += len(links)
		}
		if at < 0 {
			return false, errLobbyBroken
		}
		ok, err = s.selectScenario(ctx, id, u, links[at])
	} else {
		ok, err = s.selectLaunched(ctx, id, u, *launched)
	}
	if !ok || err != nil {
		return false, err
	}
	if err := s.setLobbyField(ctx, id, "campaign_id", campaign); err != nil {
		return false, err
	}
	return true, s.applyCarryover(ctx, id, carryover, step)
}

// applyCarryover — на следующем шаге кампании игроки продолжают прежними персонажами и сразу готовы.
func (s *Server) applyCarryover(ctx context.Context, id string, carryover *string, step int) error {
	var state map[string]any
	if carryover == nil || json.Unmarshal([]byte(*carryover), &state) != nil || len(state) == 0 || step <= 0 {
		return nil
	}
	byUser, _ := state["characters_by_user"].(map[string]any)
	players, err := s.lobbyList(ctx, id, "players")
	if err != nil || len(players) == 0 {
		return err
	}
	changed := false
	for i, p := range players {
		ch, _ := byUser[userOfPlayer(p)].(map[string]any)
		if len(ch) == 0 || !anyTruthy(ch["id"]) {
			continue
		}
		players[i] = p.set("character_id", anyStr(ch["id"])).set("is_ready", true)
		changed = true
	}
	if !changed {
		return nil
	}
	return s.setLobbyList(ctx, id, "players", players)
}

// ── игроки ────────────────────────────────────────────────────────────────────

// clearCharacter — сбросить персонажа у игрока по id игрока или по человеку.
func (s *Server) clearCharacter(ctx context.Context, id string, player, user *uuid.UUID) (bool, error) {
	if player == nil && user == nil {
		return false, nil
	}
	players, err := s.lobbyList(ctx, id, "players")
	if err != nil || len(players) == 0 {
		return false, err
	}
	for i, p := range players {
		if (player != nil && p.str("id") == player.String()) || (user != nil && userOfPlayer(p) == user.String()) {
			players[i] = p.without("character_id").without("application_id").without("character").set("is_ready", false)
			return true, s.setLobbyList(ctx, id, "players", players)
		}
	}
	return false, nil
}

// assignCharacter — один персонаж — один игрок: второй выбор того же персонажа отклоняется.
func (s *Server) assignCharacter(ctx context.Context, id string, user uuid.UUID, character uuid.UUID, application *uuid.UUID) (bool, error) {
	players, err := s.lobbyList(ctx, id, "players")
	if err != nil || len(players) == 0 {
		return false, err
	}
	for _, p := range players {
		if userOfPlayer(p) != user.String() && p.str("character_id") == character.String() {
			return false, nil
		}
	}
	for i, p := range players {
		if userOfPlayer(p) != user.String() {
			continue
		}
		p = p.set("character_id", character)
		if application != nil {
			p = p.set("application_id", application)
		} else {
			p = p.without("application_id")
		}
		players[i] = p.without("character")
		return true, s.setLobbyList(ctx, id, "players", players)
	}
	return false, nil
}

// removeUser — человек больше не ждёт в лобби. Отвечает, был ли он там.
func (s *Server) removeUser(ctx context.Context, id string, user uuid.UUID) (bool, error) {
	users, err := s.lobbyList(ctx, id, "users")
	if err != nil {
		return false, err
	}
	rest := []ordered{}
	for _, u := range users {
		if u.str("id") != user.String() {
			rest = append(rest, u)
		}
	}
	if len(rest) == len(users) {
		return false, nil
	}
	return true, s.setLobbyList(ctx, id, "users", rest)
}

type playerCreate struct {
	session   *uuid.UUID
	character *uuid.UUID
	name      string
}

func (s *Server) becomePlayer(ctx context.Context, id string, u User, create playerCreate) (bool, error) {
	if ok, err := s.removeUser(ctx, id, u.ID); !ok || err != nil {
		return false, err
	}
	player := uuid.New()
	if _, err := s.DB.Exec(ctx, `INSERT INTO player (id, name, user_id, game_session_id, character_id) VALUES ($1, $2, $3, $4, $5)`,
		player, create.name, u.ID, create.session, create.character); err != nil {
		return false, err
	}
	fresh, err := s.userByID(ctx, s.DB, u.ID)
	if err != nil {
		return false, err
	}
	no := false
	out := lobbyPlayer{GameSessionID: create.session, CharacterID: create.character, Name: create.name, ID: player,
		JoinedAt: nowStamp(), User: fresh.out(), IsReady: &no, IsActive: true}

	// Человек уже играл в этом запущенном сценарии: подставляем его персонажа и цвет.
	launched, err := s.lobbyField(ctx, id, "launched_scenario_id")
	if err != nil {
		return false, err
	}
	var chosen string
	if launched != nil && json.Unmarshal(launched, &chosen) == nil {
		if launchedID, err := uuid.Parse(chosen); err == nil {
			bindings, err := s.launchedBindings(ctx, launchedID)
			if err != nil {
				return false, err
			}
			if b := bindings[u.ID.String()]; b != nil {
				if b.color != "" {
					color := b.color
					out.Color = &color
				}
				if b.character != nil {
					out.CharacterID, out.ApplicationID = b.character, b.application
					if b.dict != nil {
						imported, err := s.lobbyList(ctx, id, "imported_characters")
						if err != nil {
							return false, err
						}
						if !hasID(imported, b.dict.str("id")) {
							if err := s.setLobbyList(ctx, id, "imported_characters", append(imported, b.dict)); err != nil {
								return false, err
							}
						}
					}
				}
			}
		}
	}
	players, err := s.lobbyField(ctx, id, "players")
	if err != nil {
		return false, err
	}
	if players == nil {
		return false, errLobbyBroken
	}
	var list []json.RawMessage
	if json.Unmarshal(players, &list) != nil {
		return false, errLobbyBroken
	}
	raw, _ := json.Marshal(out)
	return true, s.setLobbyField(ctx, id, "players", append(list, raw))
}

func (s *Server) selectHero(ctx context.Context, id string, u User, character uuid.UUID) (bool, error) {
	// Только персонаж выбранного сценария. Персонажи из заявок идут отдельным действием.
	characters, err := s.lobbyList(ctx, id, "characters")
	if err != nil {
		return false, err
	}
	if !hasID(characters, character.String()) {
		return false, nil
	}
	return s.assignCharacter(ctx, id, u.ID, character, nil)
}

func (s *Server) selectApplicationHero(ctx context.Context, id string, u User, application uuid.UUID) (bool, error) {
	type found struct {
		character uuid.UUID
		rule      *string
		dict      ordered
	}
	app, err := inTx(ctx, s, func(tx pgx.Tx) (*found, error) {
		var rule *string
		err := tx.QueryRow(ctx, `SELECT rule_id_str FROM character_application WHERE id = $1 AND user_id = $2
			AND status = 'approved'`, application, u.ID).Scan(&rule)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		character, err := syncApplicationCharacter(ctx, tx, application)
		if err != nil {
			return nil, err
		}
		dict, err := characterDict(ctx, tx, application)
		return &found{character: character, rule: rule, dict: dict}, err
	})
	if err != nil || app == nil {
		return false, err
	}
	scenario, err := s.lobbyField(ctx, id, "scenario")
	if err != nil {
		return false, err
	}
	// Система лобби и заявки должны совпадать.
	text := string(scenario)
	if sc := parseOrdered(&text); len(sc) > 0 {
		if rule := sc.str("rule_id_str"); rule != "" && (app.rule == nil || *app.rule != rule) {
			return false, nil
		}
	}
	imported, err := s.lobbyList(ctx, id, "imported_characters")
	if err != nil {
		return false, err
	}
	if !hasID(imported, app.character.String()) {
		if err := s.setLobbyList(ctx, id, "imported_characters", append(imported, app.dict)); err != nil {
			return false, err
		}
	}
	return s.assignCharacter(ctx, id, u.ID, app.character, &application)
}

// setOwn — поле своей строки игрока (is_ready, color).
func (s *Server) setOwn(ctx context.Context, id string, user uuid.UUID, field string, value any) (bool, error) {
	players, err := s.lobbyList(ctx, id, "players")
	if err != nil {
		return false, err
	}
	for i, p := range players {
		if userOfPlayer(p) == user.String() {
			players[i] = p.set(field, value)
			return true, s.setLobbyList(ctx, id, "players", players)
		}
	}
	return false, nil
}

// ── приглашения и кик ─────────────────────────────────────────────────────────

func (s *Server) setLobbyOpen(ctx context.Context, id string, open bool) (bool, error) {
	exists, err := s.lobbyExists(ctx, id)
	if !exists || err != nil {
		return false, err
	}
	return true, s.setLobbyField(ctx, id, "is_open", open)
}

func (s *Server) dropID(ctx context.Context, id, field string, user string) error {
	raw, err := s.lobbyField(ctx, id, field)
	if err != nil {
		return err
	}
	var list []json.RawMessage
	_ = json.Unmarshal(raw, &list)
	rest := []json.RawMessage{}
	for _, item := range list {
		var v any
		_ = json.Unmarshal(item, &v)
		if anyStr(v) != user {
			rest = append(rest, item)
		}
	}
	if len(rest) == len(list) {
		return nil
	}
	return s.setLobbyField(ctx, id, field, rest)
}

// invite — true, если приглашение новое. Приглашение снимает бан: мастер передумал.
func (s *Server) invite(ctx context.Context, id string, target User) (bool, error) {
	invited, err := s.lobbyList(ctx, id, "invited_users")
	if err != nil {
		return false, err
	}
	if hasID(invited, target.ID.String()) {
		return false, nil
	}
	text := string(userDump(target))
	if err := s.setLobbyList(ctx, id, "invited_users", append(invited, parseOrdered(&text))); err != nil {
		return false, err
	}
	return true, s.dropID(ctx, id, "banned_user_ids", target.ID.String())
}

// lobbyRefusal — ответ мастеру, почему действие не вышло.
type lobbyRefusal struct{ code, message string }

func (e lobbyRefusal) Error() string { return e.message }

func lobbyErrorJSON(code, message string) json.RawMessage {
	raw, _ := json.Marshal(ordered{}.set("msg_type", "lobby_error").set("code", code).set("message", message))
	return raw
}

func (s *Server) inviteUser(ctx context.Context, id string, master User, target uuid.UUID) (bool, error) {
	refuse := func(message string) (bool, error) { return false, lobbyRefusal{"invite_failed", message} }
	if target == master.ID {
		return refuse("Мастер уже в лобби")
	}
	u, err := scanUser(s.DB.QueryRow(ctx, `SELECT `+userColumns+` FROM "user" WHERE id = $1`, target))
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !u.IsActive) {
		return refuse("Пользователь не найден")
	}
	if err != nil {
		return false, err
	}
	doc, err := s.lobbyDoc(ctx, id)
	if err != nil {
		return false, err
	}
	if _, _, player := lobbyRole(doc, u.ID); player {
		return refuse("Игрок уже в лобби")
	}
	if ok, err := s.invite(ctx, id, u); !ok || err != nil {
		return false, err
	}
	name := doc.str("name")
	s.tellBot([]uuid.UUID{u.ID}, func(telegram int64) any {
		return map[string]any{"event": "lobby_invited", "telegram_id": telegram, "lobby_id": doc.str("id"),
			"lobby_name": name, "master_name": master.FullName, "next_path": "/lobby/" + doc.str("id")}
	})
	return true, nil
}

// kickPlayer — кик мастера держится: выгнанный не возвращается реконнектом.
func (s *Server) kickPlayer(ctx context.Context, id string, player uuid.UUID) (bool, error) {
	players, err := s.lobbyList(ctx, id, "players")
	if err != nil {
		return false, err
	}
	var user string
	rest := []ordered{}
	for _, p := range players {
		if p.str("id") == player.String() {
			if user == "" {
				user = userOfPlayer(p)
			}
			continue
		}
		rest = append(rest, p)
	}
	if len(rest) == len(players) {
		return false, nil
	}
	if err := s.setLobbyList(ctx, id, "players", rest); err != nil {
		return false, err
	}
	if user == "" {
		return true, nil
	}
	raw, err := s.lobbyField(ctx, id, "banned_user_ids")
	if err != nil {
		return false, err
	}
	var banned []json.RawMessage
	_ = json.Unmarshal(raw, &banned)
	for _, b := range banned {
		var v any
		_ = json.Unmarshal(b, &v)
		if anyStr(v) == user {
			return true, nil
		}
	}
	mark, _ := json.Marshal(user)
	return true, s.setLobbyField(ctx, id, "banned_user_ids", append(banned, mark))
}

// uninviteUser снимает приглашение; если человек уже игрок — выгоняет как кик.
func (s *Server) uninviteUser(ctx context.Context, id string, user uuid.UUID) (bool, error) {
	changed := false
	for _, field := range []string{"invited_users", "users"} {
		list, err := s.lobbyList(ctx, id, field)
		if err != nil {
			return false, err
		}
		rest := []ordered{}
		for _, u := range list {
			if u.str("id") != user.String() {
				rest = append(rest, u)
			}
		}
		if len(rest) != len(list) {
			if err := s.setLobbyList(ctx, id, field, rest); err != nil {
				return false, err
			}
			changed = true
		}
	}
	players, err := s.lobbyList(ctx, id, "players")
	if err != nil {
		return false, err
	}
	for _, p := range players {
		if userOfPlayer(p) == user.String() {
			player, err := uuid.Parse(p.str("id"))
			if err != nil {
				return false, errLobbyBroken
			}
			kicked, err := s.kickPlayer(ctx, id, player)
			if err != nil {
				return false, err
			}
			changed = changed || kicked
			break
		}
	}
	return changed, nil
}

// addUser — вошедший ждёт в лобби (add_to_lobby).
func (s *Server) addUser(ctx context.Context, id string, u User) error {
	return s.Redis.Do(ctx, "JSON.ARRAPPEND", lobbyKey(id), ".users", string(userDump(u))).Err()
}

// ── старт ─────────────────────────────────────────────────────────────────────

// startLobby — игру собирает ядро на Python. Отвечает, что разослать всем, или ошибку мастеру.
func (s *Server) startLobby(ctx context.Context, id string, u User) (message, refusal json.RawMessage, err error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var out struct {
		Message json.RawMessage `json:"message"`
		Error   json.RawMessage `json:"error"`
	}
	if err := s.callPython(ctx, u, "/lobby/"+pathEscape(id)+"/start", &out); err != nil {
		return nil, nil, err
	}
	return out.Message, out.Error, nil
}
