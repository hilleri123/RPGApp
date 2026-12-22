package core

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Наборы имён — app/routes/name_packs/routes.py. Наборы общие для всех мастеров, без правил.

type namePackOut struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
	Tags []string  `json:"tags"`
}

type nameEntryOut struct {
	ID          uuid.UUID `json:"id"`
	PackID      uuid.UUID `json:"pack_id"`
	Text        string    `json:"text"`
	PartKind    string    `json:"part_kind"`
	Tags        []string  `json:"tags"`
	Description *string   `json:"description"`
	SortOrder   int       `json:"sort_order"`
}

type nameGeneratorEntry struct {
	Name        string   `json:"name"`
	PartKind    string   `json:"part_kind"`
	Tags        []string `json:"tags"`
	Description string   `json:"description"`
	Source      string   `json:"source"`
}

var (
	namePackNotFound  = failure{status: http.StatusNotFound, detail: "Name pack not found"}
	nameEntryNotFound = failure{status: http.StatusNotFound, detail: "Entry not found"}
	// Порядок — как sorted() у Python в тексте ошибки.
	nameParts       = []string{"family", "full", "given", "nickname"}
	badNamePart     = errBadRequest("part_kind must be one of: ['family', 'full', 'given', 'nickname']")
	defaultNameTags = []string{"npc", "character"}
)

const namePackCols = `id, name, tags::text`
const nameEntryCols = `id, pack_id, text, part_kind, tags::text, description, sort_order`

func scanNamePack(row pgx.Row) (namePackOut, error) {
	var p namePackOut
	var tags string
	err := row.Scan(&p.ID, &p.Name, &tags)
	p.Tags = orEmpty(tagList(tags))
	if errors.Is(err, pgx.ErrNoRows) {
		err = namePackNotFound
	}
	return p, err
}

func scanNameEntry(row pgx.Row) (nameEntryOut, error) {
	var e nameEntryOut
	var tags string
	err := row.Scan(&e.ID, &e.PackID, &e.Text, &e.PartKind, &tags, &e.Description, &e.SortOrder)
	e.Tags = orEmpty(tagList(tags))
	if errors.Is(err, pgx.ErrNoRows) {
		err = nameEntryNotFound
	}
	return e, err
}

func namePart(v string) error {
	for _, p := range nameParts {
		if p == v {
			return nil
		}
	}
	return badNamePart
}

