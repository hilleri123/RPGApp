package core

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Комментарии мастера в API по токену: задания помощнику. Помощник отвечает или закрывает
// комментарий со ссылками на сделанные объекты (services/todo_links.py).

var (
	commentNotFound = failure{status: http.StatusNotFound, detail: "Комментарий не найден"}
	noScreenshot    = failure{status: http.StatusNotFound, detail: "У комментария нет снимка"}
	priorityRank    = map[string]int{"high": 0, "medium": 1, "low": 2}
)

type apiCommentAbout struct {
	Kind string     `json:"kind"`
	ID   *uuid.UUID `json:"id"`
	Name *string    `json:"name"`
}

type apiCommentOut struct {
	ID            uuid.UUID       `json:"id"`
	Text          string          `json:"text"`
	Note          *string         `json:"note"`
	Priority      string          `json:"priority"`
	About         apiCommentAbout `json:"about"`
	PageURL       *string         `json:"page_url"`
	ScreenshotURL *string         `json:"screenshot_url"`
	Answer        *string         `json:"answer"`
	IsDone        bool            `json:"is_done"`
	DoneBy        *string         `json:"done_by"`
	DoneAt        *pyTime         `json:"done_at"`
	CreatedAt     pyTime          `json:"created_at"`
	Links         []todoLinkOut   `json:"links"`
}

// externalComments — todo_links.external: комментарий для помощника.
func externalComments(ctx context.Context, q querier, todos []todoOut) ([]apiCommentOut, error) {
	if err := withTodoLinks(ctx, q, todos); err != nil {
		return nil, err
	}
	out := make([]apiCommentOut, len(todos))
	for i, t := range todos {
		kind := t.ElementType
		for _, k := range apiKinds {
			if k.todo == t.ElementType {
				kind = k.name
				break
			}
		}
		out[i] = apiCommentOut{ID: t.ID, Text: t.Text, Note: t.Note, Priority: t.Priority,
			About:   apiCommentAbout{Kind: kind, ID: t.ElementID, Name: t.ElementName},
			PageURL: t.PageURL, ScreenshotURL: t.ScreenshotURL, Answer: t.Answer, IsDone: t.IsDone,
			DoneBy: t.DoneBy, DoneAt: t.DoneAt, CreatedAt: t.CreatedAt, Links: orEmpty(t.Links)}
	}
	return out, nil
}

func (s *Server) apiComments(w http.ResponseWriter, r *http.Request) {
	c, err := s.apiWho(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	in := apiInput{r: r}
	scenario := in.id("scenario_id")
	done := in.queryBool("done")
	if err := in.err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if err := c.need("comments"); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	if _, err := s.apiScenario(ctx, c, scenario, false); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	rows, err := s.DB.Query(ctx, `SELECT `+todoColumns+` FROM scenario_todo
		WHERE scenario_id = $1 AND is_done IS `+map[bool]string{true: "true", false: "false"}[done]+` ORDER BY created_at`, scenario)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	todos, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (todoOut, error) { return scanTodo(row) })
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	slices.SortStableFunc(todos, func(a, b todoOut) int { return priorityRank[a.Priority] - priorityRank[b.Priority] })
	out, err := externalComments(ctx, s.DB, todos)
	s.answer(w, r, orEmpty(out), err)
}

// apiComment — комментарий сценария под блокировкой строки.
func apiComment(ctx context.Context, q querier, scenario, id uuid.UUID) (todoOut, error) {
	t, err := scanTodo(q.QueryRow(ctx, `SELECT `+todoColumns+` FROM scenario_todo WHERE id = $1 AND scenario_id = $2
		FOR UPDATE`, id, scenario))
	if errors.Is(err, pgx.ErrNoRows) {
		return t, commentNotFound
	}
	return t, err
}

