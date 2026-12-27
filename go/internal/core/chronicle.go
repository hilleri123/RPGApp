package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Хроника сценария (routes/chronicle.py, services/chronicle.py): строки со штампом игрового
// времени, сцены и места из идущей игры.

const (
	chronicleNote       = "core:note"
	chronicleNPCCreated = "core:npc_created"
	chronicleSceneJoin  = "core:scene_join"
	chronicleDWXP       = "plugin:dw:xp"
)

type chronicleLine struct {
	ID           uuid.UUID       `json:"id"`
	ScenarioID   uuid.UUID       `json:"scenario_id"`
	Kind         string          `json:"kind"`
	Text         string          `json:"text"`
	SubjectKind  *string         `json:"subject_kind"`
	SubjectID    *uuid.UUID      `json:"subject_id"`
	RealAt       *pyTime         `json:"real_at"`
	GameTime     *string         `json:"game_time"`
	SceneID      *uuid.UUID      `json:"scene_id"`
	SceneTime    *string         `json:"scene_time"`
	LocationID   *uuid.UUID      `json:"location_id"`
	Payload      json.RawMessage `json:"payload"`
	AuthorUserID *uuid.UUID      `json:"author_user_id"`
}

const chronicleColumns = `id, scenario_id, kind, text, subject_kind, subject_id, real_at, game_time, scene_id, scene_time,
	location_id, payload::text, author_user_id`

func scanChronicle(row pgx.Row) (chronicleLine, error) {
	var l chronicleLine
	var real time.Time
	var payload *string
	err := row.Scan(&l.ID, &l.ScenarioID, &l.Kind, &l.Text, &l.SubjectKind, &l.SubjectID, &real, &l.GameTime, &l.SceneID,
		&l.SceneTime, &l.LocationID, &payload, &l.AuthorUserID)
	l.RealAt = pyTimeOrNil(&real)
	// payload or {}: пустой словарь, null и пусто — {}.
	l.Payload = json.RawMessage("{}")
	if payload != nil {
		if o := parseOrdered(payload); len(o) > 0 {
			l.Payload, _ = json.Marshal(o)
		} else if !strings.HasPrefix(strings.TrimSpace(*payload), "{") && truthyJSON(*payload) {
			l.Payload = json.RawMessage(*payload)
		}
	}
	return l, err
}

// truthyJSON — bool(value) у Python для JSON-значения.
func truthyJSON(raw string) bool {
	var v any
	if decodeNumbers([]byte(raw), &v) != nil {
		return false
	}
	return truthy(v)
}

func (s *Server) chronicleRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /scenarios/{scenario_id}/chronicle", s.listChronicle)
	mux.HandleFunc("POST /scenarios/{scenario_id}/chronicle", s.addChronicle)
	mux.HandleFunc("PATCH /scenarios/{scenario_id}/chronicle/{line_id}", s.patchChronicle)
}

