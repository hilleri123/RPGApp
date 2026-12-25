package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// PDF сценария: GET /scenarios/{id}/export/pdf (app/infrastructure/pdf_export.py и
// templates/pdf/scenario.html). Те же разделы и тексты, что у Python; свёрстано своим
// движком (pdflayout.go), а не WeasyPrint. Блоки карточек дают правила (/print).

type printCard struct {
	entity          string
	name            string
	tags            []any
	master, players *string
	data            json.RawMessage
	template        bool
	html            string
}

type printExposure struct {
	name      string
	tags      []any
	npcs      []*printCard
	items     []*printCard
	obstacles []*printCard
}

type printLocation struct {
	id, parent      uuid.UUID
	hasParent       bool
	name            string
	tags            []any
	master, players *string
	exposures       []*printExposure
	children        []*printLocation
	number          string
}

type printBeat struct {
	name            string
	tags            []any
	players, master *string
	npcs            []*printCard
	exposures       []*printExposure
}

type printCharacter struct {
	card      *printCard
	shortDesc *string
	story     *string
	owned     []itemOut
}

type printNote struct {
	name    string
	tags    []any
	text    *string
	allowed json.RawMessage
}

type printCounter struct {
	name        string
	value       *int
	min, max    *int
	character   *string
	description *string
}

type printScenario struct {
	name       string
	author     *string // имя, почта или «—»; nil — автора нет
	created    *time.Time
	rule       *string
	locations  []*printLocation
	beats      []*printBeat
	npcs       []*printCard
	items      []*printCard
	characters []*printCharacter
	notes      []printNote
	counters   []printCounter
	cards      []*printCard // все карточки, о которых спросить правила
}

func decodeTags(raw []byte) []any {
	var out []any
	_ = json.Unmarshal(raw, &out)
	return out
}

func (p *printScenario) card(c *printCard) *printCard {
	p.cards = append(p.cards, c)
	return c
}

// cards — карточки из таблицы по условию, в порядке строк.
func (s *Server) printCards(ctx context.Context, p *printScenario, entity, sql string, arg any, template bool) ([]*printCard, error) {
	rows, err := s.DB.Query(ctx, sql, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*printCard{}
	for rows.Next() {
		c := &printCard{entity: entity, template: template}
		var tags, data []byte
		if err := rows.Scan(&c.name, &tags, &c.master, &c.players, &data); err != nil {
			return nil, err
		}
		c.tags, c.data = decodeTags(tags), data
		out = append(out, p.card(c))
	}
	return out, rows.Err()
}

const cardCols = `name, tags::text, description_for_master, description_for_players, data::text`

func (s *Server) printExposures(ctx context.Context, p *printScenario, column string, owner uuid.UUID) ([]*printExposure, error) {
	rows, err := s.DB.Query(ctx, `SELECT id, name, tags::text FROM scene_exposure WHERE `+column+` = $1 ORDER BY ctid`, owner)
	if err != nil {
		return nil, err
	}
	type row struct {
		id   uuid.UUID
		name string
		tags []byte
	}
	found, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		return x, r.Scan(&x.id, &x.name, &x.tags)
	})
	if err != nil {
		return nil, err
	}
	out := []*printExposure{}
	for _, x := range found {
		e := &printExposure{name: x.name, tags: decodeTags(x.tags)}
		npcs, err := s.printCards(ctx, p, "npc", `SELECT n.`+cardCols+` FROM scene_exposure_npc l JOIN npc n ON n.id = l.npc_id
			WHERE l.scene_exposure_id = $1 ORDER BY l.ctid`, x.id, false)
		if err != nil {
			return nil, err
		}
		tnpcs, err := s.printCards(ctx, p, "npc", `SELECT n.`+cardCols+` FROM scene_exposure_template_npc l
			JOIN npc n ON n.id = l.template_npc_id WHERE l.scene_exposure_id = $1 ORDER BY l.ctid`, x.id, true)
		if err != nil {
			return nil, err
		}
		items, err := s.printCards(ctx, p, "item", `SELECT i.`+cardCols+` FROM scene_exposure_item l JOIN game_item i ON i.id = l.item_id
			WHERE l.scene_exposure_id = $1 ORDER BY l.ctid`, x.id, false)
		if err != nil {
			return nil, err
		}
		titems, err := s.printCards(ctx, p, "item", `SELECT i.`+cardCols+` FROM scene_exposure_template_item l
			JOIN game_item i ON i.id = l.template_item_id WHERE l.scene_exposure_id = $1 ORDER BY l.ctid`, x.id, true)
		if err != nil {
			return nil, err
		}
		obstacles, err := s.printCards(ctx, p, "obstacle", `SELECT o.`+cardCols+` FROM scene_exposure_obstacle l
			JOIN obstacle o ON o.id = l.obstacle_id WHERE l.scene_exposure_id = $1 ORDER BY l.ctid`, x.id, false)
		if err != nil {
			return nil, err
		}
		e.npcs, e.items, e.obstacles = append(npcs, tnpcs...), append(items, titems...), obstacles
		out = append(out, e)
	}
	return out, nil
}

