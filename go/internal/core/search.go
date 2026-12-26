package core

import (
	"context"
	"html"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Поиск по сценарию и упоминания — app/services/scenario_search.py, app/routes/scenario_search.py,
// app/routes/mentions.py.

type searchSpec struct {
	typ, table string
	texts      []string
	tagged     bool
	// look — колонки icon_url, img_url, color; NULL, если у таблицы такой нет.
	look string
}

// Порядок — порядок вкладок клиента и второй ключ сортировки.
var searchSpecs = []searchSpec{
	{"story_beat", "story_beat", []string{"text_for_master", "text_for_players"}, true, "NULL::text, img_url, NULL::text"},
	{"location", "location", []string{"description_for_master", "description_for_players"}, true, "icon_url, NULL::text, NULL::text"},
	{"npc", "npc", []string{"description_for_master", "description_for_players"}, true, "icon_url, img_url, NULL::text"},
	{"game_item", "game_item", []string{"description_for_master", "description_for_players"}, true, "icon_url, img_url, NULL::text"},
	{"player_character", "player_character", []string{"short_desc", "story"}, true, "icon_url, img_url, NULL::text"},
	{"note", "note", []string{"text"}, true, "icon_url, img_url, NULL::text"},
	{"counter", "counter", []string{"description"}, true, "NULL::text, NULL::text, NULL::text"},
	{"front", "front", []string{"description_for_master"}, false, "icon_url, NULL::text, color"},
}

const snippetRadius = 60

type searchHit struct {
	Type      string    `json:"type"`
	ID        uuid.UUID `json:"id"`
	Name      string    `json:"name"`
	Snippet   string    `json:"snippet"`
	Tags      []string  `json:"tags"`
	Kind      *string   `json:"kind"`
	IconURL   *string   `json:"icon_url"`
	ImgURL    *string   `json:"img_url"`
	Color     *string   `json:"color"`
	nameMatch bool
	order     int
}

type mentionHit struct {
	Kind string    `json:"kind"`
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
}

// scopeWhere — объекты сценария $1 (scope_clause): персонаж — через character_scenario.
func scopeWhere(table string) string {
	if table == "player_character" {
		return `id IN (SELECT character_id FROM character_scenario WHERE scenario_id = $1)`
	}
	return `scenario_id = $1`
}

// pySpace — пробел для str.isspace() у Python (в нём и разделители \x1c–\x1f).
func pySpace(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '\v', '\f', '\r', '\x1c', '\x1d', '\x1e', '\x1f', '\u0085', '\u00a0', '\u1680',
		'\u2028', '\u2029', '\u202f', '\u205f', '\u3000':
		return true
	}
	return r >= '\u2000' && r <= '\u200a'
}

var htmlTag = regexp.MustCompile(`<[^>]+>`)

// plainText — текст без разметки и лишних пробелов (_plain).
func plainText(text string) string {
	text = html.UnescapeString(htmlTag.ReplaceAllString(text, " "))
	return strings.Join(strings.FieldsFunc(text, pySpace), " ")
}

func makeSnippet(texts []*string, query string) string {
	var plain []string
	for _, t := range texts {
		if t != nil && *t != "" {
			plain = append(plain, plainText(*t))
		}
	}
	if len(plain) == 0 {
		return ""
	}
	needle := []rune(strings.TrimFunc(strings.ToLower(query), pySpace))
	if len(needle) > 0 {
		for _, text := range plain {
			runes := []rune(text)
			pos := runeIndex([]rune(strings.ToLower(text)), needle)
			if pos < 0 {
				continue
			}
			start := max(0, pos-snippetRadius)
			end := min(len(runes), pos+len(needle)+snippetRadius)
			out := string(runes[start:end])
			if start > 0 {
				out = "…" + out
			}
			if end < len(runes) {
				out += "…"
			}
			return out
		}
	}
	runes := []rune(plain[0])
	return string(runes[:min(len(runes), snippetRadius*2)])
}

func runeIndex(hay, needle []rune) int {
	for i := 0; i+len(needle) <= len(hay); i++ {
		if slices.Equal(hay[i:i+len(needle)], needle) {
			return i
		}
	}
	return -1
}

func escapeLike(v string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(v)
}