func (s *Server) listChronicle(w http.ResponseWriter, r *http.Request) {
	u, err := s.Who(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	sid, pathErr := PathID(r, "scenario_id")
	q := &query{r: r}
	subject, scene := q.UUID("subject_id"), q.UUID("scene_id")
	all := q.Bool("all")
	if err := mergeProblems(pathErr, q.Err()); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	sc, err := s.scenario(ctx, s.DB, sid)
	onlyPlayer := false
	if err == nil {
		if _, err = s.RequireScenario(ctx, u, sc, PermRead, false); errors.Is(err, noAccess) {
			_, err = s.RequireScenario(ctx, u, sc, PermRead, true)
			onlyPlayer = true
		}
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	var kinds []string
	for _, part := range strings.Split(r.URL.Query().Get("kinds"), ",") {
		if part = strings.TrimSpace(part); part != "" {
			kinds = append(kinds, part)
		}
	}
	allowAll := all != nil && *all && !onlyPlayer && (u.CanBeMaster || u.IsAdmin)
	out := []chronicleLine{}
	if !allowAll && subject == nil && scene == nil && len(kinds) == 0 {
		s.answer(w, r, out, nil)
		return
	}
	sql := `SELECT ` + chronicleColumns + ` FROM chronicle_line WHERE scenario_id = $1`
	args := []any{sid}
	if subject != nil {
		args = append(args, *subject)
		sql += fmt.Sprintf(" AND subject_id = $%d", len(args))
	}
	if scene != nil {
		args = append(args, *scene)
		sql += fmt.Sprintf(" AND scene_id = $%d", len(args))
	}
	if len(kinds) > 0 {
		args = append(args, kinds)
		sql += fmt.Sprintf(" AND kind = ANY($%d)", len(args))
	}
	if onlyPlayer {
		// core:* пишет мастер или сам стол: заметки, созданные NPC, кто в какой сцене. Игроку — только строки правил.
		sql += ` AND kind NOT LIKE 'core:%'`
	}
	rows, err := s.DB.Query(ctx, sql+` ORDER BY real_at LIMIT 200`, args...)
	if err == nil {
		out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (chronicleLine, error) { return scanChronicle(row) })
	}
	s.answer(w, r, orEmpty(out), err)
}

// chronicleStamp — штамп из первой живой игры сценария: игровое время, сцена и её место.
type chronicleStamp struct {
	gameTime, sceneTime *string
	sceneID, locationID *uuid.UUID
}

func (s *Server) stampFor(ctx context.Context, scenario uuid.UUID, scene *uuid.UUID) (chronicleStamp, error) {
	var stamp chronicleStamp
	rows, err := s.DB.Query(ctx, `SELECT id, launched_scenario_id FROM game_session WHERE scenario_id = $1 AND is_active`, scenario)
	if err != nil {
		return stamp, err
	}
	type live struct {
		id       uuid.UUID
		launched *uuid.UUID
	}
	sessions, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (live, error) {
		var l live
		return l, r.Scan(&l.id, &l.launched)
	})
	if err != nil {
		return stamp, err
	}
	for _, gs := range sessions {
		key := "session:" + gs.id.String()
		if gs.launched != nil {
			key = "launched:" + gs.launched.String()
		}
		raw, err := s.Redis.Do(ctx, "JSON.GET", key, "$.timeline", "$.scenario_id", "$.scenes").Text()
		if err != nil {
			continue // нет мира в Redis — эта игра не штампует
		}
		var doc struct {
			Timeline []struct {
				CurrentTime *string `json:"current_time"`
			} `json:"$.timeline"`
			ScenarioID []string          `json:"$.scenario_id"`
			Scenes     [][]sceneStampRow `json:"$.scenes"`
		}
		if json.Unmarshal([]byte(raw), &doc) != nil || len(doc.ScenarioID) == 0 {
			continue
		}
		var current *time.Time
		if len(doc.Timeline) > 0 && doc.Timeline[0].CurrentTime != nil {
			if t, ok := pyDatetime(*doc.Timeline[0].CurrentTime); ok {
				current = &t
			}
		}
		if current == nil {
			var starts *time.Time
			runtime, perr := uuid.Parse(doc.ScenarioID[0])
			if perr != nil {
				continue
			}
			if err := s.DB.QueryRow(ctx, `SELECT scenario_starts_at FROM scenario WHERE id = $1`, runtime).Scan(&starts); err != nil {
				continue
			}
			current = starts
		}
		if current != nil {
			text := current.Format("2006-01-02T15:04:05")
			stamp.gameTime = &text
		}
		if scene != nil {
			scenes, err := s.sessionScenes(ctx, gs.id)
			if err != nil {
				return stamp, err
			}
			if scenes == nil && len(doc.Scenes) > 0 {
				scenes = doc.Scenes[0]
			}
			for _, sc := range scenes {
				if sc.ID == scene.String() {
					id := *scene
					stamp.sceneID, stamp.sceneTime = &id, sc.Datetime
					if loc, err := uuid.Parse(sc.LocationID); err == nil {
						stamp.locationID = &loc
					}
					break
				}
			}
		}
		return stamp, nil
	}
	return stamp, nil
}

type sceneStampRow struct {
	ID         string  `json:"id"`
	LocationID string  `json:"location_id"`
	Datetime   *string `json:"datetime"`
}

// sessionScenes — сцены игры из Postgres; nil — строк нет, тогда смотрят в Redis.
func (s *Server) sessionScenes(ctx context.Context, session uuid.UUID) ([]sceneStampRow, error) {
	rows, err := s.DB.Query(ctx, `SELECT body::text FROM session_scene WHERE session_id = $1
		ORDER BY coalesce((body->>'_position')::int, 0)`, session)
	if err != nil {
		return nil, err
	}
	bodies, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(bodies) == 0 {
		return nil, err
	}
	out := make([]sceneStampRow, 0, len(bodies))
	for _, b := range bodies {
		var row sceneStampRow
		if json.Unmarshal([]byte(b), &row) == nil {
			out = append(out, row)
		}
	}
	return out, nil
}