// pyLines — str.splitlines() без пустых и с обрезкой.
func pyLines(text string) []string {
	out := []string{}
	for _, line := range strings.FieldsFunc(text, func(r rune) bool {
		switch r {
		case '\n', '\r', '\v', '\f', '\x1c', '\x1d', '\x1e', '\u0085', '\u2028', '\u2029':
			return true
		}
		return false
	}) {
		if line = pyStrip(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}

func (s *Server) namePackRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /scenarios/{scenario_id}/name_generators/pack_entries", s.scenarioNameEntries)
	mux.HandleFunc("GET /name_packs", s.listNamePacks)
	mux.HandleFunc("POST /name_packs", s.createNamePack)
	mux.HandleFunc("GET /name_packs/{pack_id}", s.getNamePack)
	mux.HandleFunc("PATCH /name_packs/{pack_id}", s.updateNamePack)
	mux.HandleFunc("GET /name_packs/{pack_id}/entries", s.listNameEntries)
	mux.HandleFunc("POST /name_packs/{pack_id}/entries", s.createNameEntry)
	mux.HandleFunc("POST /name_packs/{pack_id}/entries/bulk", s.bulkNameEntries)
	mux.HandleFunc("PATCH /name_packs/{pack_id}/entries/{entry_id}", s.updateNameEntry)
	mux.HandleFunc("DELETE /name_packs/{pack_id}/entries/{entry_id}", s.deleteNameEntry)
	mux.HandleFunc("POST /scenarios/{scenario_id}/name_packs/{name_pack_id}", s.linkNamePack)
	mux.HandleFunc("DELETE /scenarios/{scenario_id}/name_packs/{name_pack_id}", s.unlinkNamePack)
}

func (s *Server) scenarioNameEntries(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u, err := s.Who(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	sc, err := s.scenarioFromPath(r)
	if err == nil {
		_, err = s.RequireScenario(ctx, u, sc, PermRead, true)
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	rows, err := s.DB.Query(ctx, `SELECT e.text, coalesce(nullif(e.part_kind, ''), 'full'), e.tags::text,
			coalesce(e.description, '')
		FROM name_pack_entry e WHERE e.pack_id IN (SELECT name_pack_id FROM scenario_name_pack_link
			WHERE scenario_id = $1 AND enabled)
		ORDER BY e.pack_id, e.sort_order, e.text`, sc.ID)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	entries, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (nameGeneratorEntry, error) {
		e := nameGeneratorEntry{Source: "pack"}
		var tags string
		err := r.Scan(&e.Name, &e.PartKind, &tags, &e.Description)
		e.Tags = orEmpty(tagList(tags))
		return e, err
	})
	s.answer(w, r, map[string]any{"entries": orEmpty(entries)}, err)
}

func (s *Server) listNamePacks(w http.ResponseWriter, r *http.Request) {
	if _, err := s.master(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	rows, err := s.DB.Query(r.Context(), `SELECT `+namePackCols+` FROM name_pack ORDER BY name`)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (namePackOut, error) { return scanNamePack(r) })
	s.answer(w, r, orEmpty(out), err)
}

func (s *Server) createNamePack(w http.ResponseWriter, r *http.Request) {
	if _, err := s.master(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := ReadBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b.Required("name")
	name := b.Str("name", false)
	tags := b.List("tags")
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	n := pyStrip(*name)
	if n == "" {
		s.answer(w, r, nil, errBadRequest("Pack name is required"))
		return
	}
	p, err := scanNamePack(s.DB.QueryRow(r.Context(), `INSERT INTO name_pack (id, name, tags) VALUES ($1, $2, $3)
		RETURNING `+namePackCols, uuid.New(), n, jsonText(packTags(tags))))
	s.answer(w, r, p, err)
}

func (s *Server) namePack(ctx context.Context, r *http.Request) (namePackOut, error) {
	id, err := PathID(r, "pack_id")
	if err != nil {
		return namePackOut{}, err
	}
	return scanNamePack(s.DB.QueryRow(ctx, `SELECT `+namePackCols+` FROM name_pack WHERE id = $1`, id))
}

func (s *Server) getNamePack(w http.ResponseWriter, r *http.Request) {
	if _, err := s.master(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	p, err := s.namePack(r.Context(), r)
	s.answer(w, r, p, err)
}

func (s *Server) updateNamePack(w http.ResponseWriter, r *http.Request) {
	if _, err := s.master(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	id, err := PathID(r, "pack_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := ReadBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	name := b.Str("name", true)
	tags := b.Strs("tags")
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	p, err := scanNamePack(s.DB.QueryRow(ctx, `SELECT `+namePackCols+` FROM name_pack WHERE id = $1`, id))
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if name != nil {
		if p.Name = pyStrip(*name); p.Name == "" {
			s.answer(w, r, nil, errBadRequest("Pack name is required"))
			return
		}
	}
	if tags != nil {
		p.Tags = packTags(tags)
	}
	p, err = scanNamePack(s.DB.QueryRow(ctx, `UPDATE name_pack SET name = $2, tags = $3 WHERE id = $1
		RETURNING `+namePackCols, id, p.Name, jsonText(p.Tags)))
	s.answer(w, r, p, err)
}

func (s *Server) listNameEntries(w http.ResponseWriter, r *http.Request) {
	if _, err := s.master(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	p, err := s.namePack(ctx, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	rows, err := s.DB.Query(ctx, `SELECT `+nameEntryCols+` FROM name_pack_entry WHERE pack_id = $1
		ORDER BY part_kind, sort_order, text`, p.ID)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (nameEntryOut, error) { return scanNameEntry(r) })
	s.answer(w, r, orEmpty(out), err)
}

// entryTags — теги записи; пустые — значит «для НПС и персонажей».
func entryTags(tags []string) []string {
	if out := packTags(tags); len(out) > 0 {
		return out
	}
	return defaultNameTags
}

func (s *Server) createNameEntry(w http.ResponseWriter, r *http.Request) {
	if _, err := s.master(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	id, err := PathID(r, "pack_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := ReadBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b.Required("text")
	text := b.Str("text", false)
	part := "full"
	if v := b.Str("part_kind", false); v != nil {
		part = *v
	}
	tags := b.List("tags")
	description := b.Str("description", true)
	order := b.Int("sort_order", 0)
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if _, err := scanNamePack(s.DB.QueryRow(ctx, `SELECT `+namePackCols+` FROM name_pack WHERE id = $1`, id)); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	t := pyStrip(*text)
	if t == "" {
		s.answer(w, r, nil, errBadRequest("Text is required"))
		return
	}
	if err := namePart(part); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	var desc *string
	if description != nil {
		if d := pyStrip(*description); d != "" {
			desc = &d
		}
	}
	e, err := scanNameEntry(s.DB.QueryRow(ctx, `INSERT INTO name_pack_entry (id, pack_id, text, part_kind, tags,
		description, sort_order) VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING `+nameEntryCols,
		uuid.New(), id, t, part, jsonText(entryTags(tags)), desc, order))
	s.answer(w, r, e, err)
}

func (s *Server) bulkNameEntries(w http.ResponseWriter, r *http.Request) {
	if _, err := s.master(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	id, err := PathID(r, "pack_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := ReadBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b.Required("lines")
	text := b.Str("lines", false)
	part := "given"
	if v := b.Str("part_kind", false); v != nil {
		part = *v
	}
	tags := b.List("tags")
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if _, err := scanNamePack(s.DB.QueryRow(ctx, `SELECT `+namePackCols+` FROM name_pack WHERE id = $1`, id)); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if err := namePart(part); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	lines := pyLines(*text)
	if len(lines) == 0 {
		s.answer(w, r, nil, errBadRequest("No lines to import"))
		return
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	defer tx.Rollback(ctx)
	var order int
	if err := tx.QueryRow(ctx, `SELECT coalesce(max(sort_order), 0) + 1 FROM name_pack_entry WHERE pack_id = $1`, id).
		Scan(&order); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	tagsJSON := jsonText(entryTags(tags))
	for i, line := range lines {
		if _, err := tx.Exec(ctx, `INSERT INTO name_pack_entry (id, pack_id, text, part_kind, tags, sort_order)
			VALUES ($1, $2, $3, $4, $5, $6)`, uuid.New(), id, line, part, tagsJSON, order+i); err != nil {
			s.answer(w, r, nil, err)
			return
		}
	}
	err = tx.Commit(ctx)
	s.answer(w, r, map[string]any{"ok": true, "created": len(lines)}, err)
}

func (s *Server) nameEntryPath(r *http.Request) (uuid.UUID, uuid.UUID, error) {
	pack, err := PathID(r, "pack_id")
	if err != nil {
		return pack, uuid.Nil, err
	}
	entry, err := PathID(r, "entry_id")
	return pack, entry, err
}

func (s *Server) updateNameEntry(w http.ResponseWriter, r *http.Request) {
	if _, err := s.master(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	pack, entry, err := s.nameEntryPath(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := ReadBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	text := b.Str("text", true)
	part := b.Str("part_kind", true)
	tags := b.Strs("tags")
	description := b.Str("description", true)
	order := b.number("sort_order", true)
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	e, err := scanNameEntry(s.DB.QueryRow(ctx, `SELECT `+nameEntryCols+` FROM name_pack_entry
		WHERE id = $1 AND pack_id = $2`, entry, pack))
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if text != nil {
		if e.Text = pyStrip(*text); e.Text == "" {
			s.answer(w, r, nil, errBadRequest("Text is required"))
			return
		}
	}
	if part != nil {
		if err := namePart(*part); err != nil {
			s.answer(w, r, nil, err)
			return
		}
		e.PartKind = *part
	}
	if tags != nil {
		e.Tags = packTags(tags)
	}
	if description != nil {
		e.Description = nil
		if d := pyStrip(*description); d != "" {
			e.Description = &d
		}
	}
	if order != nil {
		e.SortOrder = *order
	}
	e, err = scanNameEntry(s.DB.QueryRow(ctx, `UPDATE name_pack_entry SET text = $2, part_kind = $3, tags = $4,
		description = $5, sort_order = $6 WHERE id = $1 RETURNING `+nameEntryCols,
		entry, e.Text, e.PartKind, jsonText(e.Tags), e.Description, e.SortOrder))
	s.answer(w, r, e, err)
}

func (s *Server) deleteNameEntry(w http.ResponseWriter, r *http.Request) {
	if _, err := s.master(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	pack, entry, err := s.nameEntryPath(r)
	if err == nil {
		_, err = s.DB.Exec(r.Context(), `DELETE FROM name_pack_entry WHERE id = $1 AND pack_id = $2`, entry, pack)
	}
	s.answer(w, r, map[string]bool{"ok": true}, err)
}

func (s *Server) linkNamePack(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	scenarioID, err := PathID(r, "scenario_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	packID, err := PathID(r, "name_pack_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	q := &query{r: r}
	enabled := q.Bool("enabled")
	order := q.Int("order_num", 0)
	if err := q.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	sc, err := s.scenario(ctx, s.DB, scenarioID)
	if err == nil {
		_, err = scanNamePack(s.DB.QueryRow(ctx, `SELECT `+namePackCols+` FROM name_pack WHERE id = $1`, packID))
	}
	var perm string
	if err == nil {
		perm, err = s.permission(ctx, s.DB, u, sc)
	}
	if err == nil && !atLeast(perm, PermRead) {
		err = noAccess
	}
	if err == nil && !atLeast(perm, PermEditFull) {
		err = notEnoughRights
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	on := enabled == nil || *enabled
	_, err = s.DB.Exec(ctx, `INSERT INTO scenario_name_pack_link (id, scenario_id, name_pack_id, enabled, order_num)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (scenario_id, name_pack_id) DO UPDATE SET enabled = EXCLUDED.enabled, order_num = EXCLUDED.order_num`,
		uuid.New(), scenarioID, packID, on, order)
	s.answer(w, r, map[string]bool{"ok": true}, err)
}

func (s *Server) unlinkNamePack(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	scenarioID, err := PathID(r, "scenario_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	packID, err := PathID(r, "name_pack_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	sc, err := s.scenario(ctx, s.DB, scenarioID)
	var perm string
	if err == nil {
		perm, err = s.permission(ctx, s.DB, u, sc)
	}
	if err == nil && !atLeast(perm, PermEditFull) {
		err = notEnoughRights
	}
	if err == nil {
		_, err = s.DB.Exec(ctx, `DELETE FROM scenario_name_pack_link WHERE scenario_id = $1 AND name_pack_id = $2`,
			scenarioID, packID)
	}
	s.answer(w, r, map[string]bool{"ok": true}, err)
}
