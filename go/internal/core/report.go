package core

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"rpg/internal/auth"
)

// Итоги игры и записи стола (app/routes/game_report.py, app/routes/table_session.py).
// Сами записи, речь и PDF лежат в сервисе transcript, ядро показывает их мастеру и игрокам.

// Transcript — ручки сервиса transcript, которыми пользуется ядро.
type Transcript struct {
	URL      string
	Identity *auth.Identity
	HTTP     *http.Client
}

var recordsDown = failure{status: http.StatusServiceUnavailable, detail: "Сервис записей не отвечает, попробуйте через минуту"}

// call — запрос от имени ядра. Отказ сервиса становится таким же ответом ядра.
func (t *Transcript) call(ctx context.Context, method, path string, query url.Values) (http.Header, []byte, error) {
	if t == nil {
		return nil, nil, recordsDown
	}
	target := t.URL + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	for try := 1; ; try++ {
		req, err := http.NewRequestWithContext(ctx, method, target, nil)
		if err != nil {
			return nil, nil, err
		}
		if err := t.Identity.Sign(req); err != nil {
			return nil, nil, recordsDown
		}
		resp, err := t.HTTP.Do(req)
		if err != nil {
			return nil, nil, recordsDown
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return nil, nil, recordsDown
		}
		if resp.StatusCode == http.StatusUnauthorized && try == 1 {
			t.Identity.Drop() // у auth сменился ключ
			continue
		}
		switch {
		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || resp.StatusCode >= 500:
			return nil, nil, recordsDown
		case resp.StatusCode >= 400:
			var why struct {
				Detail json.RawMessage `json:"detail"`
			}
			_ = json.Unmarshal(body, &why)
			if len(why.Detail) == 0 {
				why.Detail = json.RawMessage("null")
			}
			return nil, nil, detailed{status: resp.StatusCode, detail: why.Detail}
		}
		return resp.Header, body, nil
	}
}

func (s *Server) reportRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /sessions/{session_id}/report", s.reportStatus)
	mux.HandleFunc("GET /sessions/{session_id}/report.pdf", s.reportPDF)
	mux.HandleFunc("POST /sessions/{session_id}/report", s.rebuildReport)
	mux.HandleFunc("GET /sessions/{session_id}/table/runs", s.tableRuns)
	mux.HandleFunc("POST /sessions/{session_id}/table/recap", s.createRecap)
	mux.HandleFunc("GET /scenarios/{scenario_id}/table-archive", s.tableArchive)
}

var reportLabels = map[string]string{
	"":         "Не заказан",
	"waiting":  "Ждёт распознавания речи",
	"recap":    "Ждёт пересказ",
	"building": "Собирается",
	"ready":    "Собран",
	"sent":     "Отправлен в Telegram",
	"empty":    "В игре ничего не произошло",
	"error":    "Ошибка",
}

type gameRow struct {
	master   *uuid.UUID
	finished *time.Time
}

// reportSession — игра, которую человеку можно смотреть: мастер, админ, а без masterOnly — и игрок.
func (s *Server) reportSession(ctx context.Context, id uuid.UUID, u User, masterOnly bool) (gameRow, error) {
	var g gameRow
	err := s.DB.QueryRow(ctx, `SELECT master_id, finished_at FROM game_session WHERE id = $1`, id).Scan(&g.master, &g.finished)
	if errors.Is(err, pgx.ErrNoRows) {
		return g, failure{status: http.StatusNotFound, detail: "Сессия не найдена"}
	} else if err != nil {
		return g, err
	}
	if (g.master != nil && *g.master == u.ID) || u.IsAdmin {
		return g, nil
	}
	if !masterOnly {
		var played bool
		if err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM player WHERE game_session_id = $1 AND user_id = $2)`,
			id, u.ID).Scan(&played); err != nil {
			return g, err
		}
		if played {
			return g, nil
		}
	}
	return g, failure{status: http.StatusForbidden, detail: "Только мастер и игроки этой сессии"}
}

// reportOut — итоги так, как их видит человек.
func reportOut(raw []byte) (any, error) {
	var in struct {
		Status     string          `json:"status"`
		FileName   string          `json:"file_name"`
		Error      string          `json:"error"`
		Built      json.RawMessage `json:"built_at"`
		Sent       json.RawMessage `json:"sent_at"`
		HelperSeen json.RawMessage `json:"worker_seen_at"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, err
	}
	label, ok := reportLabels[in.Status]
	if !ok {
		label = in.Status
	}
	return struct {
		Status     *string         `json:"status"`
		Label      string          `json:"status_label"`
		HasPDF     bool            `json:"has_pdf"`
		Error      *string         `json:"error"`
		Built      json.RawMessage `json:"built_at"`
		Sent       json.RawMessage `json:"sent_at"`
		HelperSeen json.RawMessage `json:"worker_seen_at"`
	}{orNil(in.Status), label, in.FileName != "", orNil(in.Error), rawOrNull(in.Built), rawOrNull(in.Sent),
		rawOrNull(in.HelperSeen)}, nil
}

func orNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func rawOrNull(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage("null")
	}
	return raw
}

func (s *Server) reportStatus(w http.ResponseWriter, r *http.Request) {
	u, err := s.Who(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "session_id")
	if err == nil {
		_, err = s.reportSession(r.Context(), id, u, false)
	}
	var raw []byte
	if err == nil {
		_, raw, err = s.Transcript.call(r.Context(), http.MethodGet, "/games/"+id.String()+"/report", nil)
	}
	var out any
	if err == nil {
		out, err = reportOut(raw)
	}
	s.answer(w, r, out, err)
}

func (s *Server) reportPDF(w http.ResponseWriter, r *http.Request) {
	u, err := s.Who(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "session_id")
	if err == nil {
		_, err = s.reportSession(r.Context(), id, u, false)
	}
	var header http.Header
	var pdf []byte
	if err == nil {
		header, pdf, err = s.Transcript.call(r.Context(), http.MethodGet, "/games/"+id.String()+"/report.pdf", nil)
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", header.Get("Content-Disposition"))
	_, _ = w.Write(pdf)
}

// queryBool — bool в строке запроса, как его разбирает FastAPI.
func queryBool(r *http.Request, name string) (bool, error) {
	values, ok := r.URL.Query()[name]
	if !ok || len(values) == 0 {
		return false, nil
	}
	switch strings.ToLower(values[len(values)-1]) {
	case "1", "on", "t", "true", "y", "yes":
		return true, nil
	case "0", "off", "f", "false", "n", "no":
		return false, nil
	}
	return false, failure{status: http.StatusUnprocessableEntity, problems: []problem{{
		Type: "bool_parsing", Loc: []any{"query", name}, Msg: "Input should be a valid boolean, unable to interpret input"}}}
}

// rebuildReport пересобирает PDF и рассылает заново. now — не ждать помощника, взять то, что есть.
func (s *Server) rebuildReport(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, idErr := PathID(r, "session_id")
	now, nowErr := queryBool(r, "now")
	if err := mergeProblems(idErr, nowErr); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	g, err := s.reportSession(r.Context(), id, u, true)
	if err == nil && g.finished == nil {
		err = failure{status: http.StatusConflict, detail: "Сессия ещё идёт"}
	}
	var raw []byte
	if err == nil {
		query := url.Values{}
		if now {
			query.Set("now", "1")
		}
		_, raw, err = s.Transcript.call(r.Context(), http.MethodPost, "/games/"+id.String()+"/report", query)
	}
	var out any
	if err == nil {
		out, err = reportOut(raw)
	}
	s.answer(w, r, out, err)
}

// ── Записи стола ────────────────────────────────────────────────────────────

var runLabels = map[string]string{
	"joining":      "подключается",
	"live":         "в комнате",
	"lobby":        "ждёт в лобби",
	"stopping":     "выходит",
	"idle":         "не подключён",
	"transcribing": "распознавание",
	"ready":        "готово",
	"error":        "ошибка",
}

type recordedRun struct {
	ID           string          `json:"id"`
	Created      json.RawMessage `json:"created_at"`
	RoomURL      json.RawMessage `json:"room_url"`
	Status       string          `json:"status"`
	Detail       string          `json:"detail"`
	Joined       json.RawMessage `json:"joined_at"`
	Left         json.RawMessage `json:"left_at"`
	Participants []struct {
		ID    string `json:"id"`
		Jitsi string `json:"jitsi_id"`
		Name  string `json:"display_name"`
		Bind  string `json:"bind"`
	} `json:"participants"`
	Music    json.RawMessage `json:"music"`
	Segments []struct {
		ID            string `json:"id"`
		ParticipantID string `json:"participant_id"`
		Started       string `json:"started_at"`
		Ended         string `json:"ended_at"`
		Bytes         int64  `json:"bytes"`
	} `json:"segments"`
	Utterances []struct {
		ID            string          `json:"id"`
		ParticipantID string          `json:"participant_id"`
		Text          json.RawMessage `json:"text"`
		Confidence    json.RawMessage `json:"confidence"`
		Started       json.RawMessage `json:"started_at"`
		Ended         json.RawMessage `json:"ended_at"`
	} `json:"utterances"`
}

type timeMark struct {
	at       time.Time
	gameTime string
}

type recapRow struct {
	ID      uuid.UUID       `json:"id"`
	Text    string          `json:"text"`
	Images  json.RawMessage `json:"images"`
	Created isoTime         `json:"created_at"`
}

func moment(raw string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, raw)
	return t
}