// pyDatetime — datetime из JSON pydantic: со смещением — в UTC, без — как есть.
func pyDatetime(v string) (time.Time, bool) {
	v = strings.Replace(v, "Z", "+00:00", 1)
	for _, layout := range []string{"2006-01-02T15:04:05.999999999-07:00", "2006-01-02T15:04:05.999999999"} {
		if t, err := time.Parse(layout, v); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// clock — _fmt_clock: «2026-01-02 10:30» из ISO-строки.
func clock(v *string) string {
	if v == nil || *v == "" {
		return ""
	}
	text := strings.ReplaceAll(*v, "T", " ")
	if len(text) >= 16 && text[13] == ':' {
		return text[:16]
	}
	return text
}

func joinChronicle(parts ...string) string {
	var keep []string
	for _, p := range parts {
		if p != "" {
			keep = append(keep, p)
		}
	}
	return strings.Join(keep, " · ")
}

// intOrZero — int(v or 0) у Python для значения из JSON: число, строка с числом, bool.
func intOrZero(v any) (int, error) {
	switch x := v.(type) {
	case nil:
		return 0, nil
	case bool:
		if x {
			return 1, nil
		}
		return 0, nil
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return int(n), nil
		}
		f, err := x.Float64()
		if err != nil {
			return 0, err
		}
		return int(math.Trunc(f)), nil
	case string:
		if x == "" {
			return 0, nil
		}
		n, err := strconv.Atoi(strings.TrimSpace(x))
		if err != nil {
			return 0, fmt.Errorf("invalid literal for int(): %q", x)
		}
		return n, nil
	}
	if !truthy(v) {
		return 0, nil
	}
	return 0, fmt.Errorf("int() argument must be a string or a number")
}

// renderChronicle — render_chronicle_text.
func renderChronicle(kind, text string, subject *uuid.UUID, payload map[string]any, st chronicleStamp) (string, error) {
	when := clock(st.gameTime)
	sceneClock := clock(st.sceneTime)
	location := ""
	if st.locationID != nil {
		location = "[//location:" + st.locationID.String() + "]"
	}
	subjectText := "None"
	if subject != nil {
		subjectText = subject.String()
	}
	prose := strings.TrimSpace(text)
	switch kind {
	case chronicleDWXP:
		amount, err := intOrZero(payload["amount"])
		if err != nil {
			return "", err
		}
		return joinChronicle(when, location, fmt.Sprintf("+%d опыт", amount), prose), nil
	case chronicleNote:
		note, scene := "", ""
		if subject != nil {
			note = "[//note:" + subjectText + "]"
		}
		if sceneClock != "" {
			scene = "сцена " + sceneClock
		}
		return joinChronicle(when, scene, location, note, prose), nil
	case chronicleNPCCreated:
		return joinChronicle(when, location, "создан [//npc:"+subjectText+"]"), nil
	case chronicleSceneJoin:
		place := ""
		if location != "" {
			place = "на " + location
		}
		return joinChronicle(when, "[//npc:"+subjectText+"] в сцене", place), nil
	}
	return joinChronicle(when, location, prose), nil
}

func (s *Server) addChronicle(w http.ResponseWriter, r *http.Request) {
	raw, readErr := readRaw(r)
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	var b *Body
	var bodyErr error
	if readErr != nil {
		bodyErr = readErr
	} else {
		b, bodyErr = modelBody(raw)
	}
	var kind, text, subjectKind *string
	var subject, scene *uuid.UUID
	var payload map[string]any
	render := true
	if bodyErr == nil {
		b.Required("kind")
		kind = b.Str("kind", false)
		text = b.Str("text", false)
		subjectKind = b.Str("subject_kind", true)
		subject = b.UUID("subject_id")
		payload = b.Object("payload")
		scene = b.UUID("scene_id")
		if b.Has("render") && b.Raw("render") == nil {
			b.bad("render", "bool_type", "Input should be a valid boolean")
		} else if l := b.LaxBool("render"); l != nil {
			render = *l
		}
		bodyErr = b.Err()
	}
	// Как у FastAPI: сначала вход и права, ошибки пути и тела — одним 422.
	if err != nil {
		var f failure
		if errors.As(err, &f) && f.status == http.StatusUnprocessableEntity {
			err = mergeProblems(err, bodyErr)
		}
		s.answer(w, r, nil, err)
		return
	}
	if bodyErr != nil {
		s.answer(w, r, nil, bodyErr)
		return
	}
	ctx := r.Context()
	stamp, err := s.stampFor(ctx, e.Scenario.ID, scene)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	stored := ""
	if text != nil {
		stored = *text
	}
	if render {
		if stored, err = renderChronicle(*kind, stored, subject, payload, stamp); err != nil {
			s.answer(w, r, nil, err)
			return
		}
	}
	line, err := scanChronicle(s.DB.QueryRow(ctx, `INSERT INTO chronicle_line (id, scenario_id, kind, text, subject_kind,
			subject_id, real_at, game_time, scene_id, scene_time, location_id, payload, author_user_id)
		VALUES ($1, $2, $3, $4, $5, $6, now(), $7, $8, $9, $10, $11::text::json, $12)
		RETURNING `+chronicleColumns, uuid.New(), e.Scenario.ID, *kind, stored, subjectKind, subject, stamp.gameTime,
		stamp.sceneID, stamp.sceneTime, stamp.locationID, orderedText(b.Raw("payload")), e.User.ID))
	s.answer(w, r, line, err)
}

// orderedText — JSON-объект с ключами в присланном порядке; нет — {}.
func orderedText(raw json.RawMessage) string {
	if raw == nil {
		return "{}"
	}
	text := string(raw)
	o := parseOrdered(&text)
	if o == nil {
		return "{}"
	}
	out, _ := json.Marshal(o)
	return string(out)
}

func readRaw(r *http.Request) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r.Body, maxBody))
}

