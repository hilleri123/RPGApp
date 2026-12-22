package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Фронты сценария — /scenarios/{id}/fronts (app/routes/fronts.py, app/services/front_service.py).
// У фронта свой тег: объект с этим тегом — участник фронта, и наоборот (FrontTags).

var frontTables = map[string]string{
	FrontNPC: "npc", FrontStoryBeat: "story_beat", FrontItem: "game_item", FrontCounter: "counter", FrontLocation: "location",
}

var frontEntityTypes = []string{FrontNPC, FrontStoryBeat, FrontItem, FrontCounter, FrontLocation}

type frontMemberOut struct {
	EntityType string    `json:"entity_type"`
	EntityID   uuid.UUID `json:"entity_id"`
	ID         uuid.UUID `json:"id"`
	FrontID    uuid.UUID `json:"front_id"`
}

type frontWikiOut struct {
	ID        uuid.UUID `json:"id"`
	FrontID   uuid.UUID `json:"front_id"`
	NoteID    uuid.UUID `json:"note_id"`
	SortOrder int       `json:"sort_order"`
	NoteName  *string   `json:"note_name"`
}

type frontTreeNode struct {
	NoteID       uuid.UUID  `json:"note_id"`
	NoteName     *string    `json:"note_name"`
	ParentNoteID *uuid.UUID `json:"parent_note_id"`
	SortOrder    int        `json:"sort_order"`
	Depth        int        `json:"depth"`
	Implied      bool       `json:"implied"`
	LinkID       *string    `json:"link_id"`
}

type frontOut struct {
	Name                 string           `json:"name"`
	DescriptionForMaster *string          `json:"description_for_master"`
	Color                string           `json:"color"`
	IconURL              *string          `json:"icon_url"`
	ID                   uuid.UUID        `json:"id"`
	ScenarioID           uuid.UUID        `json:"scenario_id"`
	TagID                uuid.UUID        `json:"tag_id"`
	TagKey               *string          `json:"tag_key"`
	Members              []frontMemberOut `json:"members"`
	WikiNotes            []frontWikiOut   `json:"wiki_notes"`
	WikiTree             []frontTreeNode  `json:"wiki_tree"`
	WikiNoteCount        int              `json:"wiki_note_count"`
}

type frontListItem struct {
	ID                   uuid.UUID `json:"id"`
	ScenarioID           uuid.UUID `json:"scenario_id"`
	Name                 string    `json:"name"`
	DescriptionForMaster *string   `json:"description_for_master"`
	Color                string    `json:"color"`
	IconURL              *string   `json:"icon_url"`
	TagID                uuid.UUID `json:"tag_id"`
	TagKey               *string   `json:"tag_key"`
	MemberCount          int       `json:"member_count"`
	WikiNoteCount        int       `json:"wiki_note_count"`
}

var frontNotFound = failure{status: http.StatusNotFound, detail: "Front not found"}

// wikiNote — заметка сценария, как её видит дерево вики фронта.
type wikiNote struct {
	id        uuid.UUID
	name      *string
	parent    *uuid.UUID
	sortOrder int
}

func scenarioNotes(ctx context.Context, q querier, scenario uuid.UUID) ([]wikiNote, error) {
	rows, err := q.Query(ctx, `SELECT id, name, parent_note_id, coalesce(sort_order, 0) FROM note WHERE scenario_id = $1`, scenario)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (wikiNote, error) {
		var n wikiNote
		return n, r.Scan(&n.id, &n.name, &n.parent, &n.sortOrder)
	})
}

func noteName(n wikiNote) string {
	if n.name == nil {
		return ""
	}
	return *n.name
}

// childrenOf — дети по родителю, по порядку (sort_order, имя).
func childrenOf(notes []wikiNote) map[uuid.UUID][]wikiNote {
	out := map[uuid.UUID][]wikiNote{}
	for _, n := range notes {
		var parent uuid.UUID // uuid.Nil — корень
		if n.parent != nil {
			parent = *n.parent
		}
		out[parent] = append(out[parent], n)
	}
	for _, list := range out {
		sort.SliceStable(list, func(i, j int) bool { return wikiLess(list[i], list[j]) })
	}
	return out
}