// gameTimeAt — последняя метка, чьё реальное время не позже начала реплики.
func gameTimeAt(marks []timeMark, spoken time.Time) *string {
	var chosen *string
	for i := range marks {
		if marks[i].at.After(spoken) {
			break
		}
		chosen = &marks[i].gameTime
	}
	return chosen
}

// boundCharacter — персонаж, за которым закреплён голос ("character:<id>").
func boundCharacter(bind string) (uuid.UUID, bool) {
	kind, value, _ := strings.Cut(bind, ":")
	if kind != "character" {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(value)
	return id, err == nil
}

func bindLabel(bind string, names map[uuid.UUID]string) string {
	kind, value, _ := strings.Cut(bind, ":")
	switch kind {
	case "master":
		return "Мастер"
	case "observer":
		return "Наблюдатель " + value
	}
	if id, ok := boundCharacter(bind); ok {
		return names[id]
	}
	return ""
}

// recordedRuns — заходы бота по играм, старые первыми.
func (s *Server) recordedRuns(ctx context.Context, sessions []uuid.UUID) (map[string][]recordedRun, error) {
	query := url.Values{}
	for _, id := range sessions {
		query.Add("session", id.String())
	}
	_, raw, err := s.Transcript.call(ctx, http.MethodGet, "/runs", query)
	if err != nil {
		return nil, err
	}
	var recorded map[string][]recordedRun
	return recorded, json.Unmarshal(raw, &recorded)
}

// tableViews — записи игр так, как их видит мастер: с именами персонажей и игровым временем.
func (s *Server) tableViews(ctx context.Context, sessions []uuid.UUID) (map[uuid.UUID][]any, error) {
	views := map[uuid.UUID][]any{}
	if len(sessions) == 0 {
		return views, nil
	}
	recorded, err := s.recordedRuns(ctx, sessions)
	if err != nil {
		return nil, err
	}
	var runIDs []uuid.UUID
	var all []recordedRun
	for _, runs := range recorded {
		all = append(all, runs...)
		for _, run := range runs {
			if id, err := uuid.Parse(run.ID); err == nil {
				runIDs = append(runIDs, id)
			}
		}
	}
	names, err := s.characterNames(ctx, all)
	if err != nil {
		return nil, err
	}
	recaps := map[uuid.UUID]recapRow{}
	if len(runIDs) > 0 {
		rows, err := s.DB.Query(ctx, `SELECT id, run_id, text, images::text, created_at FROM table_recap
			WHERE run_id = ANY($1) ORDER BY created_at ASC`, runIDs)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var rec recapRow
			var run uuid.UUID
			var images string
			var created time.Time
			if err := rows.Scan(&rec.ID, &run, &rec.Text, &images, &created); err != nil {
				rows.Close()
				return nil, err
			}
			rec.Images, rec.Created = json.RawMessage(images), isoTime(created)
			if !rawTruthy(rec.Images) {
				rec.Images = json.RawMessage("[]")
			}
			recaps[run] = rec // остаётся последний
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	for session, runs := range recorded {
		sid, err := uuid.Parse(session)
		if err != nil {
			return nil, err
		}
		marks, err := s.timeMarks(ctx, sid)
		if err != nil {
			return nil, err
		}
		list := make([]any, 0, len(runs))
		for _, run := range runs {
			list = append(list, runView(run, marks, names, recaps))
		}
		views[sid] = list
	}
	return views, nil
}

func (s *Server) timeMarks(ctx context.Context, session uuid.UUID) ([]timeMark, error) {
	rows, err := s.DB.Query(ctx, `SELECT real_at, game_time FROM game_time_mark WHERE session_id = $1 ORDER BY real_at ASC`, session)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (timeMark, error) {
		var m timeMark
		err := row.Scan(&m.at, &m.gameTime)
		return m, err
	})
}

type personStats struct {
	ParticipantID string  `json:"participant_id"`
	DisplayName   string  `json:"display_name"`
	Bytes         int64   `json:"bytes"`
	Seconds       float64 `json:"seconds"`
}

// recordingStats — сколько записано: всего байт и по каждому человеку.
func recordingStats(run recordedRun) ([]*personStats, int64) {
	people := make([]*personStats, 0, len(run.Participants))
	byID := map[string]*personStats{}
	for _, p := range run.Participants {
		name := p.Name
		if name == "" {
			name = p.Jitsi
		}
		if known, ok := byID[p.ID]; ok {
			known.DisplayName = name
			continue
		}
		stat := &personStats{ParticipantID: p.ID, DisplayName: name}
		people = append(people, stat)
		byID[p.ID] = stat
	}
	for _, seg := range run.Segments {
		if person := byID[seg.ParticipantID]; person != nil {
			person.Bytes += seg.Bytes
			person.Seconds += max(moment(seg.Ended).Sub(moment(seg.Started)).Seconds(), 0)
		}
	}
	var total int64
	for _, p := range people {
		total += p.Bytes
	}
	return people, total
}

func runView(run recordedRun, marks []timeMark, names map[uuid.UUID]string, recaps map[uuid.UUID]recapRow) any {
	label, ok := runLabels[run.Status]
	if !ok {
		label = run.Status
	}
	people, total := recordingStats(run)
	type participant struct {
		ID        string `json:"id"`
		Jitsi     string `json:"jitsi_id"`
		Name      string `json:"display_name"`
		Bind      string `json:"bind"`
		BindLabel string `json:"bind_label"`
	}
	participants := make([]participant, 0, len(run.Participants))
	for _, p := range run.Participants {
		participants = append(participants, participant{p.ID, p.Jitsi, p.Name, p.Bind, bindLabel(p.Bind, names)})
	}
	type utterance struct {
		ID            string          `json:"id"`
		ParticipantID string          `json:"participant_id"`
		Text          json.RawMessage `json:"text"`
		Confidence    json.RawMessage `json:"confidence"`
		RealStarted   json.RawMessage `json:"real_started_at"`
		RealEnded     json.RawMessage `json:"real_ended_at"`
		GameTime      *string         `json:"game_time"`
	}
	utterances := make([]utterance, 0, len(run.Utterances))
	for _, u := range run.Utterances {
		var started string
		_ = json.Unmarshal(u.Started, &started)
		utterances = append(utterances, utterance{u.ID, u.ParticipantID, rawOrNull(u.Text), rawOrNull(u.Confidence),
			rawOrNull(u.Started), rawOrNull(u.Ended), gameTimeAt(marks, moment(started))})
	}
	var recap *recapRow
	if id, err := uuid.Parse(run.ID); err == nil {
		if rec, ok := recaps[id]; ok {
			recap = &rec
		}
	}
	return struct {
		ID           string          `json:"id"`
		Created      json.RawMessage `json:"created_at"`
		RoomURL      json.RawMessage `json:"room_url"`
		Status       string          `json:"status"`
		Label        string          `json:"status_label"`
		Detail       *string         `json:"status_detail"`
		Stats        any             `json:"stats"`
		Joined       json.RawMessage `json:"joined_at"`
		Left         json.RawMessage `json:"left_at"`
		Participants []participant   `json:"participants"`
		Utterances   []utterance     `json:"utterances"`
		Music        json.RawMessage `json:"music"`
		Recap        *recapRow       `json:"recap"`
	}{run.ID, rawOrNull(run.Created), rawOrNull(run.RoomURL), run.Status, label, orNil(run.Detail),
		map[string]any{"bytes": total, "participants": people}, rawOrNull(run.Joined), rawOrNull(run.Left),
		participants, utterances, rawOrNull(run.Music), recap}
}

func (s *Server) tableRuns(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "session_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	var master *uuid.UUID
	err = s.DB.QueryRow(r.Context(), `SELECT master_id FROM game_session WHERE id = $1`, id).Scan(&master)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		err = failure{status: http.StatusNotFound, detail: "Сессия не найдена"}
	case err != nil:
	case (master == nil || *master != u.ID) && !u.IsAdmin:
		err = failure{status: http.StatusForbidden, detail: "Только мастер этой сессии"}
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	views, err := s.tableViews(r.Context(), []uuid.UUID{id})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	list := views[id]
	if list == nil {
		list = []any{}
	}
	s.answer(w, r, list, nil)
}

func (s *Server) tableArchive(w http.ResponseWriter, r *http.Request) {
	_, sc, err := s.ScenarioRead(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	rows, err := s.DB.Query(r.Context(), `SELECT id, name, created_at FROM game_session
		WHERE scenario_id = $1 OR launched_scenario_id = $1 ORDER BY created_at ASC`, sc.ID)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	type approach struct {
		ID      uuid.UUID `json:"id"`
		Name    *string   `json:"name"`
		Created *isoTime  `json:"created_at"`
		Runs    []any     `json:"runs"`
	}
	approaches, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (approach, error) {
		var a approach
		var created *time.Time
		err := row.Scan(&a.ID, &a.Name, &created)
		a.Created = isoOrNil(created)
		return a, err
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ids := make([]uuid.UUID, len(approaches))
	for i, a := range approaches {
		ids[i] = a.ID
	}
	views, err := s.tableViews(r.Context(), ids)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	for i := range approaches {
		approaches[i].Runs = views[approaches[i].ID]
		if approaches[i].Runs == nil {
			approaches[i].Runs = []any{}
		}
	}
	s.answer(w, r, map[string]any{"approaches": orEmpty(approaches)}, nil)
}
