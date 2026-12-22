package core

import (
	"context"
	"errors"
	"mime/multipart"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Комментарии мастера к сценарию — /scenarios/{id}/todos (app/routes/scenario_todo.py).
// Снимок экрана к комментарию пока принимает Python.

var (
	todoElementTypes = []string{"location", "scene", "npc", "item", "story_beat", "scene_exposure", "character",
		"map_polygon", "audio_track", "counter", "note", "scenario", "other"}
	todoPriorities = []string{"low", "medium", "high"}
)

// Объекты, на которые может ссылаться комментарий (KINDS в app/services/scenario_objects.py).
var todoLinkTables = map[string]string{
	"locations": "location", "npcs": "npc", "items": "game_item", "characters": "player_character",
	"notes": "note", "expositions": "scene_exposure",
}

type todoLinkOut struct {
	Kind       string     `json:"kind"`
	ID         uuid.UUID  `json:"id"`
	Name       string     `json:"name"`
	LocationID *uuid.UUID `json:"location_id"`
}

type todoOut struct {
	ID            uuid.UUID     `json:"id"`
	ScenarioID    uuid.UUID     `json:"scenario_id"`
	ElementType   string        `json:"element_type"`
	ElementID     *uuid.UUID    `json:"element_id"`
	ElementName   *string       `json:"element_name"`
	Text          string        `json:"text"`
	Note          *string       `json:"note"`
	Priority      string        `json:"priority"`
	IsDone        bool          `json:"is_done"`
	DoneAt        *pyTime       `json:"done_at"`
	CreatedAt     pyTime        `json:"created_at"`
	UpdatedAt     pyTime        `json:"updated_at"`
	PageURL       *string       `json:"page_url"`
	ScreenshotURL *string       `json:"screenshot_url"`
	Answer        *string       `json:"answer"`
	DoneBy        *string       `json:"done_by"`
	Links         []todoLinkOut `json:"links"`
}

const todoColumns = `id, scenario_id, element_type::text, element_id, element_name, text, note, priority::text, is_done,
	done_at, created_at, updated_at, page_url, screenshot_url, answer, done_by`

func scanTodo(row pgx.Row) (todoOut, error) {
	var t todoOut
	var done *time.Time
	var created, updated time.Time
	err := row.Scan(&t.ID, &t.ScenarioID, &t.ElementType, &t.ElementID, &t.ElementName, &t.Text, &t.Note, &t.Priority,
		&t.IsDone, &done, &created, &updated, &t.PageURL, &t.ScreenshotURL, &t.Answer, &t.DoneBy)
	if done != nil {
		d := pyTime(*done)
		t.DoneAt = &d
	}
	t.CreatedAt, t.UpdatedAt = pyTime(created), pyTime(updated)
	t.Links = []todoLinkOut{}
	return t, err
}

var todoNotFound = failure{status: http.StatusNotFound, detail: "Todo не найден"}

func (s *Server) todo(ctx context.Context, q querier, scenario, id uuid.UUID) (todoOut, error) {
	t, err := scanTodo(q.QueryRow(ctx, `SELECT `+todoColumns+` FROM scenario_todo WHERE id = $1 AND scenario_id = $2`, id, scenario))
	if errors.Is(err, pgx.ErrNoRows) {
		return t, todoNotFound
	}
	if err != nil {
		return t, err
	}
	out := []todoOut{t}
	err = withTodoLinks(ctx, q, out)
	return out[0], err
}

// withTodoLinks — ссылки на сделанные объекты с нынешними именами. Удалённые объекты пропадают.
func withTodoLinks(ctx context.Context, q querier, todos []todoOut) error {
	if len(todos) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, len(todos))
	at := map[uuid.UUID]int{}
	for i, t := range todos {
		ids[i], at[t.ID] = t.ID, i
	}
	rows, err := q.Query(ctx, `SELECT todo_id, entity_kind, entity_id FROM scenario_todo_link
		WHERE todo_id = ANY($1) ORDER BY created_at, id`, ids)
	if err != nil {
		return err
	}
	type link struct {
		todo, id uuid.UUID
		kind     string
	}
	links, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (link, error) {
		var l link
		return l, r.Scan(&l.todo, &l.kind, &l.id)
	})
	if err != nil {
		return err
	}
	byKind := map[string][]uuid.UUID{}
	for _, l := range links {
		if _, ok := todoLinkTables[l.kind]; ok {
			byKind[l.kind] = append(byKind[l.kind], l.id)
		}
	}
	type key struct {
		kind string
		id   uuid.UUID
	}
	names := map[key]string{}
	places := map[uuid.UUID]*uuid.UUID{}
	for kind, objects := range byKind {
		extra := `NULL::uuid`
		if kind == "expositions" { // заготовка сцены открывается внутри своей локации
			extra = `location_id`
		}
		rows, err := q.Query(ctx, `SELECT id, name, `+extra+` FROM `+todoLinkTables[kind]+` WHERE id = ANY($1)`, objects)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id uuid.UUID
			var name *string
			var place *uuid.UUID
			if err := rows.Scan(&id, &name, &place); err != nil {
				rows.Close()
				return err
			}
			if name != nil {
				names[key{kind, id}] = *name
			}
			if kind == "expositions" {
				places[id] = place
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}
	for _, l := range links {
		name, ok := names[key{l.kind, l.id}]
		if !ok {
			continue
		}
		i := at[l.todo]
		todos[i].Links = append(todos[i].Links, todoLinkOut{Kind: l.kind, ID: l.id, Name: name, LocationID: places[l.id]})
	}
	return nil
}

