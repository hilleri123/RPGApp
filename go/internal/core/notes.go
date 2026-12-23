package core

import (
	"context"
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Заметки сценария — /scenarios/{id}/notes (app/routes/notes.py).

type noteOut struct {
	Name                      string      `json:"name"`
	Text                      *string     `json:"text"`
	AllowedCharacterShownJSON []uuid.UUID `json:"allowed_character_shown_json"`
	IconURL                   *string     `json:"icon_url"`
	ImgURL                    *string     `json:"img_url"`
	Tags                      []string    `json:"tags"`
	IsChecked                 bool        `json:"is_checked"`
	OwnerUserID               *uuid.UUID  `json:"owner_user_id"`
	OwnerRole                 *string     `json:"owner_role"`
	ParentNoteID              *uuid.UUID  `json:"parent_note_id"`
	SortOrder                 int         `json:"sort_order"`
	CardVersion               *string     `json:"card_version"`
	ID                        uuid.UUID   `json:"id"`
	CharacterShown            []uuid.UUID `json:"character_shown"`
	SourceEntityID            *uuid.UUID  `json:"source_entity_id"`
}

const noteColumns = `id, name, text, allowed_character_shown_json, icon_url, img_url, tags, owner_user_id,
	owner_role, parent_note_id, coalesce(sort_order, 0), source_entity_id`

func scanNote(row pgx.Row) (noteOut, error) {
	var n noteOut
	err := row.Scan(&n.ID, &n.Name, &n.Text, &n.AllowedCharacterShownJSON, &n.IconURL, &n.ImgURL, &n.Tags,
		&n.OwnerUserID, &n.OwnerRole, &n.ParentNoteID, &n.SortOrder, &n.SourceEntityID)
	n.IconURL, n.ImgURL = httpURL(n.IconURL), httpURL(n.ImgURL)
	return n, err
}

var noteNotFound = failure{status: http.StatusNotFound, detail: "Заметка не найдена"}

func (s *Server) note(ctx context.Context, q querier, scenario, id uuid.UUID) (noteOut, error) {
	n, err := scanNote(q.QueryRow(ctx, `SELECT `+noteColumns+` FROM note WHERE scenario_id = $1 AND id = $2`, scenario, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return n, noteNotFound
	}
	return n, err
}

// stamp ставит версию карточки — отпечаток всего остального.
func (n noteOut) stamp() (noteOut, error) {
	n.CardVersion = nil
	v, err := fingerprint(n)
	n.CardVersion = &v
	return n, err
}

func (s *Server) noteRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /scenarios/{scenario_id}/notes", s.listNotes)
	mux.HandleFunc("GET /scenarios/{scenario_id}/notes/{note_id}", s.getNote)
	mux.HandleFunc("POST /scenarios/{scenario_id}/notes", s.createNote)
	mux.HandleFunc("PUT /scenarios/{scenario_id}/notes/{note_id}", s.updateNote)
	mux.HandleFunc("DELETE /scenarios/{scenario_id}/notes/{note_id}", s.deleteNote)
}

func (s *Server) listNotes(w http.ResponseWriter, r *http.Request) {
	_, sc, err := s.ScenarioRead(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	rows, err := s.DB.Query(r.Context(), `SELECT `+noteColumns+` FROM note WHERE scenario_id = $1`, sc.ID)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (noteOut, error) { return scanNote(row) })
	if out == nil {
		out = []noteOut{}
	}
	s.answer(w, r, out, err)
}

func (s *Server) getNote(w http.ResponseWriter, r *http.Request) {
	_, sc, err := s.ScenarioRead(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "note_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	n, err := s.note(r.Context(), s.DB, sc.ID, id)
	if err == nil {
		n, err = n.stamp()
	}
	s.answer(w, r, n, err)
}

// noteInput — поля заметки из тела. На создании и правке name обязателен (NoteCreate).
type noteInput struct {
	body *Body
	n    noteOut
}

func readNote(r *http.Request) (noteInput, error) {
	b, err := ReadBody(r)
	if err != nil {
		return noteInput{}, err
	}
	in := readNoteFields(b)
	return in, b.Err()
}

// readNoteFields — поля NoteCreate; ошибки копятся в b.
func readNoteFields(b *Body) noteInput {
	b.Required("name")
	var in noteInput
	in.body = b
	if name := b.Str("name", false); name != nil {
		in.n.Name = *name
	}
	in.n.Text = b.Str("text", true)
	in.n.AllowedCharacterShownJSON = b.UUIDs("allowed_character_shown_json")
	in.n.IconURL = b.URL("icon_url")
	in.n.ImgURL = b.URL("img_url")
	in.n.Tags = b.Strs("tags")
	b.Bool("is_checked", false)
	in.n.OwnerUserID = b.UUID("owner_user_id")
	in.n.OwnerRole = b.Choice("owner_role", "master", "player")
	in.n.ParentNoteID = b.UUID("parent_note_id")
	in.n.SortOrder = b.Int("sort_order", 0)
	return in
}

// validParent — родитель есть в этом же сценарии и заметка не становится потомком самой себя.
func validParent(ctx context.Context, tx pgx.Tx, scenario uuid.UUID, self *uuid.UUID, parent *uuid.UUID) error {
	if parent == nil {
		return nil
	}
	// Python сравнивает тут строку с UUID, и проверка «сама себе родитель» у него не срабатывает:
	// такую заметку ловит обход предков ниже, с его текстом. Отвечаем так же.
	cursor, seen := parent, map[uuid.UUID]bool{}
	for first := true; cursor != nil; first = false {
		var next *uuid.UUID
		err := tx.QueryRow(ctx, `SELECT parent_note_id FROM note WHERE id = $1 AND scenario_id = $2`, *cursor, scenario).Scan(&next)
		if errors.Is(err, pgx.ErrNoRows) {
			if first {
				return failure{status: http.StatusBadRequest, detail: "Родительская заметка не найдена"}
			}
			return nil
		}
		if err != nil {
			return err
		}
		if self == nil {
			return nil
		}
		if *cursor == *self {
			return failure{status: http.StatusBadRequest, detail: "Нельзя сделать заметку потомком самой себя"}
		}
		if seen[*cursor] {
			return nil
		}
		seen[*cursor] = true
		cursor = next
	}
	return nil
}

func (s *Server) createNote(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	in, err := readNote(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	out, err := inTx(ctx, s, func(tx pgx.Tx) (noteOut, error) {
		if err := validParent(ctx, tx, e.Scenario.ID, nil, in.n.ParentNoteID); err != nil {
			return noteOut{}, err
		}
		tags, err := NewTags(ctx, tx, r, e.Scenario.ID, in.n.Tags)
		if err != nil {
			return noteOut{}, err
		}
		id := uuid.New()
		_, err = tx.Exec(ctx, `
			INSERT INTO note (id, scenario_id, name, text, allowed_character_shown_json, icon_url, img_url, tags,
				owner_user_id, owner_role, parent_note_id, sort_order)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
			id, e.Scenario.ID, in.n.Name, in.n.Text, jsonOrNull(in.n.AllowedCharacterShownJSON), in.n.IconURL,
			in.n.ImgURL, jsonOrNull(tags), in.n.OwnerUserID, in.n.OwnerRole, in.n.ParentNoteID, in.n.SortOrder)
		if err != nil {
			return noteOut{}, err
		}
		if err := TouchEdited(ctx, tx, e.Scenario.ID); err != nil {
			return noteOut{}, err
		}
		return s.note(ctx, tx, e.Scenario.ID, id)
	})
	e.Release()
	if err == nil && e.Scenario.IsSnapshot {
		s.Changed(ctx, e.Scenario.ID, []string{"notes"}, nil)
	}
	s.answer(w, r, out, err)
}

func (s *Server) updateNote(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "note_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	in, err := readNote(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b := in.body
	expected := b.Str("card_version", true)
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	out, err := inTx(ctx, s, func(tx pgx.Tx) (noteOut, error) {
		cur, err := s.note(ctx, tx, e.Scenario.ID, id)
		if err != nil {
			return cur, err
		}
		if err := checkCard(cur, expected); err != nil {
			return cur, err
		}
		// Меняются только присланные поля.
		next := cur
		next.Name = in.n.Name
		if b.Has("text") {
			next.Text = in.n.Text
		}
		if b.Has("allowed_character_shown_json") {
			next.AllowedCharacterShownJSON = in.n.AllowedCharacterShownJSON
		}
		if b.Has("icon_url") {
			next.IconURL = in.n.IconURL
		}
		if b.Has("img_url") {
			next.ImgURL = in.n.ImgURL
		}
		if b.Has("tags") {
			next.Tags = in.n.Tags
		}
		if b.Has("owner_user_id") {
			next.OwnerUserID = in.n.OwnerUserID
		}
		if b.Has("owner_role") {
			next.OwnerRole = in.n.OwnerRole
		}
		if b.Has("parent_note_id") {
			next.ParentNoteID = in.n.ParentNoteID
		}
		if b.Has("sort_order") {
			next.SortOrder = in.n.SortOrder
		}
		if b.Has("parent_note_id") || next.ParentNoteID != nil {
			if err := validParent(ctx, tx, e.Scenario.ID, &id, next.ParentNoteID); err != nil {
				return cur, err
			}
		}
		_, err = tx.Exec(ctx, `
			UPDATE note SET name = $3, text = $4, allowed_character_shown_json = $5, icon_url = $6, img_url = $7,
				tags = $8, owner_user_id = $9, owner_role = $10, parent_note_id = $11, sort_order = $12
			WHERE scenario_id = $1 AND id = $2`,
			e.Scenario.ID, id, next.Name, next.Text, jsonOrNull(next.AllowedCharacterShownJSON), next.IconURL,
			next.ImgURL, jsonOrNull(next.Tags), next.OwnerUserID, next.OwnerRole, next.ParentNoteID, next.SortOrder)
		if err != nil {
			return cur, err
		}
		if err := TouchEdited(ctx, tx, e.Scenario.ID); err != nil {
			return cur, err
		}
		fresh, err := s.note(ctx, tx, e.Scenario.ID, id)
		if err != nil {
			return fresh, err
		}
		return fresh.stamp()
	})
	e.Release()
	if err == nil && e.Scenario.IsSnapshot {
		s.Changed(ctx, e.Scenario.ID, []string{"notes"}, nil)
	}
	s.answer(w, r, out, err)
}

func (s *Server) deleteNote(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "note_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	_, err = inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) {
		cur, err := s.note(ctx, tx, e.Scenario.ID, id)
		if err != nil {
			return struct{}{}, err
		}
		if err := launchedDeletable(e.Scenario, cur.SourceEntityID); err != nil {
			return struct{}{}, err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM note WHERE scenario_id = $1 AND id = $2`, e.Scenario.ID, id); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, TouchEdited(ctx, tx, e.Scenario.ID)
	})
	e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if e.Scenario.IsSnapshot {
		s.Changed(ctx, e.Scenario.ID, []string{"notes"}, nil)
	}
	w.WriteHeader(http.StatusNoContent)
}
