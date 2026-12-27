package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
)

// Запущенные сценарии — app/routes/launched_scenarios.py: список, карточка, партии, игроки,
// закрытие. Первый запуск заготовки — launch.go.

var forbidden = failure{status: http.StatusForbidden, detail: "forbidden"}

func (s *Server) launchedRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /launched-scenarios", s.listLaunched)
	mux.HandleFunc("GET /launched-scenarios/{launched_scenario_id}", s.getLaunched)
	mux.HandleFunc("GET /launched-scenarios/{launched_scenario_id}/parties", s.listParties)
	mux.HandleFunc("POST /launched-scenarios/{launched_scenario_id}/parties", s.createParty)
	mux.HandleFunc("GET /launched-scenarios/{launched_scenario_id}/players", s.launchedPlayers)
	mux.HandleFunc("PUT /launched-scenarios/{launched_scenario_id}/players/{user_id}", s.assignLaunchedPlayer)
	mux.HandleFunc("POST /launched-scenarios/{launched_scenario_id}/close", s.closeLaunched)
}

type launchedOut struct {
	ID                      uuid.UUID  `json:"id"`
	Name                    string     `json:"name"`
	SourceScenarioID        *uuid.UUID `json:"source_scenario_id"`
	LifecycleStatus         *string    `json:"lifecycle_status"`
	LaunchMode              *string    `json:"launch_mode"`
	Created                 *pyTime    `json:"created"`
	ActiveApproachSessionID *uuid.UUID `json:"active_approach_session_id"`
	IconURL                 *string    `json:"icon_url"`
	Color                   *string    `json:"color"`
	userID                  *uuid.UUID
	snapshot                bool
}

const launchedCols = `id, name, source_scenario_id, lifecycle_status, launch_mode, created, user_id, coalesce(is_session_snapshot, false),
	icon_url, color`

func scanLaunched(row pgx.Row) (launchedOut, error) {
	var l launchedOut
	var created *time.Time
	err := row.Scan(&l.ID, &l.Name, &l.SourceScenarioID, &l.LifecycleStatus, &l.LaunchMode, &created, &l.userID, &l.snapshot,
		&l.IconURL, &l.Color)
	l.Created = pyTimeOrNil(created)
	l.IconURL = httpURL(l.IconURL)
	return l, err
}

// activeApproach — идущий подход запущенного сценария. Только читает: игра, которой Redis не держит,
// идущей не считается, но остаётся открытой в базе. Python закрывал её прямо здесь, и после потери
// Redis хватало открыть список, чтобы игра закончилась насовсем.
func (s *Server) activeApproach(ctx context.Context, launched uuid.UUID) (*uuid.UUID, error) {
	live, _, err := s.approaches(ctx, launched)
	return live, err
}

// closeLostApproaches — то же, но брошенные подходы (мира в Redis нет) закрываются. Зовётся, когда
// копию занимают новой игрой или закрывают сами.
func (s *Server) closeLostApproaches(ctx context.Context, launched uuid.UUID) (*uuid.UUID, error) {
	live, lost, err := s.approaches(ctx, launched)
	if err != nil {
		return nil, err
	}
	for _, id := range lost {
		if _, err := s.DB.Exec(ctx, closeApproachSQL, id); err != nil {
			return nil, err
		}
		s.Log.Info("закрыт брошенный подход", "session", id, "launched", launched)
	}
	return live, nil
}

// closeApproachSQL — игра закончилась без итогов.
const closeApproachSQL = `UPDATE game_session SET is_active = false,
	status = CASE WHEN status = 'active' THEN 'finished_forced'::gamesessionstatus ELSE status END,
	finished_at = coalesce(finished_at, now()) WHERE id = $1 AND is_active`

func (s *Server) approaches(ctx context.Context, launched uuid.UUID) (*uuid.UUID, []uuid.UUID, error) {
	var current *uuid.UUID
	raw, err := s.Redis.Do(ctx, "JSON.GET", "launched:"+launched.String(), "$.approach_session_id").Text()
	if err != nil && !errors.Is(err, redis.Nil) {
		return nil, nil, err
	}
	var found []*string
	if raw != "" && json.Unmarshal([]byte(raw), &found) == nil && len(found) > 0 && found[0] != nil {
		if id, err := uuid.Parse(*found[0]); err == nil {
			current = &id
		}
	}
	rows, err := s.DB.Query(ctx, `SELECT id FROM game_session WHERE launched_scenario_id = $1 AND is_active = true`, launched)
	if err != nil {
		return nil, nil, err
	}
	active, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return nil, nil, err
	}
	var live *uuid.UUID
	var lost []uuid.UUID
	for _, id := range active {
		if current != nil && id == *current {
			live = current
		} else {
			lost = append(lost, id)
		}
	}
	return live, lost, nil
}