func wikiLess(a, b wikiNote) bool {
	if a.sortOrder != b.sortOrder {
		return a.sortOrder < b.sortOrder
	}
	return noteName(a) < noteName(b)
}

// withDescendants — заметки вместе со всеми потомками.
func withDescendants(roots []uuid.UUID, notes []wikiNote) map[uuid.UUID]bool {
	children := childrenOf(notes)
	out := map[uuid.UUID]bool{}
	stack := []uuid.UUID{}
	for _, id := range roots {
		if !out[id] {
			out[id] = true
			stack = append(stack, id)
		}
	}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, c := range children[cur] {
			if !out[c.id] {
				out[c.id] = true
				stack = append(stack, c.id)
			}
		}
	}
	return out
}

func wikiCount(links []frontWikiOut, notes []wikiNote) int {
	if len(notes) == 0 {
		return len(links)
	}
	roots := make([]uuid.UUID, len(links))
	for i, l := range links {
		roots[i] = l.NoteID
	}
	return len(withDescendants(roots, notes))
}

// wikiTree — заметки фронта (привязанные и их потомки) плоским списком с глубиной.
func wikiTree(links []frontWikiOut, notes []wikiNote) []frontTreeNode {
	nodes := []frontTreeNode{}
	if len(notes) == 0 {
		return nodes
	}
	byID := map[uuid.UUID]wikiNote{}
	for _, n := range notes {
		byID[n.id] = n
	}
	linked := map[uuid.UUID]bool{}
	var roots []uuid.UUID
	for _, l := range links {
		if !linked[l.NoteID] {
			linked[l.NoteID] = true
			roots = append(roots, l.NoteID)
		}
	}
	expanded := withDescendants(roots, notes)
	var inFront []wikiNote
	for _, n := range notes {
		if expanded[n.id] {
			inFront = append(inFront, n)
		}
	}
	children := childrenOf(inFront)
	var display []wikiNote
	for _, id := range roots {
		n, ok := byID[id]
		if ok && (n.parent == nil || !expanded[*n.parent]) {
			display = append(display, n)
		}
	}
	sort.SliceStable(display, func(i, j int) bool { return wikiLess(display[i], display[j]) })
	linkOf := func(id uuid.UUID) *string {
		for _, l := range links {
			if l.NoteID == id {
				s := l.ID.String()
				return &s
			}
		}
		return nil
	}
	seen := map[uuid.UUID]bool{}
	node := func(n wikiNote, depth int) {
		seen[n.id] = true
		nodes = append(nodes, frontTreeNode{NoteID: n.id, NoteName: n.name, ParentNoteID: n.parent, SortOrder: n.sortOrder,
			Depth: depth, Implied: !linked[n.id], LinkID: linkOf(n.id)})
	}
	var walk func(n wikiNote, depth int)
	walk = func(n wikiNote, depth int) {
		node(n, depth)
		for _, c := range children[n.id] {
			walk(c, depth+1)
		}
	}
	for _, n := range display {
		walk(n, 0)
	}
	for _, n := range inFront { // не достигнутые обходом (цикл в дереве)
		if !seen[n.id] {
			node(n, 0)
		}
	}
	return nodes
}