func (s *Server) loadPrint(ctx context.Context, id uuid.UUID) (*printScenario, error) {
	p := &printScenario{}
	var user *uuid.UUID
	if err := s.DB.QueryRow(ctx, `SELECT name, user_id, created, rule_id_str FROM scenario WHERE id = $1`, id).
		Scan(&p.name, &user, &p.created, &p.rule); err != nil {
		return nil, err
	}
	if user != nil {
		var full, email *string
		err := s.DB.QueryRow(ctx, `SELECT full_name, email FROM "user" WHERE id = $1`, *user).Scan(&full, &email)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
		case err != nil:
			return nil, err
		default:
			author := "—"
			if full != nil && *full != "" {
				author = *full
			} else if email != nil && *email != "" {
				author = *email
			}
			p.author = &author
		}
	}

	rows, err := s.DB.Query(ctx, `SELECT id, parent_location_id, name, tags::text, description_for_master,
		description_for_players FROM location WHERE scenario_id = $1 ORDER BY ctid`, id)
	if err != nil {
		return nil, err
	}
	locations, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*printLocation, error) {
		l := &printLocation{}
		var parent *uuid.UUID
		var tags []byte
		err := r.Scan(&l.id, &parent, &l.name, &tags, &l.master, &l.players)
		if parent != nil {
			l.parent, l.hasParent = *parent, true
		}
		l.tags = decodeTags(tags)
		return l, err
	})
	if err != nil {
		return nil, err
	}
	// Дерево и номера раньше вопросов к правилам: порядок вопросов — как у Python.
	byID := map[uuid.UUID]*printLocation{}
	for _, l := range locations {
		byID[l.id] = l
	}
	roots := []*printLocation{}
	for _, l := range locations {
		if parent, ok := byID[l.parent]; l.hasParent && ok {
			parent.children = append(parent.children, l)
		} else {
			roots = append(roots, l)
		}
	}
	var number func(list []*printLocation, prefix string) error
	number = func(list []*printLocation, prefix string) error {
		for i, l := range list {
			l.number = prefix + strconv.Itoa(i+1)
			if l.exposures, err = s.printExposures(ctx, p, "location_id", l.id); err != nil {
				return err
			}
			if err := number(l.children, l.number+"."); err != nil {
				return err
			}
		}
		return nil
	}
	if err := number(roots, ""); err != nil {
		return nil, err
	}
	p.locations = roots

	heroes, err := s.DB.Query(ctx, `SELECT c.id, c.name, c.tags::text, c.short_desc, c.story, c.data::text
		FROM character_scenario l JOIN player_character c ON c.id = l.character_id WHERE l.scenario_id = $1
		ORDER BY l.ctid`, id) // у Python порядок не задан и зависит от плана; у Go — как персонажей добавляли
	if err != nil {
		return nil, err
	}
	type hero struct {
		id uuid.UUID
		c  *printCharacter
	}
	found, err := pgx.CollectRows(heroes, func(r pgx.CollectableRow) (hero, error) {
		h := hero{c: &printCharacter{card: &printCard{entity: "character"}}}
		var tags, data []byte
		err := r.Scan(&h.id, &h.c.card.name, &tags, &h.c.shortDesc, &h.c.story, &data)
		h.c.card.tags, h.c.card.data = decodeTags(tags), data
		return h, err
	})
	if err != nil {
		return nil, err
	}
	for _, h := range found {
		containers, err := ownerContainers(ctx, s.DB, "character_id", h.id)
		if err != nil {
			return nil, err
		}
		if h.c.owned, err = ownedItems(ctx, s.DB, "character_id", h.id, containers); err != nil {
			return nil, err
		}
		p.card(h.c.card)
		p.characters = append(p.characters, h.c)
	}
	if p.npcs, err = s.printCards(ctx, p, "npc", `SELECT `+cardCols+` FROM npc WHERE scenario_id = $1 ORDER BY ctid`, id, false); err != nil {
		return nil, err
	}
	if p.items, err = s.printCards(ctx, p, "item", `SELECT `+cardCols+` FROM game_item WHERE scenario_id = $1 ORDER BY ctid`, id, false); err != nil {
		return nil, err
	}

	beats, err := s.DB.Query(ctx, `SELECT id, name, tags::text, text_for_players, text_for_master FROM story_beat
		WHERE scenario_id = $1 ORDER BY ctid`, id)
	if err != nil {
		return nil, err
	}
	type beatRow struct {
		id uuid.UUID
		b  *printBeat
	}
	beatRows, err := pgx.CollectRows(beats, func(r pgx.CollectableRow) (beatRow, error) {
		x := beatRow{b: &printBeat{}}
		var tags []byte
		err := r.Scan(&x.id, &x.b.name, &tags, &x.b.players, &x.b.master)
		x.b.tags = decodeTags(tags)
		return x, err
	})
	if err != nil {
		return nil, err
	}
	for _, x := range beatRows {
		if x.b.npcs, err = s.printCards(ctx, p, "npc", `SELECT n.`+cardCols+` FROM story_beat_npc l JOIN npc n ON n.id = l.npc_id
			WHERE l.story_beat_id = $1 ORDER BY l.ctid`, x.id, false); err != nil {
			return nil, err
		}
		if x.b.exposures, err = s.printExposures(ctx, p, "story_beat_id", x.id); err != nil {
			return nil, err
		}
		p.beats = append(p.beats, x.b)
	}

	notes, err := s.DB.Query(ctx, `SELECT name, tags::text, text, allowed_character_shown_json::text FROM note
		WHERE scenario_id = $1 ORDER BY ctid`, id)
	if err != nil {
		return nil, err
	}
	if p.notes, err = pgx.CollectRows(notes, func(r pgx.CollectableRow) (printNote, error) {
		var n printNote
		var tags, allowed []byte
		err := r.Scan(&n.name, &tags, &n.text, &allowed)
		n.tags, n.allowed = decodeTags(tags), allowed
		return n, err
	}); err != nil {
		return nil, err
	}
	counters, err := s.DB.Query(ctx, `SELECT k.name, k.value, k.min_value, k.max_value, c.name, k.description
		FROM counter k LEFT JOIN player_character c ON c.id = k.character_id WHERE k.scenario_id = $1 ORDER BY k.ctid`, id)
	if err != nil {
		return nil, err
	}
	if p.counters, err = pgx.CollectRows(counters, func(r pgx.CollectableRow) (printCounter, error) {
		var c printCounter
		return c, r.Scan(&c.name, &c.value, &c.min, &c.max, &c.character, &c.description)
	}); err != nil {
		return nil, err
	}
	return p, nil
}