func (s *Server) listLaunched(w http.ResponseWriter, r *http.Request) {
	u, err := s.Who(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	where, args := `is_session_snapshot = true AND lifecycle_status = 'running' AND test_owner_id IS NULL`, []any{}
	if !u.IsAdmin {
		// Мастер подхода часто не владелец копии: после финиша ему иначе нечего открыть.
		where += ` AND (user_id = $1 OR id IN (SELECT launched_scenario_id FROM game_session
			WHERE master_id = $1 AND launched_scenario_id IS NOT NULL))`
		args = append(args, u.ID)
	}
	rows, err := s.DB.Query(ctx, `SELECT `+launchedCols+` FROM scenario WHERE `+where+` ORDER BY created DESC`, args...)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (launchedOut, error) { return scanLaunched(r) })
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	for i := range list {
		if list[i].ActiveApproachSessionID, err = s.activeApproach(ctx, list[i].ID); err != nil {
			s.answer(w, r, nil, err)
			return
		}
	}
	s.answer(w, r, orEmpty(list), nil)
}

// launchedFromPath — запущенный сценарий из пути. Нет такого или он закрыт — Python отвечает 500
// (ValueError без обработчика); ok=false — так же отвечает и Go.
func (s *Server) launchedFromPath(w http.ResponseWriter, r *http.Request) (User, launchedOut, bool, error) {
	u, err := s.Who(w, r)
	if err != nil {
		return u, launchedOut{}, true, err
	}
	id, err := PathID(r, "launched_scenario_id")
	if err != nil {
		return u, launchedOut{}, true, err
	}
	l, err := scanLaunched(s.DB.QueryRow(r.Context(), `SELECT `+launchedCols+` FROM scenario WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (!l.snapshot || (l.LifecycleStatus != nil && *l.LifecycleStatus == "closed"))) {
		return u, l, false, nil
	}
	return u, l, true, err
}

// ownLaunched — запущенный сценарий своего владельца; handled=false — ответ уже ушёл.
func (s *Server) ownLaunched(w http.ResponseWriter, r *http.Request) (launchedOut, bool, error) {
	u, l, ok, err := s.launchedFromPath(w, r)
	if !ok {
		pythonCrash(w)
		return l, false, nil
	}
	if err == nil && (l.userID == nil || *l.userID != u.ID) {
		err = forbidden
	}
	return l, true, err
}

func (s *Server) getLaunched(w http.ResponseWriter, r *http.Request) {
	l, handled, err := s.ownLaunched(w, r)
	if !handled {
		return
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	var prep any
	if l.SourceScenarioID != nil {
		sc, err := s.scenarioByID(r.Context(), s.DB, *l.SourceScenarioID)
		if err == nil {
			prep = sc
		} else if !errors.Is(err, scenarioNotFound) {
			s.answer(w, r, nil, err)
			return
		}
	}
	s.answer(w, r, map[string]any{"launched": l, "prep_scenario": prep}, nil)
}

type partyOut struct {
	ID                 uuid.UUID       `json:"id"`
	LaunchedScenarioID uuid.UUID       `json:"launched_scenario_id"`
	Name               string          `json:"name"`
	FilterTags         json.RawMessage `json:"filter_tags"`
	SortOrder          int             `json:"sort_order"`
}

func (s *Server) parties(ctx context.Context, where string, args ...any) ([]partyOut, error) {
	rows, err := s.DB.Query(ctx, `SELECT id, launched_scenario_id, name, coalesce(filter_tags::text, '[]'), sort_order
		FROM scenario_party `+where, args...)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, scanParty)
	return orEmpty(list), err
}

func scanParty(r pgx.CollectableRow) (partyOut, error) {
	var p partyOut
	var tags string
	err := r.Scan(&p.ID, &p.LaunchedScenarioID, &p.Name, &tags, &p.SortOrder)
	p.FilterTags = json.RawMessage(tags)
	if tags == "null" {
		p.FilterTags = json.RawMessage("[]")
	}
	return p, err
}

func (s *Server) listParties(w http.ResponseWriter, r *http.Request) {
	l, handled, err := s.ownLaunched(w, r)
	if !handled {
		return
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := s.parties(r.Context(), `WHERE launched_scenario_id = $1 ORDER BY sort_order`, l.ID)
	s.answer(w, r, out, err)
}

func (s *Server) createParty(w http.ResponseWriter, r *http.Request) {
	// Тело FastAPI разбирает раньше ручки: 422 идёт прежде проверки сценария.
	if _, err := s.Who(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, idErr := PathID(r, "launched_scenario_id")
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := parseBody(raw)
	if err != nil {
		s.answer(w, r, nil, mergeProblems(idErr, err))
		return
	}
	b.Required("name")
	name := b.Str("name", false)
	tags := b.List("filter_tags")
	order := b.Int("sort_order", 0)
	if err := mergeProblems(idErr, b.Err()); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	u, l, ok, err := s.launchedFromPath(w, r)
	if !ok {
		pythonCrash(w)
		return
	}
	if err == nil && (l.userID == nil || *l.userID != u.ID) {
		err = forbidden
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if tags == nil {
		tags = []string{}
	}
	party := uuid.New()
	ctx := r.Context()
	if _, err := s.DB.Exec(ctx, `INSERT INTO scenario_party (id, launched_scenario_id, name, filter_tags, sort_order, created_at)
		VALUES ($1, $2, $3, $4::json, $5, now())`, party, id, *name, jsonText(tags), order); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := s.parties(ctx, `WHERE id = $1`, party)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.answer(w, r, out[0], nil)
}

// mergeProblems — ошибки пути и тела одним ответом 422, как у FastAPI.
func mergeProblems(errs ...error) error {
	var all []problem
	for _, err := range errs {
		if err == nil {
			continue
		}
		var f failure
		if !errors.As(err, &f) || len(f.problems) == 0 {
			return err
		}
		all = append(all, f.problems...)
	}
	if len(all) == 0 {
		return nil
	}
	return failure{status: http.StatusUnprocessableEntity, problems: all}
}

type launchedPlayer struct {
	UserID      uuid.UUID  `json:"user_id"`
	Name        string     `json:"name"`
	Color       string     `json:"color"`
	CharacterID *uuid.UUID `json:"character_id"`
	pinned      bool
}

type launchedCharacter struct {
	ID          uuid.UUID  `json:"id"`
	Name        string     `json:"name"`
	BoundUserID *uuid.UUID `json:"bound_user_id"`
}

func orDefault(s *string, fallback string) string {
	if s == nil || *s == "" {
		return fallback
	}
	return *s
}

func (s *Server) launchedPlayers(w http.ResponseWriter, r *http.Request) {
	u, l, ok, err := s.launchedFromPath(w, r)
	if !ok {
		pythonCrash(w)
		return
	}
	ctx := r.Context()
	if err == nil {
		_, err = s.RequireScenario(ctx, u, Scenario{ID: l.ID, UserID: l.userID, IsSnapshot: true, SourceScenarioID: l.SourceScenarioID},
			PermRead, true)
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := s.listLaunchedPlayers(ctx, l.ID)
	s.answer(w, r, out, err)
}

// listLaunchedPlayers — кто играл в запущенном сценарии, за кого и каким цветом (list_launched_players).
func (s *Server) listLaunchedPlayers(ctx context.Context, launched uuid.UUID) (map[string]any, error) {
	players := map[uuid.UUID]*launchedPlayer{}
	var order []uuid.UUID
	userName := func(id uuid.UUID) (*string, error) {
		var name *string
		err := s.DB.QueryRow(ctx, `SELECT full_name FROM "user" WHERE id = $1`, id).Scan(&name)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return name, err
	}
	rows, err := s.DB.Query(ctx, `SELECT u.id, u.full_name, p.name, p.color, p.character_id FROM player p
		JOIN "user" u ON p.user_id = u.id JOIN game_session g ON p.game_session_id = g.id
		WHERE g.launched_scenario_id = $1 ORDER BY g.created_at DESC`, launched)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id uuid.UUID
		var full, name, color *string
		var character *uuid.UUID
		if err := rows.Scan(&id, &full, &name, &color, &character); err != nil {
			rows.Close()
			return nil, err
		}
		if players[id] != nil {
			continue
		}
		players[id] = &launchedPlayer{UserID: id, Name: orDefault(full, orDefault(name, "Игрок")),
			Color: orDefault(color, "#ffffff"), CharacterID: character}
		order = append(order, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	crows, err := s.DB.Query(ctx, `SELECT id, name, bound_user_id FROM player_character
		WHERE id IN (SELECT character_id FROM character_scenario WHERE scenario_id = $1) ORDER BY name`, launched)
	if err != nil {
		return nil, err
	}
	characters, err := pgx.CollectRows(crows, func(r pgx.CollectableRow) (launchedCharacter, error) {
		var c launchedCharacter
		return c, r.Scan(&c.ID, &c.Name, &c.BoundUserID)
	})
	if err != nil {
		return nil, err
	}
	for _, c := range characters {
		if c.BoundUserID == nil {
			continue
		}
		slot := players[*c.BoundUserID]
		if slot == nil {
			full, err := userName(*c.BoundUserID)
			if err != nil {
				return nil, err
			}
			id := c.ID
			players[*c.BoundUserID] = &launchedPlayer{UserID: *c.BoundUserID, Name: orDefault(full, "Игрок"), Color: "#ffffff", CharacterID: &id}
			order = append(order, *c.BoundUserID)
		} else if !slot.pinned {
			id := c.ID
			slot.CharacterID = &id
		}
	}
	prows, err := s.DB.Query(ctx, `SELECT user_id, color, character_id FROM launched_scenario_player WHERE launched_scenario_id = $1`, launched)
	if err != nil {
		return nil, err
	}
	type pref struct {
		user      uuid.UUID
		color     *string
		character *uuid.UUID
	}
	prefs, err := pgx.CollectRows(prows, func(r pgx.CollectableRow) (pref, error) {
		var p pref
		return p, r.Scan(&p.user, &p.color, &p.character)
	})
	if err != nil {
		return nil, err
	}
	for _, p := range prefs {
		slot := players[p.user]
		if slot == nil {
			full, err := userName(p.user)
			if err != nil {
				return nil, err
			}
			players[p.user] = &launchedPlayer{UserID: p.user, Name: orDefault(full, "Игрок"), Color: orDefault(p.color, "#ffffff"),
				CharacterID: p.character, pinned: true}
			order = append(order, p.user)
			continue
		}
		slot.pinned, slot.CharacterID = true, p.character
		if p.color != nil && *p.color != "" {
			slot.Color = *p.color
		}
	}
	known := map[uuid.UUID]bool{}
	for _, c := range characters {
		known[c.ID] = true
	}
	out := make([]launchedPlayer, 0, len(order))
	for _, id := range order {
		p := *players[id]
		if p.CharacterID != nil && !known[*p.CharacterID] {
			p.CharacterID = nil
		}
		out = append(out, p)
	}
	sort.SliceStable(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return map[string]any{"players": out, "characters": orEmpty(characters)}, nil
}

var (
	userNotFoundLower = failure{status: http.StatusNotFound, detail: "user not found"}
	notInLaunched     = failure{status: http.StatusBadRequest, detail: "character is not in this launched scenario"}
)

// assignLaunchedPlayer — мастер закрепляет за игроком персонажа и цвет на следующие подходы
// (assign_player у Python). Персонаж становится версией игрока: заявка ссылается на его строку.
func (s *Server) assignLaunchedPlayer(w http.ResponseWriter, r *http.Request) {
	u, err := s.Who(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	_, idErr := PathID(r, "launched_scenario_id")
	userID, userErr := PathID(r, "user_id")
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := parseBody(raw)
	if err != nil {
		s.answer(w, r, nil, mergeProblems(idErr, userErr, err))
		return
	}
	character := b.UUID("character_id")
	color := b.Str("color", true)
	if err := mergeProblems(idErr, userErr, b.Err()); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	_, l, ok, err := s.launchedFromPath(w, r)
	if !ok {
		pythonCrash(w)
		return
	}
	ctx := r.Context()
	var rule *string
	if err == nil {
		err = s.DB.QueryRow(ctx, `SELECT rule_id_str FROM scenario WHERE id = $1`, l.ID).Scan(&rule)
	}
	if err == nil {
		_, err = s.RequireScenario(ctx, u, Scenario{ID: l.ID, UserID: l.userID, IsSnapshot: true,
			SourceScenarioID: l.SourceScenarioID, RuleID: rule}, PermEditPartial, true)
	}
	var full *string
	if err == nil {
		err = s.DB.QueryRow(ctx, `SELECT full_name FROM "user" WHERE id = $1`, userID).Scan(&full)
		if errors.Is(err, pgx.ErrNoRows) {
			err = userNotFoundLower
		}
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	release, err := s.LiveQueue(ctx, l.ID)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	_, err = inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) {
		return struct{}{}, assignLaunched(ctx, tx, l.ID, orDefault(rule, ""), userID, character, color)
	})
	release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	listed, err := s.listLaunchedPlayers(ctx, l.ID)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	for _, p := range listed["players"].([]launchedPlayer) {
		if p.UserID == userID {
			s.answer(w, r, p, nil)
			return
		}
	}
	s.answer(w, r, launchedPlayer{UserID: userID, Name: orDefault(full, "Игрок"), Color: orDefault(color, "#ffffff"),
		CharacterID: character}, nil)
}

// assignLaunched — assign_launched_player: персонаж за игроком (или ни один), выбор запоминается.
func assignLaunched(ctx context.Context, tx pgx.Tx, launched uuid.UUID, rule string, user uuid.UUID,
	character *uuid.UUID, color *string) error {
	if character == nil {
		if _, err := tx.Exec(ctx, `UPDATE player_character SET bound_user_id = NULL WHERE bound_user_id = $2
			AND id IN (SELECT character_id FROM character_scenario WHERE scenario_id = $1)`, launched, user); err != nil {
			return err
		}
	} else {
		var in bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM player_character pc JOIN character_scenario cs
			ON cs.character_id = pc.id WHERE pc.id = $1 AND cs.scenario_id = $2)`, *character, launched).Scan(&in); err != nil {
			return err
		}
		if !in {
			return notInLaunched
		}
		if err := bindCharacter(ctx, tx, launched, rule, user, *character); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, `INSERT INTO launched_scenario_player (id, launched_scenario_id, user_id, character_id, color)
		VALUES ($1, $2, $3, $4, coalesce(nullif($5::text, ''), '#ffffff'))
		ON CONFLICT (launched_scenario_id, user_id) DO UPDATE SET character_id = EXCLUDED.character_id,
			color = CASE WHEN coalesce($5::text, '') = '' THEN launched_scenario_player.color ELSE EXCLUDED.color END`,
		uuid.New(), launched, user, character, color)
	return err
}