func (s *Server) front(ctx context.Context, q querier, scenario, id uuid.UUID) (frontOut, error) {
	var f frontOut
	err := q.QueryRow(ctx, `SELECT f.id, f.scenario_id, f.name, f.description_for_master, f.color, f.icon_url, f.tag_id, t.key
		FROM front f LEFT JOIN scenario_tag t ON t.id = f.tag_id WHERE f.id = $1 AND f.scenario_id = $2`, id, scenario).
		Scan(&f.ID, &f.ScenarioID, &f.Name, &f.DescriptionForMaster, &f.Color, &f.IconURL, &f.TagID, &f.TagKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return f, frontNotFound
	}
	if err != nil {
		return f, err
	}
	f.IconURL = httpURL(f.IconURL)
	rows, err := q.Query(ctx, `SELECT entity_type, entity_id, id, front_id FROM front_member WHERE front_id = $1`, id)
	if err != nil {
		return f, err
	}
	if f.Members, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (frontMemberOut, error) {
		var m frontMemberOut
		return m, r.Scan(&m.EntityType, &m.EntityID, &m.ID, &m.FrontID)
	}); err != nil {
		return f, err
	}
	rows, err = q.Query(ctx, `SELECT w.id, w.front_id, w.note_id, w.sort_order, n.name FROM front_wiki_note w
		LEFT JOIN note n ON n.id = w.note_id WHERE w.front_id = $1`, id)
	if err != nil {
		return f, err
	}
	if f.WikiNotes, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (frontWikiOut, error) {
		var w frontWikiOut
		return w, r.Scan(&w.ID, &w.FrontID, &w.NoteID, &w.SortOrder, &w.NoteName)
	}); err != nil {
		return f, err
	}
	notes, err := scenarioNotes(ctx, q, scenario)
	if err != nil {
		return f, err
	}
	if f.Members == nil {
		f.Members = []frontMemberOut{}
	}
	if f.WikiNotes == nil {
		f.WikiNotes = []frontWikiOut{}
	}
	f.WikiTree = wikiTree(f.WikiNotes, notes)
	f.WikiNoteCount = wikiCount(f.WikiNotes, notes)
	return f, nil
}

// entityTags — теги объекта фронта строками (как _ensure_tags_list у Python) и его сценарий.
func entityTags(ctx context.Context, tx pgx.Tx, kind string, id uuid.UUID) (tags []string, scenario *uuid.UUID, err error) {
	var raw []byte
	err = tx.QueryRow(ctx, `SELECT tags::text, scenario_id FROM `+frontTables[kind]+` WHERE id = $1`, id).Scan(&raw, &scenario)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var items []any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&items) != nil {
		items = nil
	}
	tags = []string{}
	for _, t := range items {
		switch x := t.(type) {
		case string:
			tags = append(tags, x)
		case json.Number:
			tags = append(tags, x.String())
		default:
			b, _ := json.Marshal(x)
			tags = append(tags, string(b))
		}
	}
	return tags, scenario, nil
}

// setEntityTags пишет теги объекта и сводит с ними участие во фронтах.
func setEntityTags(ctx context.Context, tx pgx.Tx, scenario uuid.UUID, kind string, id uuid.UUID, before, after []string) error {
	raw, _ := json.Marshal(after)
	if _, err := tx.Exec(ctx, `UPDATE `+frontTables[kind]+` SET tags = $2 WHERE id = $1`, id, string(raw)); err != nil {
		return err
	}
	return FrontTags(ctx, tx, scenario, kind, id, before, after)
}

// memberTag ставит или снимает тег фронта у объекта сценария. Чужой или пропавший объект не трогаем.
func memberTag(ctx context.Context, tx pgx.Tx, scenario uuid.UUID, kind string, id uuid.UUID, key string, add bool) error {
	tags, owner, err := entityTags(ctx, tx, kind, id)
	if err != nil || owner == nil || *owner != scenario {
		return err
	}
	var next []string
	if add {
		next = withTags(tags, []string{key})
	} else {
		for _, t := range tags {
			if t != key {
				next = append(next, t)
			}
		}
		if next == nil {
			next = []string{}
		}
	}
	return setEntityTags(ctx, tx, scenario, kind, id, tags, next)
}

func (s *Server) frontRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /scenarios/{scenario_id}/fronts", s.listFronts)
	mux.HandleFunc("GET /scenarios/{scenario_id}/fronts/{front_id}", s.getFront)
	mux.HandleFunc("POST /scenarios/{scenario_id}/fronts", s.createFront)
	mux.HandleFunc("PATCH /scenarios/{scenario_id}/fronts/{front_id}", s.updateFront)
	mux.HandleFunc("DELETE /scenarios/{scenario_id}/fronts/{front_id}", s.deleteFront)
	mux.HandleFunc("POST /scenarios/{scenario_id}/fronts/{front_id}/members", s.addFrontMember)
	mux.HandleFunc("POST /scenarios/{scenario_id}/fronts/{front_id}/members/bulk", s.addFrontMembers)
	mux.HandleFunc("DELETE /scenarios/{scenario_id}/fronts/{front_id}/members/{member_id}", s.removeFrontMember)
	mux.HandleFunc("POST /scenarios/{scenario_id}/fronts/{front_id}/wiki-notes", s.linkFrontNote)
	mux.HandleFunc("DELETE /scenarios/{scenario_id}/fronts/{front_id}/wiki-notes/{link_id}", s.unlinkFrontNote)
}

