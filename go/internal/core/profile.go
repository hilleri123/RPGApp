package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Профиль — app/routes/user/router.py и app/services/player_cabinet.py, всё, что только читает.
// Правки профиля (PUT /users/me, PATCH /users/{id}) идут через сервис auth и пока остаются у Python.

var (
	adminRequired = failure{status: http.StatusForbidden, detail: "Требуется роль admin"}
	userNotFound  = failure{status: http.StatusNotFound, detail: "Пользователь не найден"}
	rollNotFound  = failure{status: http.StatusNotFound, detail: "Бросок не найден"}
)

func (s *Server) profileRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /users", s.listUsers)
	mux.HandleFunc("GET /users/{$}", s.listUsers)
	mux.HandleFunc("GET /users/me", s.me)
	mux.HandleFunc("GET /users/me/played-games", s.playedGames)
	mux.HandleFunc("GET /users/me/characters", s.myCharacters)
	mux.HandleFunc("GET /users/me/rolls", s.myRolls)
	mux.HandleFunc("GET /users/me/rolls/{roll_id}", s.myRoll)
	mux.HandleFunc("GET /users/me/rolls/{roll_id}/seed", s.myRollSeed)
	mux.HandleFunc("GET /users/{user_id}", s.getUser)
	mux.HandleFunc("GET /users/{user_id}/groups", s.userGroups)
}

func (s *Server) admin(w http.ResponseWriter, r *http.Request) (User, error) {
	u, err := s.Who(w, r)
	if err == nil && !u.IsAdmin {
		err = adminRequired
	}
	return u, err
}

func (s *Server) listUsers(w http.ResponseWriter, r *http.Request) {
	if _, err := s.admin(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	q := &query{r: r}
	skip, limit := q.Int("skip", 0), q.Int("limit", 100)
	if err := q.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	where, args := "test_owner_id IS NULL", []any{skip, limit}
	if needle := pyStrip(r.URL.Query().Get("q")); needle != "" {
		where = `test_owner_id IS NULL AND (full_name ILIKE $3 OR email ILIKE $3 OR tg ILIKE $3)`
		args = append(args, "%"+needle+"%")
	}
	// OFFSET и LIMIT у SQLAlchemy с отрицательными числами база не примет — как и здесь.
	rows, err := s.DB.Query(r.Context(), `SELECT `+userColumns+` FROM "user" WHERE `+where+`
		ORDER BY full_name ASC NULLS LAST OFFSET $1 LIMIT $2`, args...)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (userOut, error) {
		u, err := scanUser(r)
		return u.out(), err
	})
	s.answer(w, r, orEmpty(out), err)
}

func (s *Server) getUser(w http.ResponseWriter, r *http.Request) {
	if _, err := s.admin(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "user_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	u, err := scanUser(s.DB.QueryRow(r.Context(), `SELECT `+userColumns+` FROM "user" WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		err = userNotFound
	}
	s.answer(w, r, u.out(), err)
}

type masterGroupOut struct {
	Name  string    `json:"name"`
	ID    uuid.UUID `json:"id"`
	Users []userOut `json:"users"`
}