// searchScenario — search_scenario: совпадения в названии раньше, дальше по типу и алфавиту.
func (s *Server) searchScenario(ctx context.Context, scenario uuid.UUID, q string, types, tags []string, limit int) ([]searchHit, error) {
	needle := pyStrip(q)
	wanted := map[string]bool{}
	for _, t := range tags {
		if t != "" {
			wanted[t] = true
		}
	}
	if needle == "" && len(wanted) == 0 {
		return []searchHit{}, nil
	}
	limit = max(1, min(limit, 200))
	hits := []searchHit{}
	for order, spec := range searchSpecs {
		if types != nil && !slices.Contains(types, spec.typ) {
			continue
		}
		cols := append([]string{"name"}, spec.texts...)
		tagsCol := "'[]'"
		if spec.tagged {
			tagsCol = "coalesce(tags::text, '[]')"
		}
		sql := `SELECT id, coalesce(name, ''), ` + tagsCol + `, ` + spec.look + `, ` + strings.Join(spec.texts, ", ") +
			` FROM ` + spec.table + ` WHERE ` + scopeWhere(spec.table)
		args := []any{scenario}
		if needle != "" {
			var like []string
			for _, c := range cols {
				like = append(like, c+` ILIKE $2 ESCAPE '\'`)
			}
			sql += ` AND (` + strings.Join(like, " OR ") + `)`
			args = append(args, "%"+escapeLike(needle)+"%")
		}
		rows, err := s.DB.Query(ctx, sql+` ORDER BY name LIMIT 500`, args...)
		if err != nil {
			return nil, err
		}
		found, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (searchHit, error) {
			h := searchHit{Type: spec.typ, order: order}
			var rawTags string
			texts := make([]*string, len(spec.texts))
			dest := []any{&h.ID, &h.Name, &rawTags, &h.IconURL, &h.ImgURL, &h.Color}
			for i := range texts {
				dest = append(dest, &texts[i])
			}
			if err := r.Scan(dest...); err != nil {
				return h, err
			}
			rowTags := tagList(rawTags)
			h.Tags = []string{}
			for _, t := range rowTags {
				if !strings.HasPrefix(t, kindPrefix) {
					h.Tags = append(h.Tags, t)
				}
			}
			if spec.typ == "location" {
				h.Kind = kindOf(rowTags)
			}
			for t := range wanted {
				if !slices.Contains(rowTags, t) {
					h.order = -1 // не подходит по тегам
				}
			}
			h.Snippet = makeSnippet(texts, needle)
			h.nameMatch = needle != "" && strings.Contains(strings.ToLower(h.Name), strings.ToLower(needle))
			return h, nil
		})
		if err != nil {
			return nil, err
		}
		perType := 0
		for _, h := range found {
			if h.order < 0 {
				continue
			}
			hits = append(hits, h)
			if perType++; perType >= 50 {
				break
			}
		}
	}
	sort.SliceStable(hits, func(i, j int) bool {
		a, b := hits[i], hits[j]
		if a.nameMatch != b.nameMatch {
			return a.nameMatch
		}
		if a.order != b.order {
			return a.order < b.order
		}
		return strings.ToLower(a.Name) < strings.ToLower(b.Name)
	})
	return hits[:min(len(hits), limit)], nil
}

// commaList — значения через запятую без пустых, с обрезкой.
func commaList(v string, lower bool) []string {
	var out []string
	for _, part := range strings.Split(v, ",") {
		if part = pyStrip(part); part != "" {
			if lower {
				part = strings.ToLower(part)
			}
			out = append(out, part)
		}
	}
	return out
}

func (s *Server) searchRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /scenarios/{scenario_id}/search", s.searchInScenario)
	mux.HandleFunc("GET /scenarios/{scenario_id}/search/{$}", s.searchInScenario)
	mux.HandleFunc("GET /scenarios/{scenario_id}/mentions", s.suggestMentions)
	mux.HandleFunc("POST /scenarios/{scenario_id}/mentions/resolve", s.resolveMentions)
}

func (s *Server) searchInScenario(w http.ResponseWriter, r *http.Request) {
	_, sc, err := s.ScenarioRead(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	q := &query{r: r}
	limit := q.Int("limit", 50)
	if err := q.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	params := r.URL.Query()
	types := commaList(params.Get("types"), false)
	hits, err := s.searchScenario(r.Context(), sc.ID, params.Get("q"), types, commaList(params.Get("tags"), false), limit)
	s.answer(w, r, hits, err)
}

var mentionTypes = map[string]string{
	"npc": "npc", "item": "game_item", "character": "player_character", "location": "location", "note": "note",
}

func (s *Server) suggestMentions(w http.ResponseWriter, r *http.Request) {
	_, sc, err := s.ScenarioRead(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	q := &query{r: r}
	limit := q.Int("limit", 12)
	if err := q.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	kinds := commaList(r.URL.Query().Get("types"), true)
	var types []string
	for _, k := range kinds {
		if t, ok := mentionTypes[k]; ok {
			types = append(types, t)
		}
	}
	hits, err := s.searchScenario(r.Context(), sc.ID, r.URL.Query().Get("q"), types, nil, limit)
	out := []mentionHit{}
	for _, h := range hits {
		for kind, typ := range mentionTypes {
			if typ == h.Type && (len(kinds) == 0 || slices.Contains(kinds, kind)) {
				out = append(out, mentionHit{Kind: kind, ID: h.ID, Name: h.Name})
			}
		}
	}
	s.answer(w, r, out, err)
}

var mentionTables = map[string]string{
	"npc": "npc", "item": "game_item", "character": "player_character", "location": "location", "note": "note",
}

func (s *Server) resolveMentions(w http.ResponseWriter, r *http.Request) {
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
	b, err := ReadBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	type ref struct {
		kind string
		id   uuid.UUID
	}
	var refs []ref
	if b.Has("refs") && b.Raw("refs") == nil {
		b.bad("refs", "list_type", "Input should be a valid list")
	}
	for _, item := range b.Objects("refs") {
		item.Required("kind")
		item.Required("id")
		kind, id := item.Str("kind", false), item.UUID("id")
		if kind != nil && id != nil {
			refs = append(refs, ref{*kind, *id})
		}
	}
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	byKind := map[string][]uuid.UUID{}
	for _, rf := range refs {
		if _, ok := mentionTables[rf.kind]; ok {
			byKind[rf.kind] = append(byKind[rf.kind], rf.id)
		}
	}
	found := map[ref]string{}
	for kind, ids := range byKind {
		table := mentionTables[kind]
		rows, err := s.DB.Query(ctx, `SELECT id, coalesce(name, '') FROM `+table+` WHERE `+scopeWhere(table)+
			` AND id = ANY($2)`, sc.ID, ids)
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		for rows.Next() {
			var id uuid.UUID
			var name string
			if err := rows.Scan(&id, &name); err != nil {
				rows.Close()
				s.answer(w, r, nil, err)
				return
			}
			found[ref{kind, id}] = name
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			s.answer(w, r, nil, err)
			return
		}
	}
	out := []mentionHit{}
	for _, rf := range refs {
		if name, ok := found[rf]; ok {
			out = append(out, mentionHit{Kind: rf.kind, ID: rf.id, Name: name})
		}
	}
	s.answer(w, r, out, nil)
}