func (s *Server) apiCommentScreenshot(w http.ResponseWriter, r *http.Request) {
	c, err := s.apiWho(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	in := apiInput{r: r}
	scenario := in.id("scenario_id")
	id := in.id("comment_id")
	if err := in.err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if err := c.need("comments"); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	if _, err := s.apiScenario(ctx, c, scenario, false); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	t, err := apiComment(ctx, s.DB, scenario, id)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	path := s.Media.pathOf(deref(t.ScreenshotURL))
	info, err := os.Stat(path)
	if path == "" || err != nil || !info.Mode().IsRegular() {
		s.answer(w, r, nil, noScreenshot)
		return
	}
	file, err := os.Open(path)
	if err != nil {
		s.answer(w, r, nil, noScreenshot)
		return
	}
	defer file.Close()
	http.ServeContent(w, r, filepath.Base(path), info.ModTime(), file)
}

// pathOf — _path_from_url у Python: файл на диске по адресу, только внутри /media.
func (m *Media) pathOf(url string) string {
	url, _, _ = strings.Cut(url, "?")
	url, _, _ = strings.Cut(url, "#")
	marker := m.URLPrefix + "/"
	i := strings.Index(url, marker)
	if url == "" || i < 0 {
		return ""
	}
	root, err := filepath.Abs(m.Root)
	if err != nil {
		return ""
	}
	path := filepath.Clean(filepath.Join(root, filepath.FromSlash(url[i+len(marker):])))
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	if realRoot, err := filepath.EvalSymlinks(root); err == nil {
		root = realRoot
	}
	if path == root || !strings.HasPrefix(path, root+string(filepath.Separator)) {
		return ""
	}
	return path
}

// commentBody — тело Answer (answer обязателен) или Done (answer и links по умолчанию пустые).
func (in *apiInput) commentBody(body apiBody, done bool) (answer string, links []struct {
	kind string
	id   uuid.UUID
}) {
	b := in.model(body)
	if b == nil {
		return
	}
	if !done {
		b.Required("answer")
	}
	if s := b.Str("answer", false); s != nil {
		n := utf8.RuneCountInString(*s)
		switch {
		case !done && n < 1:
			b.bad("answer", "string_too_short", "String should have at least 1 character")
		case n > 4000:
			b.bad("answer", "string_too_long", "String should have at most 4000 characters")
		default:
			answer = *s
		}
	}
	if done && b.Has("links") {
		if b.Raw("links") == nil {
			b.bad("links", "list_type", "Input should be a valid list")
		}
		for _, sub := range b.AttrObjects("links") {
			sub.Required("kind")
			kind := sub.Literal("kind", apiKindNames, false)
			sub.Required("id")
			var id *uuid.UUID
			if raw, ok := sub.fields["id"]; ok {
				if isNull(raw) {
					sub.bad("id", "uuid_type", "UUID input should be a string, bytes or UUID object")
				} else {
					id = sub.UUID("id")
				}
			}
			if kind != nil && id != nil {
				links = append(links, struct {
					kind string
					id   uuid.UUID
				}{*kind, *id})
			}
		}
	}
	in.body(b, nil)
	return
}

func (s *Server) apiCommentAnswer(w http.ResponseWriter, r *http.Request) {
	s.apiCommentWrite(w, r, false)
}

func (s *Server) apiCommentDone(w http.ResponseWriter, r *http.Request) {
	s.apiCommentWrite(w, r, true)
}

func (s *Server) apiCommentWrite(w http.ResponseWriter, r *http.Request, done bool) {
	body, err := readAPIBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	c, err := s.apiWho(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	in := apiInput{r: r}
	scenario := in.id("scenario_id")
	id := in.id("comment_id")
	answer, links := in.commentBody(body, done)
	if err := in.err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if err := c.need("comments"); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	if _, err := s.apiScenario(ctx, c, scenario, true); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := inTx(ctx, s, func(tx pgx.Tx) (apiCommentOut, error) {
		t, err := apiComment(ctx, tx, scenario, id)
		if err != nil {
			return apiCommentOut{}, err
		}
		now := time.Now().UTC()
		action := "comment_answer"
		if !done {
			if _, err := tx.Exec(ctx, `UPDATE scenario_todo SET answer = $2, updated_at = $3 WHERE id = $1`,
				id, pyStrip(answer), now); err != nil {
				return apiCommentOut{}, err
			}
		} else {
			action = "comment_done"
			type link struct {
				kind string
				id   uuid.UUID
			}
			var wanted []link
			for _, l := range links {
				if !slices.Contains(wanted, link{l.kind, l.id}) {
					wanted = append(wanted, link{l.kind, l.id})
				}
			}
			for _, l := range wanted {
				k := apiKindOf(l.kind)
				var found bool
				if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+k.table+` WHERE id = $1 AND `+k.scope("$2")+`)`,
					l.id, scenario).Scan(&found); err != nil {
					return apiCommentOut{}, err
				}
				if !found {
					return apiCommentOut{}, unprocessable("Нет такого объекта в сценарии: " + l.kind + " " + l.id.String())
				}
			}
			if _, err := tx.Exec(ctx, `DELETE FROM scenario_todo_link WHERE todo_id = $1`, id); err != nil {
				return apiCommentOut{}, err
			}
			for _, l := range wanted {
				// Своё время у каждой ссылки, как default у Python: по нему ссылки идут по порядку.
				if _, err := tx.Exec(ctx, `INSERT INTO scenario_todo_link (id, todo_id, entity_kind, entity_id, created_at)
					VALUES ($1, $2, $3, $4, clock_timestamp())`, uuid.New(), id, l.kind, l.id); err != nil {
					return apiCommentOut{}, err
				}
			}
			text := t.Answer
			if a := pyStrip(answer); a != "" {
				text = &a
			}
			if _, err := tx.Exec(ctx, `UPDATE scenario_todo SET answer = $2, is_done = true, done_at = $3, done_by = $4,
				updated_at = $3 WHERE id = $1`, id, text, now, c.name); err != nil {
				return apiCommentOut{}, err
			}
		}
		if err := TouchEdited(ctx, tx, scenario); err != nil {
			return apiCommentOut{}, err
		}
		name := string([]rune(t.Text)[:min(80, utf8.RuneCountInString(t.Text))])
		if err := apiJournal(ctx, tx, c, scenario, "comments", id, &name, action, nil, nil); err != nil {
			return apiCommentOut{}, err
		}
		fresh, err := scanTodo(tx.QueryRow(ctx, `SELECT `+todoColumns+` FROM scenario_todo WHERE id = $1`, id))
		if err != nil {
			return apiCommentOut{}, err
		}
		list, err := externalComments(ctx, tx, []todoOut{fresh})
		if err != nil {
			return apiCommentOut{}, err
		}
		return list[0], nil
	})
	s.answer(w, r, out, err)
}