func (s *Server) todoRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /scenarios/{scenario_id}/todos", s.listTodos)
	mux.HandleFunc("POST /scenarios/{scenario_id}/todos", s.createTodo)
	mux.HandleFunc("GET /scenarios/{scenario_id}/todos/{todo_id}", s.getTodo)
	mux.HandleFunc("PATCH /scenarios/{scenario_id}/todos/{todo_id}", s.patchTodo)
	mux.HandleFunc("POST /scenarios/{scenario_id}/todos/{todo_id}/done", s.toggleTodo)
	mux.HandleFunc("DELETE /scenarios/{scenario_id}/todos/{todo_id}", s.deleteTodo)
	mux.HandleFunc("POST /scenarios/{scenario_id}/todos/{todo_id}/screenshot", s.todoScreenshot)
}

// query — параметры строки запроса с ошибками в духе FastAPI.
type query struct {
	r        *http.Request
	problems []problem
}

func (q *query) raw(name string) (string, bool) {
	v, ok := q.r.URL.Query()[name]
	if !ok || len(v) == 0 {
		return "", false
	}
	return v[len(v)-1], true
}

func (q *query) bad(name, kind, msg string) {
	q.problems = append(q.problems, problem{Type: kind, Loc: []any{"query", name}, Msg: msg})
}

func (q *query) Int(name string, fallback int) int {
	v, ok := q.raw(name)
	if !ok {
		return fallback
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		q.bad(name, "int_parsing", "Input should be a valid integer, unable to parse string as an integer")
		return fallback
	}
	return n
}

func (q *query) Choice(name string, options []string) *string {
	v, ok := q.raw(name)
	if !ok {
		return nil
	}
	if !slices.Contains(options, v) {
		q.bad(name, "enum", "Input should be "+strings.Join(options, ", "))
		return nil
	}
	return &v
}

func (q *query) UUID(name string) *uuid.UUID {
	v, ok := q.raw(name)
	if !ok {
		return nil
	}
	id, err := uuid.Parse(v)
	if err != nil {
		q.bad(name, "uuid_parsing", "Input should be a valid UUID")
		return nil
	}
	return &id
}

// Bool — как bool у pydantic: true/false, 1/0, yes/no, on/off, t/f, y/n.
func (q *query) Bool(name string) *bool {
	v, ok := q.raw(name)
	if !ok {
		return nil
	}
	switch strings.ToLower(v) {
	case "1", "true", "t", "yes", "y", "on":
		t := true
		return &t
	case "0", "false", "f", "no", "n", "off":
		f := false
		return &f
	}
	q.bad(name, "bool_parsing", "Input should be a valid boolean, unable to interpret input")
	return nil
}

func (q *query) Err() error {
	if len(q.problems) == 0 {
		return nil
	}
	return failure{status: http.StatusUnprocessableEntity, problems: q.problems}
}