func (s *Server) patchChronicle(w http.ResponseWriter, r *http.Request) {
	raw, readErr := readRaw(r)
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	lineID, lineErr := PathID(r, "line_id")
	var b *Body
	bodyErr := readErr
	if bodyErr == nil {
		b, bodyErr = modelBody(raw)
	}
	var text *string
	var payload map[string]any
	hasPayload := false
	if bodyErr == nil {
		text = b.Str("text", true)
		if b.Raw("payload") != nil {
			payload = b.Object("payload")
			hasPayload = true
		}
		bodyErr = b.Err()
	}
	if err != nil {
		var f failure
		if errors.As(err, &f) && f.status == http.StatusUnprocessableEntity {
			err = mergeProblems(err, lineErr, bodyErr)
		}
		s.answer(w, r, nil, err)
		return
	}
	if err := mergeProblems(lineErr, bodyErr); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	moved := false
	line, err := inTx(ctx, s, func(tx pgx.Tx) (chronicleLine, error) {
		var kind string
		var subjectKind *string
		var subject *uuid.UUID
		var old *string
		err := tx.QueryRow(ctx, `SELECT kind, subject_kind, subject_id, payload::text FROM chronicle_line
			WHERE id = $1 AND scenario_id = $2 FOR UPDATE`, lineID, e.Scenario.ID).Scan(&kind, &subjectKind, &subject, &old)
		if errors.Is(err, pgx.ErrNoRows) {
			return chronicleLine{}, failure{status: http.StatusNotFound, detail: "Строка хроники не найдена"}
		}
		if err != nil {
			return chronicleLine{}, err
		}
		if text != nil {
			if _, err := tx.Exec(ctx, `UPDATE chronicle_line SET text = $2 WHERE id = $1`, lineID, *text); err != nil {
				return chronicleLine{}, err
			}
		}
		delta := 0
		if hasPayload {
			oldAmount := 0
			if old != nil {
				var prev any
				if decodeNumbers([]byte(*old), &prev) == nil {
					if m, ok := prev.(map[string]any); ok {
						if oldAmount, err = intOrZero(m["amount"]); err != nil {
							return chronicleLine{}, err
						}
					}
				}
			}
			newAmount, err := intOrZero(payload["amount"])
			if err != nil {
				return chronicleLine{}, err
			}
			if _, err := tx.Exec(ctx, `UPDATE chronicle_line SET payload = $2::text::json WHERE id = $1`, lineID,
				orderedText(b.Raw("payload"))); err != nil {
				return chronicleLine{}, err
			}
			if kind == chronicleDWXP && subjectKind != nil && *subjectKind == "character" && subject != nil {
				delta = newAmount - oldAmount
			}
		}
		if delta != 0 && subject != nil {
			if err := addXP(ctx, tx, *subject, delta); err != nil {
				return chronicleLine{}, err
			}
			moved = true
		}
		return scanChronicle(tx.QueryRow(ctx, `SELECT `+chronicleColumns+` FROM chronicle_line WHERE id = $1`, lineID))
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	// Стол сначала отпускаем: оповещение без Python само встаёт в его очередь.
	e.Release()
	if moved {
		s.notify(ctx, e.Scenario, []string{"characters"}, nil)
	}
	s.answer(w, r, line, nil)
}

// addXP — apply_xp_delta: опыт персонажа сдвигается на delta. Живая игра читает лист из базы,
// поэтому её мир и лист сходятся одной записью.
func addXP(ctx context.Context, tx pgx.Tx, character uuid.UUID, delta int) error {
	var data *string
	err := tx.QueryRow(ctx, `SELECT data::text FROM player_character WHERE id = $1 FOR UPDATE`, character).Scan(&data)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	doc := parseOrdered(data)
	var xp any
	if raw := doc.get("xp"); raw != nil {
		_ = decodeNumbers(raw, &xp)
	}
	have, err := intOrZero(xp)
	if err != nil {
		return err
	}
	value, _ := json.Marshal(have + delta)
	out, err := json.Marshal(doc.with("xp", value))
	if err != nil {
		return err
	}
	if doc == nil {
		out = []byte(`{"xp":` + string(value) + `}`)
	}
	_, err = tx.Exec(ctx, `UPDATE player_character SET data = $2::text::json WHERE id = $1`, character, string(out))
	return err
}
