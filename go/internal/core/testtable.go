package core

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Пробная игра — ручки /scenarios/{id}/test-table. У Python её не было. Мастер из редактора открывает
// настоящий стол по своей заготовке и смотрит на него глазами мастера и подставных игроков.
//
// Играют на одноразовой копии сценария (scenario.test_owner_id) подставные люди ("user".test_owner_id)
// в сессии с отметкой game_session.is_test. Конец игры итогов не пишет, а стирает всё это целиком:
// dropTest. Брошенную игру через testTableLife убирает testTableLoop. У мастера она одна: новая
// стирает прежнюю. В списках, истории и сводке пробных игр нет; в заготовку из них ничего не переносится.
//
// Все окна открыты в одном браузере, куки у них общие. Окно подставного игрока называет его в
// заголовке X-Test-Player (у сокета — в параметре test_player), и asTestPlayer подменяет человека,
// но только на игрока, которого завёл он сам.

const (
	testTableLife    = 12 * time.Hour
	testTableSweep   = 10 * time.Minute
	testPlayersUsual = 2
	testPlayersMost  = 4
)

var testColors = [testPlayersMost]string{"#3b82f6", "#f97316", "#22c55e", "#a855f7"}

var (
	testGone       = failure{status: http.StatusGone, detail: "Пробная игра закончена"}
	testNotPrep    = failure{status: http.StatusConflict, detail: "Пробная игра идёт по заготовке, а это уже запущенный сценарий"}
	testKeepsPrep  = failure{status: http.StatusConflict, detail: "Это пробная игра: в заготовку из неё ничего не переносится"}
	testNoMeetings = failure{status: http.StatusConflict, detail: "Это пробная игра: Переговорку к ней не подключить"}
)

func (s *Server) testTableRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /scenarios/{scenario_id}/test-table", s.readTestTable)
	mux.HandleFunc("POST /scenarios/{scenario_id}/test-table", s.startTestTable)
	mux.HandleFunc("DELETE /scenarios/{scenario_id}/test-table", s.endTestTable)
}

type testPlayer struct {
	UserID    uuid.UUID `json:"user_id"`
	Name      string    `json:"name"`
	Color     *string   `json:"color"`
	Character *string   `json:"character_name"`
}

type testTable struct {
	SessionID uuid.UUID    `json:"session_id"`
	CreatedAt pyTime       `json:"created_at"`
	Players   []testPlayer `json:"players"`
}

type testTableOut struct {
	TestTable *testTable `json:"test_table"`
}

// asTestPlayer — подставной игрок, которым назвалось окно; иначе сам человек.
func (s *Server) asTestPlayer(r *http.Request, u User) (User, error) {
	raw := r.Header.Get("X-Test-Player")
	if raw == "" {
		raw = r.URL.Query().Get("test_player")
	}
	if raw == "" {
		return u, nil
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return User{}, testGone
	}
	player, err := scanUser(s.DB.QueryRow(r.Context(), `SELECT `+userColumns+` FROM "user"
		WHERE id = $1 AND test_owner_id = $2`, id, u.ID))
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, testGone
	}
	return player, err
}

// testPrep — мастер и заготовка, которую он вправе править.
func (s *Server) testPrep(w http.ResponseWriter, r *http.Request) (User, Scenario, error) {
	u, sc, err := s.ScenarioRead(w, r)
	if err != nil {
		return u, sc, err
	}
	if sc.IsSnapshot {
		return u, sc, testNotPrep
	}
	_, err = s.RequireScenario(r.Context(), u, sc, PermEditPartial, false)
	return u, sc, err
}

func (s *Server) readTestTable(w http.ResponseWriter, r *http.Request) {
	u, sc, err := s.testPrep(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	t, err := s.testTableOf(r.Context(), u.ID, sc.ID)
	s.answer(w, r, testTableOut{t}, err)
}

func (s *Server) startTestTable(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	u, sc, err := s.testPrep(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	in := struct {
		Players int `json:"players"`
	}{testPlayersUsual}
	if len(raw) > 0 && json.Unmarshal(raw, &in) != nil || in.Players < 1 || in.Players > testPlayersMost {
		s.answer(w, r, nil, failure{status: http.StatusUnprocessableEntity,
			detail: "Игроков в пробной игре — от 1 до " + strconv.Itoa(testPlayersMost)})
		return
	}
	ctx := r.Context()
	release, err := s.testQueue(ctx, u.ID)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	defer release()
	if err := s.dropTestsOf(ctx, u.ID); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if _, err := inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) {
		return struct{}{}, s.setTestTable(ctx, tx, u, sc.ID, in.Players)
	}); err != nil {
		var no startRefusal
		if errors.As(err, &no) {
			err = failure{status: http.StatusBadRequest, detail: string(no)}
		}
		s.answer(w, r, nil, err)
		return
	}
	t, err := s.testTableOf(ctx, u.ID, sc.ID)
	s.answer(w, r, testTableOut{t}, err)
}