func (s *Server) userGroups(w http.ResponseWriter, r *http.Request) {
	me, err := s.Who(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "user_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if me.ID != id && !me.IsAdmin {
		s.answer(w, r, nil, adminRequired)
		return
	}
	ctx := r.Context()
	var exists bool
	if err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM "user" WHERE id = $1)`, id).Scan(&exists); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if !exists {
		s.answer(w, r, nil, userNotFound)
		return
	}
	rows, err := s.DB.Query(ctx, `SELECT g.id, g.name FROM master_group g
		JOIN user_master_group m ON m.master_group_id = g.id WHERE m.user_id = $1`, id)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	groups, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (masterGroupOut, error) {
		var g masterGroupOut
		return g, r.Scan(&g.ID, &g.Name)
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	for i := range groups {
		urows, err := s.DB.Query(ctx, `SELECT `+userColumns+` FROM "user"
			JOIN user_master_group m ON m.user_id = "user".id WHERE m.master_group_id = $1`, groups[i].ID)
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		users, err := pgx.CollectRows(urows, func(r pgx.CollectableRow) (userOut, error) {
			u, err := scanUser(r)
			return u.out(), err
		})
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		groups[i].Users = orEmpty(users)
	}
	s.answer(w, r, orEmpty(groups), nil)
}

// ── сыгранные игры и свои персонажи ───────────────────────────────────────────

type playedEvening struct {
	SessionID     uuid.UUID `json:"session_id"`
	Name          string    `json:"name"`
	CreatedAt     *pyTime   `json:"created_at"`
	IsActive      bool      `json:"is_active"`
	CharacterName *string   `json:"character_name"`
	launched      *uuid.UUID
	scenarioName  *string
	masterName    *string
	at            *time.Time
}

type playedGame struct {
	ID              string          `json:"id"`
	Name            string          `json:"name"`
	MasterName      *string         `json:"master_name"`
	CharacterName   *string         `json:"character_name"`
	Color           *string         `json:"color"`
	ActiveSessionID *uuid.UUID      `json:"active_session_id"`
	PlayedAt        *pyTime         `json:"played_at"`
	Evenings        []playedEvening `json:"evenings"`
	at              *time.Time
}

type membership struct {
	launched      uuid.UUID
	scenarioName  string
	ownerID       *uuid.UUID
	ownerName     *string
	characterName *string
	color         *string
}

// displayName — full_name или tg, пустое — нет имени.
const displayNameSQL = `nullif(coalesce(nullif(%s.full_name, ''), %s.tg), '')`

func displayName(alias string) string {
	return strings.ReplaceAll(displayNameSQL, "%s", alias)
}

// newestFirst — вечера по убыванию времени; без времени — в конце, порядок равных сохраняется.
func newestFirst(list []playedEvening) []playedEvening {
	out := append([]playedEvening{}, list...)
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i].at, out[j].at
		if a == nil || b == nil {
			return a != nil && b == nil
		}
		return a.After(*b)
	})
	return out
}

func gameCard(id, name string, master, character, color *string, evenings []playedEvening) playedGame {
	ordered := newestFirst(evenings)
	card := playedGame{ID: id, Name: name, MasterName: master, CharacterName: character, Color: color,
		Evenings: orEmpty(ordered)}
	for _, e := range ordered {
		if e.IsActive {
			sid := e.SessionID
			card.ActiveSessionID = &sid
			break
		}
	}
	if len(ordered) > 0 {
		card.at = ordered[0].at
		card.PlayedAt = ordered[0].CreatedAt
	}
	return card
}

func firstMaster(evenings []playedEvening, fallback *string) *string {
	for _, e := range newestFirst(evenings) {
		if e.masterName != nil {
			return e.masterName
		}
	}
	return fallback
}

func firstCharacter(evenings []playedEvening) *string {
	for _, e := range newestFirst(evenings) {
		if e.CharacterName != nil {
			return e.CharacterName
		}
	}
	return nil
}

func (s *Server) playedGames(w http.ResponseWriter, r *http.Request) {
	u, err := s.Who(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := s.playedGamesOf(r.Context(), u.ID)
	s.answer(w, r, map[string]any{"items": out}, err)
}

func (s *Server) playedGamesOf(ctx context.Context, user uuid.UUID) ([]playedGame, error) {
	rows, err := s.DB.Query(ctx, `SELECT lp.launched_scenario_id, s.name, s.user_id, `+displayName("o")+`, c.name, lp.color
		FROM launched_scenario_player lp JOIN scenario s ON s.id = lp.launched_scenario_id
		LEFT JOIN "user" o ON o.id = s.user_id LEFT JOIN player_character c ON c.id = lp.character_id
		WHERE lp.user_id = $1`, user)
	if err != nil {
		return nil, err
	}
	members, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (membership, error) {
		var m membership
		return m, r.Scan(&m.launched, &m.scenarioName, &m.ownerID, &m.ownerName, &m.characterName, &m.color)
	})
	if err != nil {
		return nil, err
	}
	rows, err = s.DB.Query(ctx, `SELECT g.id, g.launched_scenario_id, coalesce(nullif(g.name, ''), 'Игра'), ls.name, g.created_at,
			coalesce(g.is_active, false), `+displayName("m")+`,
			(SELECT p.character_snapshot->>'name' FROM player p WHERE p.game_session_id = g.id AND p.user_id = $1 LIMIT 1)
		FROM game_session g LEFT JOIN scenario ls ON ls.id = g.launched_scenario_id LEFT JOIN "user" m ON m.id = g.master_id
		WHERE EXISTS (SELECT 1 FROM player p WHERE p.game_session_id = g.id AND p.user_id = $1)
		  AND g.master_id <> $1`, user)
	if err != nil {
		return nil, err
	}
	evenings, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (playedEvening, error) {
		var e playedEvening
		err := r.Scan(&e.SessionID, &e.launched, &e.Name, &e.scenarioName, &e.at, &e.IsActive, &e.masterName, &e.CharacterName)
		if e.at != nil {
			t := pyTime(*e.at)
			e.CreatedAt = &t
		}
		if e.CharacterName != nil && *e.CharacterName == "" {
			e.CharacterName = nil
		}
		return e, err
	})
	if err != nil {
		return nil, err
	}
	byLaunch := map[uuid.UUID][]playedEvening{}
	var launchOrder []uuid.UUID
	var loose []playedEvening
	for _, e := range evenings {
		if e.launched == nil {
			loose = append(loose, e)
			continue
		}
		if _, ok := byLaunch[*e.launched]; !ok {
			launchOrder = append(launchOrder, *e.launched)
		}
		byLaunch[*e.launched] = append(byLaunch[*e.launched], e)
	}
	cards := []playedGame{}
	seen := map[uuid.UUID]bool{}
	for _, m := range members {
		seen[m.launched] = true
		group := byLaunch[m.launched]
		own := m.ownerID != nil && *m.ownerID == user
		if own && len(group) == 0 {
			continue
		}
		var fallback *string
		if !own {
			fallback = m.ownerName
		}
		character := m.characterName
		if character == nil || *character == "" {
			character = firstCharacter(group)
		}
		cards = append(cards, gameCard(m.launched.String(), m.scenarioName, firstMaster(group, fallback), character, m.color, group))
	}
	for _, id := range launchOrder {
		group := byLaunch[id]
		if seen[id] || len(group) == 0 {
			continue
		}
		name := group[0].Name
		if group[0].scenarioName != nil {
			name = *group[0].scenarioName
		}
		cards = append(cards, gameCard(id.String(), name, firstMaster(group, nil), firstCharacter(group), nil, group))
	}
	for _, e := range loose {
		cards = append(cards, gameCard(e.SessionID.String(), e.Name, e.masterName, e.CharacterName, nil, []playedEvening{e}))
	}
	// sort(reverse=True) у Python сохраняет порядок равных.
	sort.SliceStable(cards, func(i, j int) bool {
		a, b := cards[i].at, cards[j].at
		if a == nil || b == nil {
			return a != nil && b == nil
		}
		return a.After(*b)
	})
	return cards, nil
}

type myCharacterGame struct {
	ScenarioID uuid.UUID `json:"scenario_id"`
	Name       string    `json:"name"`
}

type myCharacter struct {
	ID        uuid.UUID         `json:"id"`
	Name      string            `json:"name"`
	ShortDesc *string           `json:"short_desc"`
	ImgURL    *string           `json:"img_url"`
	IconURL   *string           `json:"icon_url"`
	Games     []myCharacterGame `json:"games"`
}

func (s *Server) myCharacters(w http.ResponseWriter, r *http.Request) {
	u, err := s.Who(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	rows, err := s.DB.Query(ctx, `SELECT id, name, short_desc, nullif(img_url, ''), nullif(icon_url, '')
		FROM player_character WHERE bound_user_id = $1 ORDER BY name`, u.ID)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (myCharacter, error) {
		var c myCharacter
		return c, r.Scan(&c.ID, &c.Name, &c.ShortDesc, &c.ImgURL, &c.IconURL)
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	for i := range list {
		grows, err := s.DB.Query(ctx, `SELECT s.id, s.name FROM character_scenario cs JOIN scenario s ON s.id = cs.scenario_id
			WHERE cs.character_id = $1`, list[i].ID)
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		games, err := pgx.CollectRows(grows, func(r pgx.CollectableRow) (myCharacterGame, error) {
			var g myCharacterGame
			return g, r.Scan(&g.ScenarioID, &g.Name)
		})
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		seen := map[uuid.UUID]bool{}
		list[i].Games = []myCharacterGame{}
		for _, g := range games {
			if !seen[g.ScenarioID] {
				seen[g.ScenarioID] = true
				list[i].Games = append(list[i].Games, g)
			}
		}
	}
	s.answer(w, r, map[string]any{"items": orEmpty(list)}, nil)
}

// ── броски ────────────────────────────────────────────────────────────────────

type rollOut struct {
	ID           uuid.UUID       `json:"id"`
	SessionID    uuid.UUID       `json:"session_id"`
	UserID       uuid.UUID       `json:"user_id"`
	ActionID     *uuid.UUID      `json:"action_id"`
	ActionKey    *string         `json:"action_key"`
	RollKind     string          `json:"roll_kind"`
	SystemID     *string         `json:"system_id"`
	Title        *string         `json:"title"`
	Expression   *string         `json:"expression"`
	Dice         json.RawMessage `json:"dice"`
	Total        *int            `json:"total"`
	Outcome      *string         `json:"outcome"`
	SeedHash     *string         `json:"seed_hash"`
	SeedImageURL *string         `json:"seed_image_url"`
	Meta         json.RawMessage `json:"meta"`
	CreatedAt    pyTime          `json:"created_at"`
	seedRef      *string
}

const rollCols = `id, session_id, user_id, action_id, action_key, coalesce(nullif(roll_kind, ''), 'dice.roll'), system_id,
	title, expression, coalesce(dice::text, 'null'), total, outcome, seed_hash, seed_image_ref, coalesce(meta::text, 'null'),
	created_at`

func scanRoll(row pgx.Row) (rollOut, error) {
	var o rollOut
	var dice, meta string
	var at time.Time
	err := row.Scan(&o.ID, &o.SessionID, &o.UserID, &o.ActionID, &o.ActionKey, &o.RollKind, &o.SystemID, &o.Title,
		&o.Expression, &dice, &o.Total, &o.Outcome, &o.SeedHash, &o.seedRef, &meta, &at)
	if errors.Is(err, pgx.ErrNoRows) {
		return o, rollNotFound
	}
	o.CreatedAt = pyTime(at)
	o.Dice = json.RawMessage(dice)
	if dice == "null" {
		o.Dice = json.RawMessage("[]")
	}
	o.Meta = json.RawMessage(meta)
	if meta == "null" {
		o.Meta = json.RawMessage("{}")
	}
	if o.seedRef != nil && *o.seedRef != "" {
		url := "/api/users/me/rolls/" + o.ID.String() + "/seed"
		o.SeedImageURL = &url
	}
	return o, err
}

func (s *Server) myRolls(w http.ResponseWriter, r *http.Request) {
	u, err := s.Who(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	q := &query{r: r}
	skip, limit := q.Int("skip", 0), q.Int("limit", 50)
	session := q.UUID("session_id")
	if err := q.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	limit = max(1, min(limit, 200))
	skip = max(0, skip)
	ctx := r.Context()
	where, args := "user_id = $1", []any{u.ID}
	if session != nil {
		args = append(args, *session)
		where += " AND session_id = $2"
	}
	if kind := r.URL.Query().Get("roll_kind"); kind != "" {
		args = append(args, kind)
		where += " AND roll_kind = $" + strconv.Itoa(len(args))
	}
	var total int
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM roll_record WHERE `+where, args...).Scan(&total); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	rows, err := s.DB.Query(ctx, `SELECT `+rollCols+` FROM roll_record WHERE `+where+
		` ORDER BY created_at DESC OFFSET `+strconv.Itoa(skip)+` LIMIT `+strconv.Itoa(limit), args...)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	items, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (rollOut, error) { return scanRoll(r) })
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	byKind := map[string]int{}
	krows, err := s.DB.Query(ctx, `SELECT coalesce(nullif(roll_kind, ''), 'dice.roll'), count(*) FROM roll_record WHERE user_id = $1
		GROUP BY roll_kind`, u.ID)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	for krows.Next() {
		var k string
		var n int
		if err := krows.Scan(&k, &n); err != nil {
			krows.Close()
			s.answer(w, r, nil, err)
			return
		}
		byKind[k] = n
	}
	krows.Close()
	var avg *float64
	var withSeed int
	if err := s.DB.QueryRow(ctx, `SELECT avg(total)::float8 FROM roll_record WHERE user_id = $1 AND total IS NOT NULL`, u.ID).
		Scan(&avg); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM roll_record WHERE user_id = $1 AND seed_image_ref IS NOT NULL`, u.ID).
		Scan(&withSeed); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	var avgOut *pyFloat
	if avg != nil {
		f := pyFloat(*avg)
		avgOut = &f
	}
	s.answer(w, r, map[string]any{
		"items": orEmpty(items),
		"stats": map[string]any{"total_rolls": total, "by_kind": byKind, "avg_total": avgOut, "with_seed_image": withSeed},
		"total": total, "skip": skip, "limit": limit,
	}, nil)
}

func (s *Server) ownRoll(w http.ResponseWriter, r *http.Request) (rollOut, error) {
	u, err := s.Who(w, r)
	if err != nil {
		return rollOut{}, err
	}
	id, err := PathID(r, "roll_id")
	if err != nil {
		return rollOut{}, err
	}
	o, err := scanRoll(s.DB.QueryRow(r.Context(), `SELECT `+rollCols+` FROM roll_record WHERE id = $1`, id))
	if err == nil && o.UserID != u.ID {
		err = rollNotFound
	}
	return o, err
}

func (s *Server) myRoll(w http.ResponseWriter, r *http.Request) {
	o, err := s.ownRoll(w, r)
	s.answer(w, r, o, err)
}

func (s *Server) myRollSeed(w http.ResponseWriter, r *http.Request) {
	o, err := s.ownRoll(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	missing := failure{status: http.StatusNotFound, detail: "Seed-изображение не найдено"}
	if o.seedRef == nil || *o.seedRef == "" {
		s.answer(w, r, nil, missing)
		return
	}
	path := filepath.Join(s.Media.Root, filepath.FromSlash(strings.TrimLeft(*o.seedRef, "/")))
	if st, err := os.Stat(path); err != nil || st.IsDir() {
		s.answer(w, r, nil, missing)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	http.ServeFile(w, r, path)
}