func (s *Server) listTodos(w http.ResponseWriter, r *http.Request) {
	_, sc, err := s.ScenarioRead(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	q := &query{r: r}
	skip, limit := q.Int("skip", 0), q.Int("limit", 200)
	kind, element := q.Choice("element_type", todoElementTypes), q.UUID("element_id")
	done, priority := q.Bool("is_done"), q.Choice("priority", todoPriorities)
	if err := q.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	where, args := []string{"scenario_id = $1"}, []any{sc.ID}
	add := func(cond string, v any) {
		args = append(args, v)
		where = append(where, strings.ReplaceAll(cond, "?", "$"+strconv.Itoa(len(args))))
	}
	if kind != nil {
		add("element_type = ?::todoelementtype", *kind)
	}
	if element != nil {
		add("element_id = ?", *element)
	}
	if done != nil {
		add("is_done = ?", *done)
	}
	if priority != nil {
		add("priority = ?::todopriority", *priority)
	}
	// Порядок — по самим колонкам: priority в выборке уже текст, а сортировать надо как перечисление.
	// OFFSET и LIMIT с отрицательным числом Postgres не примет, у Python это тоже ошибка.
	args = append(args, skip, limit)
	sql := `SELECT ` + todoColumns + ` FROM scenario_todo WHERE ` + strings.Join(where, " AND ") +
		` ORDER BY scenario_todo.is_done, scenario_todo.priority DESC, scenario_todo.created_at OFFSET $` + strconv.Itoa(len(args)-1) + ` LIMIT $` + strconv.Itoa(len(args))
	ctx := r.Context()
	rows, err := s.DB.Query(ctx, sql, args...)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (todoOut, error) { return scanTodo(row) })
	if err == nil {
		err = withTodoLinks(ctx, s.DB, out)
	}
	if out == nil {
		out = []todoOut{}
	}
	s.answer(w, r, out, err)
}