// printBlocks — systems.printed: блоки карточек от правил. Молчат правила — PDF без блоков.
func (s *Server) printBlocks(ctx context.Context, p *printScenario) {
	if p.rule == nil || len(p.cards) == 0 {
		return
	}
	if _, ok := Systems[*p.rule]; !ok {
		return
	}
	type card struct {
		Entity string          `json:"entity"`
		Data   json.RawMessage `json:"data"`
	}
	ask := struct {
		System string `json:"system"`
		Cards  []card `json:"cards"`
	}{System: *p.rule}
	for _, c := range p.cards {
		data := c.data
		if !rawTruthy(data) {
			data = json.RawMessage("{}")
		}
		ask.Cards = append(ask.Cards, card{Entity: c.entity, Data: data})
	}
	var blocks []any
	if err := s.Rules.Ask(ctx, "/print", ask, &blocks); err != nil {
		return
	}
	for i, b := range blocks {
		if i >= len(p.cards) {
			break
		}
		if text, ok := b.(string); ok {
			p.cards[i].html = text
		}
	}
}

func (s *Server) exportPDF(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	q := &query{r: r}
	id, idErr := uuid.Parse(r.PathValue("scenario_id"))
	if idErr != nil {
		q.problems = append(q.problems, problem{Type: "uuid_parsing", Loc: []any{"path", "scenario_id"}, Msg: "Input should be a valid UUID"})
	}
	master := q.Bool("include_master")
	if err := q.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	sc, err := s.scenario(ctx, s.DB, id)
	if err == nil {
		_, err = s.RequireScenario(ctx, u, sc, PermRead, false)
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	p, err := s.loadPrint(ctx, id)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.printBlocks(ctx, p)
	notes := []string{}
	for _, n := range p.notes {
		if !rawTruthy(n.allowed) {
			continue
		}
		var v any
		if json.Unmarshal(n.allowed, &v) != nil || hasObject(v) {
			// repr словаря зависит от порядка ключей: с Python его печатает он, без Python Go
			// идёт по тексту колонки (JSON, не jsonb — порядок тот же, что прочёл Python).
			if !s.NoPython {
				s.toPython(w, r)
				return
			}
			text, ok := pyReprRaw(n.allowed)
			if !ok {
				s.brokenData(w, r, "кому показана заметка «"+n.name+"»")
				return
			}
			notes = append(notes, text)
			continue
		}
		notes = append(notes, pyReprJSON(v))
	}
	pdf, err := renderScenarioPDF(p, master == nil || *master, notes, time.Now())
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="scenario_%s.pdf"`, id))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(pdf)
}

func hasObject(v any) bool {
	switch x := v.(type) {
	case map[string]any:
		return true
	case []any:
		for _, it := range x {
			if hasObject(it) {
				return true
			}
		}
	}
	return false
}

// ─── вёрстка разделов ───

var (
	grey       = hexRGB("#888")
	tagFill    = hexRGB("#e8e8e8")
	blue       = hexRGB("#0066cc")
	purple     = hexRGB("#9b59b6")
	masterFill = hexRGB("#fff3cd")
	masterBar  = hexRGB("#e6a817")
	masterText = hexRGB("#b07a00")
	playerFill = hexRGB("#f5f5f5")
	ruleFill   = hexRGB("#f0f4ff")
	ruleBar    = hexRGB("#668")
	entityLine = hexRGB("#ddd")
	expoLine   = hexRGB("#ccd")
	expoFill   = hexRGB("#fafaff")
	noData     = hexRGB("#aaa")
	noteText   = hexRGB("#666")
	lineDark   = hexRGB("#333")
)

type scenarioPDF struct {
	*layout
	master bool
}

// text — значение поля так, как его вставил бы Jinja без экранирования: это HTML.
func (d *scenarioPDF) text(src string, size float64) { d.htmlBlocks(src, size, true) }

func (d *scenarioPDF) h1(text string, pageBreak bool) {
	if pageBreak {
		d.pending = 0
		if d.y > d.top+0.01 {
			d.newPage()
		}
	}
	d.gap(20 * 0.67 * ptMM)
	d.para([]run{{text: text, bold: true}}, 20, false)
	d.rule(lineDark, 3*pxMM, 8*pxMM)
	d.gap(20 * 0.67 * ptMM)
}

func (d *scenarioPDF) h3(runs []run) {
	d.gap(15 * pxMM)
	for i := range runs {
		runs[i].bold = true
	}
	d.para(runs, 13, false)
	d.gap(13 * ptMM)
}

func (d *scenarioPDF) tags(tags []any) {
	if len(tags) == 0 {
		return
	}
	runs := []run{}
	for _, t := range tags {
		runs = append(runs, run{text: pyStrOf(t), size: 9, chip: &tagFill})
	}
	d.para(runs, 11, false)
}

func (d *scenarioPDF) masterBox(text *string) {
	if !d.master || text == nil || *text == "" {
		return
	}
	d.open(frame{padL: 8 * pxMM, padR: 8 * pxMM, padT: 8 * pxMM, padB: 8 * pxMM, fill: &masterFill, bar: &masterBar, barW: 3 * pxMM}, 8*pxMM)
	d.htmlBlocks(" "+*text, 11, true, run{text: "Мастеру:", bold: true, color: &masterText})
	d.close(8 * pxMM)
}

func (d *scenarioPDF) playersBox(prefix string, text *string) {
	if text == nil || *text == "" {
		return
	}
	d.open(frame{padL: 8 * pxMM, padR: 8 * pxMM, padT: 8 * pxMM, padB: 8 * pxMM, fill: &playerFill}, 8*pxMM)
	d.htmlBlocks(prefix+*text, 11, true)
	d.close(8 * pxMM)
}

func (d *scenarioPDF) ruleData(block string) {
	if block == "" {
		return
	}
	d.open(frame{padL: 10 * pxMM, padR: 10 * pxMM, padT: 6 * pxMM, padB: 6 * pxMM, fill: &ruleFill, bar: &ruleBar, barW: 3 * pxMM}, 8*pxMM)
	d.htmlBlocks(block, 10, false)
	d.close(8 * pxMM)
}

func (d *scenarioPDF) label(text string, marginTop float64) {
	d.gap(marginTop)
	d.para([]run{{text: text, bold: true}}, 11, false)
}

func entityFrame() frame {
	return frame{padL: 10 * pxMM, padR: 10 * pxMM, padT: 8 * pxMM, padB: 8 * pxMM, border: &entityLine, borderW: 1 * pxMM}
}

func (d *scenarioPDF) entity(c *printCard) {
	d.keep(func() {
		d.open(entityFrame(), 12*pxMM)
		d.para([]run{{text: c.name, bold: true}}, 11, false)
		if c.template {
			d.para([]run{{text: " [шаблон]", size: 8, color: &grey}}, 11, false)
		}
		d.tags(c.tags)
		d.masterBox(c.master)
		d.playersBox("", c.players)
		d.ruleData(c.html)
		d.close(12 * pxMM)
	})
}

func (d *scenarioPDF) exposures(list []*printExposure) {
	for _, e := range list {
		d.open(frame{padL: 8 * pxMM, padR: 8 * pxMM, padT: 8 * pxMM, padB: 8 * pxMM, fill: &expoFill,
			border: &expoLine, borderW: 1 * pxMM}, 10*pxMM)
		d.para([]run{{text: "📋 " + e.name, bold: true, size: 10}}, 10, false)
		if len(e.tags) > 0 {
			parts := make([]string, len(e.tags))
			for i, t := range e.tags {
				parts[i] = pyStrOf(t)
			}
			d.para([]run{{text: joinComma(parts), size: 9, color: &grey}}, 9, false)
		}
		if len(e.npcs) > 0 {
			d.label("NPC:", 6*pxMM)
			for _, n := range e.npcs {
				d.entity(n)
			}
		}
		if len(e.items) > 0 {
			d.label("Предметы:", 6*pxMM)
			for _, it := range e.items {
				d.entity(it)
			}
		}
		if len(e.obstacles) > 0 {
			d.label("Препятствия:", 6*pxMM)
			for _, o := range e.obstacles {
				d.entity(o)
			}
		}
		d.close(10 * pxMM)
	}
}

func joinComma(parts []string) string {
	var b bytes.Buffer
	for i, p := range parts {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(p)
	}
	return b.String()
}

func (d *scenarioPDF) locations(list []*printLocation) {
	for _, l := range list {
		d.open(frame{padL: 14 * pxMM, padR: 10 * pxMM, padT: 10 * pxMM, padB: 10 * pxMM, bar: &blue, barW: 4 * pxMM}, 16*pxMM)
		d.h3([]run{{text: l.number + ".", color: &blue}, {text: " " + l.name}})
		d.tags(l.tags)
		d.masterBox(l.master)
		d.playersBox("<b>Игрокам:</b> ", l.players)
		if len(l.exposures) > 0 {
			d.label("Экспозиции:", 10*pxMM)
			d.exposures(l.exposures)
		}
		d.locations(l.children)
		d.close(16 * pxMM)
	}
}

func (d *scenarioPDF) noData(text string) {
	d.gap(11 * ptMM)
	d.para([]run{{text: text, italic: true, size: 10, color: &noData}}, 10, false)
}

func (d *scenarioPDF) table(head []string, rows [][]string) {
	cells := [][]cellHTML{{}}
	for _, h := range head {
		cells[0] = append(cells[0], cellHTML{runs: []run{{text: h, bold: true}}, head: true})
	}
	for _, row := range rows {
		line := []cellHTML{}
		for _, c := range row {
			line = append(line, cellHTML{runs: textRuns(c)})
		}
		cells = append(cells, line)
	}
	d.layout.table(cells, 10)
}

// textRuns — текст ячейки, вставленный как HTML.
func textRuns(src string) []run { return htmlInline(src) }

func textOrDash(s *string) string {
	if s == nil || *s == "" {
		return "—"
	}
	return *s
}

func intOrDash(n *int) string {
	if n == nil {
		return "—"
	}
	return strconv.Itoa(*n)
}

func renderScenarioPDF(p *printScenario, master bool, notes []string, now time.Time) ([]byte, error) {
	d := &scenarioPDF{layout: newLayout(), master: master}
	d.f.SetTitle(p.name, true)
	d.f.SetCreationDate(now)
	d.f.SetModificationDate(now)

	// Титул по центру страницы.
	title := func() {
		d.para([]run{{text: p.name, bold: true}}, 36, true)
		d.gap(12 * pxMM)
		if p.author != nil {
			d.para([]run{{text: "Автор:", bold: true}, {text: " " + *p.author}}, 14, true)
		}
		if p.created != nil {
			d.para([]run{{text: "Создан:", bold: true}, {text: " " + p.created.UTC().Format("02.01.2006")}}, 14, true)
		}
		if p.rule != nil && *p.rule != "" {
			d.para([]run{{text: "Правила:", bold: true}, {text: " " + *p.rule}}, 14, true)
		}
		d.gap(30 * pxMM)
		d.para([]run{{text: "Сгенерировано: " + now.Format("2006-01-02T15:04:05.000000"), size: 10, color: &grey}}, 14, true)
	}
	d.measure = true
	start := d.y
	title()
	height := d.y - start
	d.measure, d.y, d.pending = false, start, 0
	if free := (d.bottom - d.top) * 0.8; height < free {
		d.y += (free - height) / 2
	}
	title()

	d.newPage()
	d.h1("Оглавление", false)
	toc := []string{"1. Локации", "2. Story Beats", "3. NPC", "4. Предметы", "5. Персонажи"}
	if len(p.notes) > 0 {
		toc = append(toc, "6. Заметки")
	}
	if len(p.counters) > 0 {
		toc = append(toc, "7. Счётчики")
	}
	for _, t := range toc {
		d.open(frame{padL: 2 * 11 * ptMM}, 4*pxMM)
		d.para([]run{{text: t}}, 11, false)
		d.close(4 * pxMM)
	}

	d.h1("1. Локации", true)
	if len(p.locations) > 0 {
		d.locations(p.locations)
	} else {
		d.noData("Локаций нет")
	}

	d.h1("2. Story Beats", true)
	if len(p.beats) == 0 {
		d.noData("Story beats отсутствуют")
	}
	for i, b := range p.beats {
		d.open(frame{padL: 10 * pxMM, padR: 10 * pxMM, padT: 10 * pxMM, padB: 10 * pxMM, bar: &purple, barW: 4 * pxMM}, 14*pxMM)
		d.h3([]run{{text: "#" + strconv.Itoa(i+1), color: &purple}, {text: " " + b.name}})
		d.tags(b.tags)
		d.playersBox("", b.players)
		d.masterBox(b.master)
		if len(b.npcs) > 0 {
			d.label("NPC бита:", 8*pxMM)
			for _, n := range b.npcs {
				d.entity(n)
			}
		}
		if len(b.exposures) > 0 {
			d.label("Экспозиции:", 8*pxMM)
			d.exposures(b.exposures)
		}
		d.close(14 * pxMM)
	}

	d.h1("3. NPC", true)
	if len(p.npcs) == 0 {
		d.noData("NPC нет")
	}
	for _, n := range p.npcs {
		d.entity(n)
	}

	d.h1("4. Предметы", true)
	if len(p.items) == 0 {
		d.noData("Предметов нет")
	}
	for _, it := range p.items {
		d.entity(it)
	}

	d.h1("5. Персонажи", true)
	if len(p.characters) == 0 {
		d.noData("Персонажей нет")
	}
	for _, c := range p.characters {
		d.keep(func() {
			d.open(entityFrame(), 12*pxMM)
			d.h3([]run{{text: c.card.name}})
			d.tags(c.card.tags)
			if c.shortDesc != nil && *c.shortDesc != "" {
				d.gap(11 * ptMM)
				d.text(*c.shortDesc, 11)
				d.gap(11 * ptMM)
			}
			d.playersBox("", c.story)
			d.ruleData(c.card.html)
			if len(c.owned) > 0 {
				d.label("Предметы:", 8*pxMM)
				rows := [][]string{}
				for _, it := range c.owned {
					rows = append(rows, []string{it.Name, textOrDash(it.DescriptionForPlayers)})
				}
				d.table([]string{"Название", "Описание игрокам"}, rows)
			}
			d.close(12 * pxMM)
		})
	}

	if len(p.notes) > 0 {
		d.h1("6. Заметки", true)
		shown := 0
		for _, n := range p.notes {
			d.keep(func() {
				d.open(entityFrame(), 12*pxMM)
				d.para([]run{{text: n.name, bold: true}}, 11, false)
				d.tags(n.tags)
				d.playersBox("", n.text)
				if rawTruthy(n.allowed) {
					d.gap(9 * ptMM)
					d.para([]run{{text: "Видно персонажам: " + notes[shown], size: 9, color: &noteText}}, 9, false)
					d.gap(9 * ptMM)
				}
				d.close(12 * pxMM)
			})
			if rawTruthy(n.allowed) {
				shown++
			}
		}
	}

	if len(p.counters) > 0 {
		d.h1("7. Счётчики", true)
		rows := [][]string{}
		for _, c := range p.counters {
			hero := "—"
			if c.character != nil {
				hero = *c.character
			}
			rows = append(rows, []string{c.name, intOrDash(c.value), intOrDash(c.min), intOrDash(c.max),
				hero, textOrDash(c.description)})
		}
		d.table([]string{"Название", "Значение", "Мин", "Макс", "Персонаж", "Описание"}, rows)
	}

	var out bytes.Buffer
	if err := d.f.Output(&out); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