func (s *Server) endTestTable(w http.ResponseWriter, r *http.Request) {
	u, _, err := s.testPrep(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	release, err := s.testQueue(r.Context(), u.ID)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	defer release()
	s.answer(w, r, testTableOut{}, s.dropTestsOf(r.Context(), u.ID))
}

// testQueue — пробные игры мастера заводятся и стираются по одной: двойной щелчок не оставит двух.
func (s *Server) testQueue(ctx context.Context, master uuid.UUID) (func(), error) {
	key, token := "lock:test:"+master.String(), uuid.NewString()
	if err := s.lock(ctx, key, token); err != nil {
		return nil, err
	}
	return func() {
		done, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := releaseIfMine.Run(done, s.Redis, []string{key}, token).Err(); err != nil {
			s.Log.Warn("не удалось снять блокировку пробной игры", "key", key, "err", err)
		}
	}, nil
}

// setTestTable — подставные игроки с первыми персонажами заготовки и обычный первый запуск по лобби,
// которого не было.
func (s *Server) setTestTable(ctx context.Context, tx pgx.Tx, u User, prep uuid.UUID, players int) error {
	var name string
	if err := tx.QueryRow(ctx, `SELECT name FROM scenario WHERE id = $1`, prep).Scan(&name); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT c.id, c.icon_url, c.img_url FROM player_character c
		JOIN character_scenario l ON l.character_id = c.id WHERE l.scenario_id = $1 ORDER BY c.name, c.id LIMIT $2`, prep, players)
	if err != nil {
		return err
	}
	type hero struct {
		ID        uuid.UUID
		Icon, Img *string
	}
	heroes, err := pgx.CollectRows(rows, pgx.RowToStructByPos[hero])
	if err != nil {
		return err
	}
	plan := startPlan{prep: prep}
	plan.lobby.Name, plan.lobby.Master.ID = "Пробная игра: "+name, u.ID
	for i := range players {
		seat := lobbySeat{Name: "Пробный игрок " + strconv.Itoa(i+1), Color: &testColors[i]}
		seat.User.ID = uuid.New()
		if i < len(heroes) {
			seat.CharacterID, seat.IconURL, seat.ImgURL = &heroes[i].ID, heroes[i].Icon, heroes[i].Img
		}
		if _, err := tx.Exec(ctx, `INSERT INTO "user" (id, full_name, is_admin, can_be_master, is_active, test_owner_id)
			VALUES ($1, $2, false, false, true, $3)`, seat.User.ID, seat.Name, u.ID); err != nil {
			return err
		}
		plan.lobby.Players = append(plan.lobby.Players, seat)
	}
	session, err := s.launchAndStart(ctx, tx, plan)
	if err != nil {
		return err
	}
	// Копия — того, кто пробует: заготовку мог открыть не её создатель.
	if _, err := tx.Exec(ctx, `UPDATE scenario SET user_id = $2, test_owner_id = $2
		WHERE id = (SELECT launched_scenario_id FROM game_session WHERE id = $1)`, session, u.ID); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE game_session SET is_test = true WHERE id = $1`, session)
	return err
}

// testTableOf — идущая пробная игра мастера по этой заготовке; nil — её нет.
func (s *Server) testTableOf(ctx context.Context, master, prep uuid.UUID) (*testTable, error) {
	var t testTable
	var created time.Time
	err := s.DB.QueryRow(ctx, `SELECT g.id, g.created_at FROM game_session g JOIN scenario c ON c.id = g.launched_scenario_id
		WHERE g.is_test AND g.is_active AND c.test_owner_id = $1 AND c.source_scenario_id = $2
		ORDER BY g.created_at DESC LIMIT 1`, master, prep).Scan(&t.SessionID, &created)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	t.CreatedAt = pyTime(created)
	rows, err := s.DB.Query(ctx, `SELECT p.user_id, p.name, p.color, c.name FROM player p
		LEFT JOIN player_character c ON c.id = p.character_id
		WHERE p.game_session_id = $1 AND p.user_id IS NOT NULL ORDER BY p.name`, t.SessionID)
	if err != nil {
		return nil, err
	}
	t.Players, err = pgx.CollectRows(rows, pgx.RowToStructByPos[testPlayer])
	return &t, err
}