// bindCharacter — bind_character_to_user без итогов игры: один игрок — один текущий персонаж
// сценария, заявка игрока ссылается на эту строку и повторяет её поля.
func bindCharacter(ctx context.Context, tx pgx.Tx, launched uuid.UUID, rule string, user, character uuid.UUID) error {
	if _, err := tx.Exec(ctx, `UPDATE player_character SET bound_user_id = NULL WHERE bound_user_id = $2 AND id <> $3
		AND id IN (SELECT character_id FROM character_scenario WHERE scenario_id = $1)`, launched, user, character); err != nil {
		return err
	}
	var name, shortDesc, story, tags, data, icon, img *string
	if err := tx.QueryRow(ctx, `UPDATE player_character SET bound_user_id = $2 WHERE id = $1
		RETURNING name, short_desc, story, tags::text, data::text, icon_url, img_url`, character, user).
		Scan(&name, &shortDesc, &story, &tags, &data, &icon, &img); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE launched_scenario_player SET character_id = NULL
		WHERE launched_scenario_id = $1 AND character_id = $2 AND user_id <> $3`, launched, character, user); err != nil {
		return err
	}

	rows, err := tx.Query(ctx, `SELECT id, data::text FROM character_application WHERE player_character_id = $1 LIMIT 2`, character)
	if err != nil {
		return err
	}
	type found struct {
		id   uuid.UUID
		data *string
	}
	apps, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (found, error) {
		var f found
		return f, r.Scan(&f.id, &f.data)
	})
	if err != nil {
		return err
	}
	if len(apps) > 1 {
		return fmt.Errorf("у персонажа %s несколько заявок", character)
	}
	if len(apps) == 0 {
		// Раньше финиш создавал заявку с id персонажа и без player_character_id.
		var f found
		err := tx.QueryRow(ctx, `SELECT id, data::text FROM character_application
			WHERE id = $1 AND player_character_id IS NULL`, character).Scan(&f.id, &f.data)
		if err == nil {
			apps = append(apps, f)
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	title := orDefault(name, "Безымянный персонаж")
	var app found
	if len(apps) == 0 {
		app.id = uuid.New()
		if _, err := tx.Exec(ctx, `INSERT INTO character_application (id, user_id, rule_id_str, name, status, source_kind,
				is_result_snapshot, player_character_id, created_at, updated_at)
			VALUES ($1, $2, $3, $4, 'approved', 'session_result', true, $5, now(), now())`,
			app.id, user, rule, title, character); err != nil {
			return err
		}
	} else {
		app = apps[0]
	}
	if tags == nil || *tags == "null" {
		t := "[]"
		tags = &t
	}
	_, err = tx.Exec(ctx, `UPDATE character_application SET user_id = $2::uuid,
			rule_id_str = coalesce(nullif($3::text, ''), rule_id_str), name = $4::text, short_desc = $5::text, story = $6::text,
			tags = $7::text::json, data = $8::text::json, icon_url = $9::text, img_url = $10::text,
			player_character_id = $11::uuid, status = 'approved',
			updated_at = CASE WHEN (user_id, rule_id_str::text, name::text, short_desc::text, story, tags::jsonb, data::jsonb,
					icon_url::text, img_url::text, player_character_id, status::text)
				IS DISTINCT FROM ($2::uuid, coalesce(nullif($3::text, ''), rule_id_str::text), $4::text, $5::text, $6::text,
					$7::text::jsonb, $8::text::jsonb, $9::text, $10::text, $11::uuid, 'approved') THEN now() ELSE updated_at END
		WHERE id = $1`,
		app.id, user, rule, title, shortDesc, story, *tags, withHistory(data, app.data), icon, img, character)
	return err
}

// withHistory — данные персонажа для заявки: dict(pc.data) и прежняя история заявки поверх.
// Текст данных персонажа сохраняется как есть, чтобы не менять порядок ключей.
func withHistory(data, appData *string) string {
	body := "{}"
	if data != nil && *data != "null" {
		body = *data
	}
	var old struct {
		History []json.RawMessage `json:"_history"`
	}
	if appData == nil || json.Unmarshal([]byte(*appData), &old) != nil || len(old.History) == 0 {
		return body
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(body), &fields) != nil {
		return body
	}
	history, _ := json.Marshal(old.History)
	if _, has := fields["_history"]; has || len(fields) == 0 {
		fields["_history"] = history
		out, _ := json.Marshal(fields)
		return string(out)
	}
	trimmed := strings.TrimRight(body, " \t\r\n")
	return strings.TrimSuffix(trimmed, "}") + `, "_history": ` + string(history) + "}"
}

// closeLaunched — запущенный сценарий больше не играется: в списке его нет, новый подход на нём не начать.
// Пока идёт подход, закрыть нельзя.
func (s *Server) closeLaunched(w http.ResponseWriter, r *http.Request) {
	u, err := s.Who(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "launched_scenario_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	var owner *uuid.UUID
	var snapshot bool
	err = s.DB.QueryRow(ctx, `SELECT user_id, coalesce(is_session_snapshot, false) FROM scenario WHERE id = $1`, id).
		Scan(&owner, &snapshot)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !snapshot) {
		err = failure{status: http.StatusNotFound, detail: "not found"}
	} else if err == nil && (owner == nil || *owner != u.ID) {
		err = forbidden
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	active, err := s.closeLostApproaches(ctx, id)
	if err == nil && active != nil {
		err = failure{status: http.StatusConflict,
			detail: fmt.Sprintf("launched scenario %s already has active approach %s", id, *active)}
	}
	if err == nil {
		_, err = s.DB.Exec(ctx, `UPDATE scenario SET lifecycle_status = 'closed' WHERE id = $1`, id)
	}
	if err == nil {
		err = s.Redis.Del(ctx, "launched:"+id.String()).Err()
	}
	s.answer(w, r, map[string]bool{"ok": true}, err)
}

// pythonCrash — ответ Starlette на исключение без обработчика: 500 простым текстом.
func pythonCrash(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusInternalServerError)
	_, _ = w.Write([]byte("Internal Server Error"))
}