func (s *Server) getTodo(w http.ResponseWriter, r *http.Request) {
	_, sc, err := s.ScenarioRead(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "todo_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	t, err := s.todo(r.Context(), s.DB, sc.ID, id)
	s.answer(w, r, t, err)
}

func (s *Server) createTodo(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := ReadBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b.Required("element_type")
	b.Required("text")
	kind := b.Enum("element_type", todoElementTypes, false)
	element, elementName := b.UUID("element_id"), b.Str("element_name", true)
	text, note := b.Str("text", false), b.Str("note", true)
	priority := b.Enum("priority", todoPriorities, false)
	page := b.Str("page_url", true)
	if page != nil && len([]rune(*page)) > 2000 {
		b.bad("page_url", "string_too_long", "String should have at most 2000 characters")
	}
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if priority == nil {
		medium := "medium"
		priority = &medium
	}
	ctx := r.Context()
	out, err := inTx(ctx, s, func(tx pgx.Tx) (todoOut, error) {
		id := uuid.New()
		if _, err := tx.Exec(ctx, `INSERT INTO scenario_todo (id, scenario_id, element_type, element_id, element_name,
			text, note, priority, is_done, created_at, updated_at, author_id, page_url)
			VALUES ($1, $2, $3::todoelementtype, $4, $5, $6, $7, $8::todopriority, false, now(), now(), $9, $10)`,
			id, e.Scenario.ID, *kind, element, elementName, *text, note, *priority, e.User.ID, page); err != nil {
			return todoOut{}, err
		}
		if err := TouchEdited(ctx, tx, e.Scenario.ID); err != nil {
			return todoOut{}, err
		}
		return s.todo(ctx, tx, e.Scenario.ID, id)
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	write(w, http.StatusCreated, out)
}

func (s *Server) patchTodo(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "todo_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := ReadBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	kind := b.Enum("element_type", todoElementTypes, true)
	element, elementName := b.UUID("element_id"), b.Str("element_name", true)
	text, note := b.Str("text", true), b.Str("note", true)
	priority := b.Enum("priority", todoPriorities, true)
	var done *bool
	if b.Has("is_done") {
		if raw := b.fields["is_done"]; !isNull(raw) {
			v := b.Bool("is_done", false)
			done = &v
		}
	}
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	out, err := inTx(ctx, s, func(tx pgx.Tx) (todoOut, error) {
		cur, err := s.todo(ctx, tx, e.Scenario.ID, id)
		if err != nil {
			return cur, err
		}
		set, args := []string{}, []any{id}
		put := func(column string, v any) {
			args = append(args, v)
			set = append(set, column+" = $"+strconv.Itoa(len(args)))
		}
		if b.Has("element_type") {
			put("element_type", kind)
			set[len(set)-1] += "::todoelementtype"
		}
		if b.Has("element_id") {
			put("element_id", element)
		}
		if b.Has("element_name") {
			put("element_name", elementName)
		}
		if b.Has("text") {
			put("text", text)
		}
		if b.Has("note") {
			put("note", note)
		}
		if b.Has("priority") {
			put("priority", priority)
			set[len(set)-1] += "::todopriority"
		}
		if b.Has("is_done") {
			put("is_done", done)
		}
		switch {
		case done != nil && *done && !cur.IsDone: // отметили сделанным — запоминаем когда и кто
			set = append(set, "done_at = now()")
			put("done_by", e.User.FullName)
		case done != nil && !*done:
			set = append(set, "done_at = NULL", "done_by = NULL")
		}
		if len(set) == 0 {
			return cur, nil
		}
		set = append(set, "updated_at = now()")
		if _, err := tx.Exec(ctx, `UPDATE scenario_todo SET `+strings.Join(set, ", ")+` WHERE id = $1`, args...); err != nil {
			return cur, err
		}
		if err := TouchEdited(ctx, tx, e.Scenario.ID); err != nil {
			return cur, err
		}
		return s.todo(ctx, tx, e.Scenario.ID, id)
	})
	s.answer(w, r, out, err)
}

func (s *Server) toggleTodo(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "todo_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	out, err := inTx(ctx, s, func(tx pgx.Tx) (todoOut, error) {
		cur, err := s.todo(ctx, tx, e.Scenario.ID, id)
		if err != nil {
			return cur, err
		}
		if cur.IsDone {
			_, err = tx.Exec(ctx, `UPDATE scenario_todo SET is_done = false, done_at = NULL, done_by = NULL,
				updated_at = now() WHERE id = $1`, id)
		} else {
			_, err = tx.Exec(ctx, `UPDATE scenario_todo SET is_done = true, done_at = now(), done_by = $2,
				updated_at = now() WHERE id = $1`, id, e.User.FullName)
		}
		if err != nil {
			return cur, err
		}
		if err := TouchEdited(ctx, tx, e.Scenario.ID); err != nil {
			return cur, err
		}
		return s.todo(ctx, tx, e.Scenario.ID, id)
	})
	s.answer(w, r, out, err)
}

func (s *Server) deleteTodo(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "todo_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	_, err = inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) {
		if _, err := s.todo(ctx, tx, e.Scenario.ID, id); err != nil {
			return struct{}{}, err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM scenario_todo WHERE id = $1`, id); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, TouchEdited(ctx, tx, e.Scenario.ID)
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) todoScreenshot(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "todo_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	var file *multipart.FileHeader
	if err := r.ParseMultipartForm(maxUpload); err == nil && r.MultipartForm != nil {
		if list := r.MultipartForm.File["file"]; len(list) > 0 {
			file = list[0]
		}
	} else if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		s.answer(w, r, nil, failure{status: http.StatusBadRequest, detail: "There was an error parsing the body"})
		return
	}
	if file == nil {
		s.answer(w, r, nil, failure{status: http.StatusUnprocessableEntity, problems: []problem{{
			Type: "missing", Loc: []any{"body", "file"}, Msg: "Field required"}}})
		return
	}
	ctx := r.Context()
	if _, err := s.todo(ctx, s.DB, e.Scenario.ID, id); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	url, err := s.savePicture(file, "todo/screenshot", id.String())
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := inTx(ctx, s, func(tx pgx.Tx) (todoOut, error) {
		if _, err := tx.Exec(ctx, `UPDATE scenario_todo SET screenshot_url = $2, updated_at = now() WHERE id = $1`, id, url); err != nil {
			return todoOut{}, err
		}
		if err := TouchEdited(ctx, tx, e.Scenario.ID); err != nil {
			return todoOut{}, err
		}
		return s.todo(ctx, tx, e.Scenario.ID, id)
	})
	s.answer(w, r, out, err)
}