func (s *Server) isTestGame(ctx context.Context, session uuid.UUID) (bool, error) {
	var test bool
	err := s.DB.QueryRow(ctx, `SELECT is_test FROM game_session WHERE id = $1`, session).Scan(&test)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return test, err
}

// dropTestsOf — все пробные игры мастера.
func (s *Server) dropTestsOf(ctx context.Context, master uuid.UUID) error {
	return s.dropTests(ctx, `c.test_owner_id = $1`, master)
}

func (s *Server) dropTests(ctx context.Context, where string, arg any) error {
	rows, err := s.DB.Query(ctx, `SELECT g.id FROM game_session g JOIN scenario c ON c.id = g.launched_scenario_id
		WHERE g.is_test AND `+where, arg)
	if err != nil {
		return err
	}
	games, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return err
	}
	for _, g := range games {
		if err := s.dropTest(ctx, g, uuid.Nil); err != nil {
			return err
		}
	}
	return nil
}

// dropTest стирает пробную игру: сессию, копию сценария, подставных игроков и мир в Redis. Окна узнают
// об этом сразу; except — мастер, который закрыл игру со стола и ждёт ответа на запрос.
func (s *Server) dropTest(ctx context.Context, session, except uuid.UUID) error {
	release, err := s.tableQueue(ctx, session)
	if err != nil {
		return err
	}
	defer release()
	s.sayFinished(session, except)
	clone, err := inTx(ctx, s, func(tx pgx.Tx) (*uuid.UUID, error) {
		var clone uuid.UUID
		err := tx.QueryRow(ctx, `SELECT launched_scenario_id FROM game_session WHERE id = $1 AND is_test FOR UPDATE`, session).Scan(&clone)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil // стёрли раньше нас
		}
		if err != nil {
			return nil, err
		}
		rows, err := tx.Query(ctx, `SELECT u.id FROM "user" u JOIN player p ON p.user_id = u.id
			WHERE p.game_session_id = $1 AND u.test_owner_id IS NOT NULL`, session)
		if err != nil {
			return nil, err
		}
		people, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		if err != nil {
			return nil, err
		}
		// Сначала игра гаснет: пока она идёт, триггеры пишут в журнал правок и само удаление.
		if _, err := tx.Exec(ctx, `UPDATE game_session SET is_active = false WHERE id = $1`, session); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM object_change WHERE session_id = $1 OR object_id IN (
				SELECT character_id FROM character_scenario WHERE scenario_id = $2
				UNION SELECT i.id FROM inventory i JOIN character_scenario l ON l.character_id = i.character_id WHERE l.scenario_id = $2
				UNION SELECT i.id FROM inventory i JOIN npc n ON n.id = i.npc_id WHERE n.scenario_id = $2
				UNION SELECT id FROM inventory WHERE scenario_id = $2
				UNION SELECT id FROM npc WHERE scenario_id = $2 UNION SELECT id FROM location WHERE scenario_id = $2
				UNION SELECT id FROM game_item WHERE scenario_id = $2 UNION SELECT id FROM note WHERE scenario_id = $2
				UNION SELECT id FROM obstacle WHERE scenario_id = $2 UNION SELECT id FROM story_beat WHERE scenario_id = $2
				UNION SELECT id FROM session_scene WHERE session_id = $1 UNION SELECT id FROM session_action WHERE session_id = $1
				UNION SELECT id FROM session_audio_queue WHERE session_id = $1 UNION SELECT id FROM roll_gesture WHERE session_id = $1)`,
			session, clone); err != nil {
			return nil, err
		}
		for _, q := range []string{`DELETE FROM visibility_member WHERE session_id = $1`, `DELETE FROM game_session WHERE id = $1`} {
			if _, err := tx.Exec(ctx, q, session); err != nil {
				return nil, err
			}
		}
		if err := dropScenario(ctx, tx, clone); err != nil {
			return nil, err
		}
		_, err = tx.Exec(ctx, `DELETE FROM "user" WHERE id = ANY($1)`, people)
		return &clone, err
	})
	if err != nil || clone == nil {
		return err
	}
	return s.Redis.Del(ctx, launchedKey(*clone)).Err()
}

// testTableLoop убирает пробные игры, которые забыли закончить.
func (s *Server) testTableLoop(ctx context.Context) {
	tick := time.NewTicker(testTableSweep)
	defer tick.Stop()
	for {
		if err := s.dropTests(ctx, `g.created_at < $1`, time.Now().Add(-testTableLife)); err != nil && ctx.Err() == nil {
			s.Log.Warn("не убрать брошенные пробные игры", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