func (s *Server) listFronts(w http.ResponseWriter, r *http.Request) {
	_, sc, err := s.ScenarioRead(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	rows, err := s.DB.Query(ctx, `SELECT f.id, f.scenario_id, f.name, f.description_for_master, f.color, f.icon_url, f.tag_id,
		t.key, (SELECT count(*) FROM front_member m WHERE m.front_id = f.id),
		coalesce((SELECT array_agg(note_id) FROM front_wiki_note w WHERE w.front_id = f.id), '{}')
		FROM front f LEFT JOIN scenario_tag t ON t.id = f.tag_id WHERE f.scenario_id = $1 ORDER BY f.name`, sc.ID)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	type item struct {
		frontListItem
		wiki []uuid.UUID
	}
	items, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (item, error) {
		var x item
		err := r.Scan(&x.ID, &x.ScenarioID, &x.Name, &x.DescriptionForMaster, &x.Color, &x.IconURL, &x.TagID, &x.TagKey,
			&x.MemberCount, &x.wiki)
		x.IconURL = httpURL(x.IconURL)
		return x, err
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	notes, err := scenarioNotes(ctx, s.DB, sc.ID)
	out := make([]frontListItem, len(items))
	for i, x := range items {
		links := make([]frontWikiOut, len(x.wiki))
		for j, id := range x.wiki {
			links[j].NoteID = id
		}
		x.WikiNoteCount = wikiCount(links, notes)
		out[i] = x.frontListItem
	}
	s.answer(w, r, out, err)
}

func (s *Server) getFront(w http.ResponseWriter, r *http.Request) {
	_, sc, err := s.ScenarioRead(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "front_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	f, err := s.front(r.Context(), s.DB, sc.ID, id)
	s.answer(w, r, f, err)
}

// frontEdit — общая часть правок фронта: право, фронт из пути, транзакция, ответ свежим фронтом.
func (s *Server) frontEdit(w http.ResponseWriter, r *http.Request, status int, fields []string,
	work func(ctx context.Context, tx pgx.Tx, e Edit, b *Body) (uuid.UUID, error)) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	var b *Body
	if r.Method == http.MethodPost || r.Method == http.MethodPatch {
		if b, err = ReadBody(r); err != nil {
			s.answer(w, r, nil, err)
			return
		}
	}
	ctx := r.Context()
	out, err := inTx(ctx, s, func(tx pgx.Tx) (*frontOut, error) {
		id, err := work(ctx, tx, e, b)
		if err != nil || id == uuid.Nil {
			return nil, err
		}
		if err := TouchEdited(ctx, tx, e.Scenario.ID); err != nil {
			return nil, err
		}
		f, err := s.front(ctx, tx, e.Scenario.ID, id)
		return &f, err
	})
	e.Release()
	if err == nil && e.Scenario.IsSnapshot {
		s.Changed(ctx, e.Scenario.ID, fields, nil)
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if out == nil {
		w.WriteHeader(status)
		return
	}
	write(w, status, out)
}

var memberFields = []string{"fronts", "npcs", "items", "counters", "story_beats", "locations"}

// pathFront — фронт из пути, после проверки тела (у FastAPI тело проверяется раньше ручки).
func (s *Server) pathFront(ctx context.Context, tx pgx.Tx, r *http.Request, scenario uuid.UUID) (frontOut, error) {
	id, err := PathID(r, "front_id")
	if err != nil {
		return frontOut{}, err
	}
	return s.front(ctx, tx, scenario, id)
}

func (s *Server) createFront(w http.ResponseWriter, r *http.Request) {
	s.frontEdit(w, r, http.StatusCreated, []string{"fronts", "scenario_tags"}, func(ctx context.Context, tx pgx.Tx, e Edit, b *Body) (uuid.UUID, error) {
		b.Required("name")
		name := b.Str("name", false)
		description := b.Str("description_for_master", true)
		color := "#7c3aed"
		if b.Has("color") {
			if c := b.Str("color", false); c != nil {
				color = *c
			}
		}
		icon := b.URL("icon_url")
		if err := b.Err(); err != nil {
			return uuid.Nil, err
		}
		key, err := uniqueTagKey(ctx, tx, e.Scenario.ID, "front_"+*name)
		if err != nil {
			return uuid.Nil, err
		}
		label := pyStrip(*name)
		if label == "" {
			label = key
		}
		frontColor := color
		if frontColor == "" {
			frontColor = "#7c3aed"
		}
		tag, id := uuid.New(), uuid.New()
		if _, err := tx.Exec(ctx, `INSERT INTO scenario_tag (id, scenario_id, key, label, description, color, kind)
			VALUES ($1, $2, $3, $4, $5, $6, 'front')`, tag, e.Scenario.ID, key, label, "Фронт: "+*name, color); err != nil {
			return uuid.Nil, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO front (id, scenario_id, name, description_for_master, color, icon_url, tag_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`, id, e.Scenario.ID, pyStrip(*name), description, frontColor, icon, tag); err != nil {
			return uuid.Nil, err
		}
		_, err = tx.Exec(ctx, `UPDATE scenario_tag SET front_id = $2 WHERE id = $1`, tag, id)
		return id, err
	})
}

func (s *Server) updateFront(w http.ResponseWriter, r *http.Request) {
	s.frontEdit(w, r, http.StatusOK, []string{"fronts"}, func(ctx context.Context, tx pgx.Tx, e Edit, b *Body) (uuid.UUID, error) {
		name := b.Str("name", true)
		description := b.Str("description_for_master", true)
		color := b.Str("color", true)
		icon := b.URL("icon_url")
		if err := b.Err(); err != nil {
			return uuid.Nil, err
		}
		f, err := s.pathFront(ctx, tx, r, e.Scenario.ID)
		if err != nil {
			return uuid.Nil, err
		}
		if name != nil {
			f.Name = *name
			if _, err := tx.Exec(ctx, `UPDATE scenario_tag SET label = $2 WHERE id = $1`, f.TagID, *name); err != nil {
				return uuid.Nil, err
			}
		}
		if b.Has("description_for_master") {
			f.DescriptionForMaster = description
		}
		if color != nil {
			f.Color = *color
			if _, err := tx.Exec(ctx, `UPDATE scenario_tag SET color = $2 WHERE id = $1`, f.TagID, *color); err != nil {
				return uuid.Nil, err
			}
		}
		if b.Has("icon_url") {
			f.IconURL = icon
		}
		_, err = tx.Exec(ctx, `UPDATE front SET name = $2, description_for_master = $3, color = $4, icon_url = $5 WHERE id = $1`,
			f.ID, f.Name, f.DescriptionForMaster, f.Color, f.IconURL)
		return f.ID, err
	})
}

func (s *Server) deleteFront(w http.ResponseWriter, r *http.Request) {
	s.frontEdit(w, r, http.StatusNoContent, []string{"fronts", "scenario_tags"}, func(ctx context.Context, tx pgx.Tx, e Edit, _ *Body) (uuid.UUID, error) {
		f, err := s.pathFront(ctx, tx, r, e.Scenario.ID)
		if err != nil {
			return uuid.Nil, err
		}
		if f.TagKey != nil {
			for _, m := range f.Members {
				if err := memberTag(ctx, tx, e.Scenario.ID, m.EntityType, m.EntityID, *f.TagKey, false); err != nil {
					return uuid.Nil, err
				}
			}
		}
		if _, err := tx.Exec(ctx, `DELETE FROM front WHERE id = $1`, f.ID); err != nil {
			return uuid.Nil, err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM scenario_tag WHERE id = $1`, f.TagID); err != nil {
			return uuid.Nil, err
		}
		return uuid.Nil, TouchEdited(ctx, tx, e.Scenario.ID)
	})
}

var entityNotInScenario = failure{status: http.StatusNotFound, detail: "Entity not found in scenario"}

// frontEntity проверяет, что объект есть в этом сценарии.
func frontEntity(ctx context.Context, tx pgx.Tx, scenario uuid.UUID, kind string, id uuid.UUID) ([]string, error) {
	tags, owner, err := entityTags(ctx, tx, kind, id)
	if err != nil {
		return nil, err
	}
	if owner == nil || *owner != scenario {
		return nil, entityNotInScenario
	}
	return tags, nil
}

func readMember(b *Body, at func(name string) string) (string, uuid.UUID) {
	b.Required(at("entity_type"))
	b.Required(at("entity_id"))
	kind := b.Literal(at("entity_type"), frontEntityTypes, false)
	id := b.UUID(at("entity_id"))
	if kind == nil || id == nil {
		return "", uuid.Nil
	}
	return *kind, *id
}

func (s *Server) addFrontMember(w http.ResponseWriter, r *http.Request) {
	s.frontEdit(w, r, http.StatusOK, memberFields, func(ctx context.Context, tx pgx.Tx, e Edit, b *Body) (uuid.UUID, error) {
		kind, entity := readMember(b, func(n string) string { return n })
		if err := b.Err(); err != nil {
			return uuid.Nil, err
		}
		f, err := s.pathFront(ctx, tx, r, e.Scenario.ID)
		if err != nil {
			return uuid.Nil, err
		}
		if _, err := frontEntity(ctx, tx, e.Scenario.ID, kind, entity); err != nil {
			return uuid.Nil, err
		}
		for _, m := range f.Members {
			if m.EntityType == kind && m.EntityID == entity {
				return f.ID, nil
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO front_member (id, front_id, entity_type, entity_id) VALUES ($1, $2, $3, $4)
			ON CONFLICT (front_id, entity_type, entity_id) DO NOTHING`, uuid.New(), f.ID, kind, entity); err != nil {
			return uuid.Nil, err
		}
		if f.TagKey != nil {
			if err := memberTag(ctx, tx, e.Scenario.ID, kind, entity, *f.TagKey, true); err != nil {
				return uuid.Nil, err
			}
		}
		return f.ID, nil
	})
}

func (s *Server) addFrontMembers(w http.ResponseWriter, r *http.Request) {
	s.frontEdit(w, r, http.StatusOK, memberFields, func(ctx context.Context, tx pgx.Tx, e Edit, b *Body) (uuid.UUID, error) {
		b.Required("members")
		var raw []map[string]json.RawMessage
		if v, ok := b.fields["members"]; ok && json.Unmarshal(v, &raw) != nil {
			b.bad("members", "list_type", "Input should be a valid list")
		}
		type member struct {
			kind string
			id   uuid.UUID
		}
		var members []member
		for i, m := range raw {
			one := &Body{fields: m}
			kind, id := readMember(one, func(n string) string { return n })
			for _, p := range one.problems {
				p.Loc = append([]any{"body", "members", i}, p.Loc[1:]...)
				b.problems = append(b.problems, p)
			}
			members = append(members, member{kind, id})
		}
		if err := b.Err(); err != nil {
			return uuid.Nil, err
		}
		f, err := s.pathFront(ctx, tx, r, e.Scenario.ID)
		if err != nil {
			return uuid.Nil, err
		}
		if f.TagKey == nil {
			return uuid.Nil, failure{status: http.StatusConflict, detail: "У фронта нет тега"}
		}
		for _, m := range members {
			tags, err := frontEntity(ctx, tx, e.Scenario.ID, m.kind, m.id)
			if err != nil {
				return uuid.Nil, err
			}
			if next := withTags(tags, []string{*f.TagKey}); len(next) != len(tags) {
				// Участником объект делает сам тег.
				if err := setEntityTags(ctx, tx, e.Scenario.ID, m.kind, m.id, tags, next); err != nil {
					return uuid.Nil, err
				}
			}
		}
		return f.ID, nil
	})
}

func (s *Server) removeFrontMember(w http.ResponseWriter, r *http.Request) {
	s.frontEdit(w, r, http.StatusOK, memberFields, func(ctx context.Context, tx pgx.Tx, e Edit, _ *Body) (uuid.UUID, error) {
		f, err := s.pathFront(ctx, tx, r, e.Scenario.ID)
		if err != nil {
			return uuid.Nil, err
		}
		id, err := PathID(r, "member_id")
		if err != nil {
			return uuid.Nil, err
		}
		var found *frontMemberOut
		for i := range f.Members {
			if f.Members[i].ID == id {
				found = &f.Members[i]
			}
		}
		if found == nil {
			return uuid.Nil, failure{status: http.StatusNotFound, detail: "Member not found"}
		}
		if f.TagKey != nil {
			if err := memberTag(ctx, tx, e.Scenario.ID, found.EntityType, found.EntityID, *f.TagKey, false); err != nil {
				return uuid.Nil, err
			}
		}
		_, err = tx.Exec(ctx, `DELETE FROM front_member WHERE id = $1`, id)
		return f.ID, err
	})
}

func (s *Server) linkFrontNote(w http.ResponseWriter, r *http.Request) {
	s.frontEdit(w, r, http.StatusOK, []string{"fronts"}, func(ctx context.Context, tx pgx.Tx, e Edit, b *Body) (uuid.UUID, error) {
		b.Required("note_id")
		note := b.UUID("note_id")
		order := b.Int("sort_order", 0)
		if err := b.Err(); err != nil {
			return uuid.Nil, err
		}
		f, err := s.pathFront(ctx, tx, r, e.Scenario.ID)
		if err != nil {
			return uuid.Nil, err
		}
		var owner uuid.UUID
		var raw []byte
		err = tx.QueryRow(ctx, `SELECT scenario_id, tags::text FROM note WHERE id = $1`, *note).Scan(&owner, &raw)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && owner != e.Scenario.ID) {
			return uuid.Nil, failure{status: http.StatusNotFound, detail: "Note not found"}
		}
		if err != nil {
			return uuid.Nil, err
		}
		if !hasTag(raw, "master_wiki") {
			return uuid.Nil, failure{status: http.StatusBadRequest, detail: "Note must be a master_wiki note"}
		}
		for _, l := range f.WikiNotes {
			if l.NoteID == *note {
				return f.ID, nil
			}
		}
		_, err = tx.Exec(ctx, `INSERT INTO front_wiki_note (id, front_id, note_id, sort_order) VALUES ($1, $2, $3, $4)`,
			uuid.New(), f.ID, *note, order)
		return f.ID, err
	})
}

func (s *Server) unlinkFrontNote(w http.ResponseWriter, r *http.Request) {
	s.frontEdit(w, r, http.StatusOK, []string{"fronts"}, func(ctx context.Context, tx pgx.Tx, e Edit, _ *Body) (uuid.UUID, error) {
		f, err := s.pathFront(ctx, tx, r, e.Scenario.ID)
		if err != nil {
			return uuid.Nil, err
		}
		id, err := PathID(r, "link_id")
		if err != nil {
			return uuid.Nil, err
		}
		for _, l := range f.WikiNotes {
			if l.ID == id {
				_, err := tx.Exec(ctx, `DELETE FROM front_wiki_note WHERE id = $1`, id)
				return f.ID, err
			}
		}
		return uuid.Nil, failure{status: http.StatusNotFound, detail: "Wiki link not found"}
	})
}

// hasTag — есть ли тег в JSON-списке тегов (как str(t) у Python для нестроковых).
func hasTag(raw []byte, key string) bool {
	var items []any
	if json.Unmarshal(raw, &items) != nil {
		return false
	}
	for _, t := range items {
		if s, ok := t.(string); ok && s == key {
			return true
		}
		if b, _ := json.Marshal(t); strings.Trim(string(b), `"`) == key {
			return true
		}
	}
	return false
}
