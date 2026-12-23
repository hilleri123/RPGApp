package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Ход сыгранной игры без речи — GET /internal/games/{id}/course (services/game_course.py). Отсюда
// сервис transcript собирает пересказ и PDF: речь он вплетает сам, а ядро отдаёт правила, имена,
// журнал, хронику и получателей.

func (s *Server) courseRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /internal/games/{session_id}/course", s.gameCourse)
}

var coursePalette = []string{"1F5F8B", "8B2F1F", "2F7A3D", "6B3F8B", "8B6A1F", "1F7A7A", "8B1F5A", "4A4A4A"}

const masterTitle, masterColor = "Мастер", "4A4A4A"

type courseEntry struct {
	At       pyTime   `json:"at"`
	Kind     string   `json:"kind"`
	Who      string   `json:"who"`
	Text     string   `json:"text"`
	Lines    []string `json:"lines"`
	Color    string   `json:"color"`
	GameTime *string  `json:"game_time"`
	at       time.Time
}

type coursePerson struct {
	Name      string `json:"name"`
	Role      string `json:"role"`
	Character string `json:"character"`
	Color     string `json:"color"`
}

type courseVoice struct {
	Name  string `json:"name"`
	Color string `json:"color"`
}

type courseMark struct {
	At       pyTime `json:"at"`
	GameTime string `json:"game_time"`
}

type courseContainer struct {
	Name  string   `json:"name"`
	Items []string `json:"items"`
}

type courseCard struct {
	Name       string            `json:"name"`
	Player     string            `json:"player"`
	Color      string            `json:"color"`
	Rows       [][2]string       `json:"rows"`
	Containers []courseContainer `json:"containers"`
	Wallet     string            `json:"wallet"`
}

type courseOut struct {
	Title      string                 `json:"title"`
	Scenario   string                 `json:"scenario"`
	StartedAt  *pyTime                `json:"started_at"`
	FinishedAt *pyTime                `json:"finished_at"`
	People     []coursePerson         `json:"people"`
	Voices     map[string]courseVoice `json:"voices"`
	Marks      []courseMark           `json:"marks"`
	Entries    []courseEntry          `json:"entries"`
	Characters []courseCard           `json:"characters"`
	Recipients map[string]any         `json:"recipients"`
}

var lightHex3, lightHex6 = regexp.MustCompile(`^[0-9a-fA-F]{3}$`), regexp.MustCompile(`^[0-9a-fA-F]{6}$`)

// colorHex — цвет игрока для печати. Слишком светлый на бумаге не виден — берётся запасной.
func colorHex(value *string, fallback string) string {
	raw := ""
	if value != nil {
		raw = strings.TrimLeft(strings.TrimSpace(*value), "#")
	}
	if lightHex3.MatchString(raw) {
		var b strings.Builder
		for _, ch := range raw {
			b.WriteRune(ch)
			b.WriteRune(ch)
		}
		raw = b.String()
	}
	if !lightHex6.MatchString(raw) {
		return fallback
	}
	channel := func(i int) float64 {
		v, _ := strconv.ParseUint(raw[i:i+2], 16, 8)
		return float64(v) / 255
	}
	if 0.2126*channel(0)+0.7152*channel(2)+0.0722*channel(4) > 0.72 {
		return fallback
	}
	return strings.ToUpper(raw)
}

var entityLink = regexp.MustCompile(`\[//([a-z_]+):([0-9a-fA-F-]{36})(?:\|([^\]]*))?\]`)
var spaces = regexp.MustCompile(`\s+`)

// cleanText — clean_text: ссылки на сущности → их имена, лишние пробелы прочь.
func cleanText(text *string, names map[string]string) string {
	value := ""
	if text != nil {
		value = *text
	}
	value = entityLink.ReplaceAllStringFunc(value, func(link string) string {
		m := entityLink.FindStringSubmatch(link)
		if m[3] != "" {
			return m[3]
		}
		return names[strings.ToLower(m[2])]
	})
	return strings.TrimSpace(spaces.ReplaceAllString(value, " "))
}

var outcomeTitles = map[string]string{
	"hit_10_plus": "10+, полный успех", "hit_7_9": "7–9, частичный успех", "miss": "6−, провал",
	"miss_6_minus": "6−, провал", "success": "успех", "failure": "провал",
}

// pyRepr — str() у Python для значения из JSON.
func pyRepr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return "False"
	case json.Number:
		return x.String()
	}
	raw, _ := json.Marshal(v)
	return string(raw)
}

// rollLine — roll_line: «2d6: 6 + 2 = 10 — 10+, полный успех».
func rollLine(roll map[string]any) string {
	var dice []string
	for _, d := range asList(roll["dice"]) {
		if d != nil {
			dice = append(dice, pyRepr(d))
		}
	}
	var parts []string
	if len(dice) > 0 {
		prefix := ""
		if truthy(roll["expression"]) {
			prefix = pyRepr(roll["expression"]) + ": "
		}
		parts = append(parts, prefix+strings.Join(dice, " + ")+" = "+pyRepr(roll["total"]))
	} else if roll["total"] != nil {
		parts = append(parts, "итог "+pyRepr(roll["total"]))
	}
	outcome := ""
	if truthy(roll["outcome"]) {
		outcome = pyRepr(roll["outcome"])
	}
	if outcome != "" {
		title, ok := outcomeTitles[outcome]
		if !ok {
			title = strings.ReplaceAll(outcome, "_", " ")
		}
		parts = append(parts, title)
	}
	return strings.Join(parts, " — ")
}

func strOr(v any) string {
	if !truthy(v) {
		return ""
	}
	return pyRepr(v)
}

// actionActor — первый участник хода, кроме мастера; иначе тот, кто его начал.
func actionActor(body map[string]any) string {
	participants := asMap(body["participants"])
	gm := strOr(participants["gmUserId"])
	for _, user := range asList(body["participantIds"]) {
		if pyRepr(user) != gm {
			return pyRepr(user)
		}
	}
	return strOr(participants["initiatorUserId"])
}

type described struct {
	at         time.Time
	who, color string
	title      string
	lines      []string
	rollSeeds  []string
}

type who struct{ name, color string }

// buildTimeline — build_timeline: журнал, ходы и хроника одной лентой по времени.
func buildTimeline(logLines []map[string]any, actions []described, notes []courseEntry, whoOf map[string]who) []courseEntry {
	var entries []courseEntry
	shownSeeds := map[string]bool{}
	for _, a := range actions {
		for _, seed := range a.rollSeeds {
			shownSeeds[seed] = true
		}
		entries = append(entries, courseEntry{at: a.at, Kind: "action", Who: a.who, Color: a.color, Text: a.title,
			Lines: orEmpty(a.lines)})
	}
	type rolled struct {
		user  string
		at    time.Time
		dice  string
		total any
	}
	var rolledAt []rolled
	var shown []rolled
	dtOf := func(b map[string]any) (time.Time, bool) {
		text, ok := b["dt"].(string)
		if !ok || text == "" {
			return time.Time{}, false
		}
		return pyDatetime(text)
	}
	sorted := append([]map[string]any(nil), logLines...)
	sort.SliceStable(sorted, func(i, j int) bool {
		a, _ := dtOf(sorted[i])
		b, _ := dtOf(sorted[j])
		return a.Before(b)
	})
	near := func(a, b time.Time, seconds float64) bool {
		d := a.Sub(b).Seconds()
		return d <= seconds && d >= -seconds
	}
	for _, body := range sorted {
		at, ok := dtOf(body)
		if !ok {
			continue
		}
		user := strOr(body["user_id"])
		w := whoOf[user]
		switch body["log_type"] {
		case "roll":
			rolledAt = append(rolledAt, rolled{user: user, at: at})
			if seed := strOr(body["seed"]); seed != "" && shownSeeds[seed] {
				continue
			}
			// Один бросок иногда пишется в журнал дважды (под именем и как «свободный бросок»).
			dice, _ := json.Marshal(body["dice"])
			if body["dice"] == nil {
				dice = []byte("[]")
			}
			total := pyRepr(body["total"])
			duplicate := false
			for _, r := range shown {
				if r.user == user && r.dice == string(dice) && r.total == total && near(at, r.at, 3) {
					duplicate = true
				}
			}
			if duplicate {
				continue
			}
			shown = append(shown, rolled{user: user, at: at, dice: string(dice), total: total})
			title := "Бросок"
			if truthy(body["title"]) {
				title = pyRepr(body["title"])
			}
			entries = append(entries, courseEntry{at: at, Kind: "roll", Who: w.name, Color: w.color, Text: title,
				Lines: []string{rollLine(body)}})
		case "action_text":
			text := strings.TrimSpace(strOr(body["text"]))
			if text == "" {
				continue
			}
			// «7-9 hit: 2+5 +0 = 7» — подпись к броску, который уже есть в ленте.
			caption := false
			for _, t := range asList(body["tags"]) {
				if t == "roll" {
					caption = true
				}
			}
			if caption {
				skip := false
				for _, r := range rolledAt {
					if r.user == user && near(at, r.at, 5) {
						skip = true
					}
				}
				if skip {
					continue
				}
			}
			entries = append(entries, courseEntry{at: at, Kind: "note", Who: w.name, Color: w.color, Text: text, Lines: []string{}})
		}
	}
	for _, n := range notes {
		if strings.TrimSpace(n.Text) != "" {
			n.Text = strings.TrimSpace(n.Text)
			entries = append(entries, n)
		}
	}
	order := map[string]int{"note": 0, "action": 1, "roll": 2}
	sort.SliceStable(entries, func(i, j int) bool {
		if !entries[i].at.Equal(entries[j].at) {
			return entries[i].at.Before(entries[j].at)
		}
		return order[entries[i].Kind] < order[entries[j].Kind]
	})
	for i := range entries {
		entries[i].At = pyTime(entries[i].at)
	}
	return orEmpty(entries)
}

func (s *Server) gameCourse(w http.ResponseWriter, r *http.Request) {
	if err := s.requireService(r, "games"); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "session_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := s.collectCourse(r.Context(), id)
	s.answer(w, r, out, err)
}

type courseGame struct {
	id                         uuid.UUID
	name                       *string
	scenario, launched, master *uuid.UUID
	created, finished          *time.Time
	chat, thread               *int64
}

func (s *Server) collectCourse(ctx context.Context, id uuid.UUID) (*courseOut, error) {
	var g courseGame
	err := s.DB.QueryRow(ctx, `SELECT id, name, scenario_id, launched_scenario_id, master_id, created_at, finished_at,
		telegram_chat_id, telegram_thread_id FROM game_session WHERE id = $1`, id).
		Scan(&g.id, &g.name, &g.scenario, &g.launched, &g.master, &g.created, &g.finished, &g.chat, &g.thread)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, failure{status: http.StatusGone, detail: "Игры больше нет"}
	}
	if err != nil {
		return nil, err
	}
	db := s.DB
	var rule string
	var scenarioName *string
	var scenarioRule *string
	hasScenario := false
	if g.scenario != nil {
		err := db.QueryRow(ctx, `SELECT name, rule_id_str FROM scenario WHERE id = $1`, *g.scenario).
			Scan(&scenarioName, &scenarioRule)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		hasScenario = err == nil
		if checked, err := checkedRule(scenarioRule); err == nil {
			rule = checked
		}
	}
	heroes, heroOrder, names, err := s.sessionNames(ctx, g)
	if err != nil {
		return nil, err
	}

	fullName := func(user *uuid.UUID) (*string, error) {
		if user == nil {
			return nil, nil
		}
		var name *string
		err := db.QueryRow(ctx, `SELECT full_name FROM "user" WHERE id = $1`, *user).Scan(&name)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return name, err
	}
	masterName, err := fullName(g.master)
	if err != nil {
		return nil, err
	}
	people := []coursePerson{{Name: orDefault(nonEmpty(masterName), "Мастер"), Role: masterTitle, Color: masterColor}}
	whoOf := map[string]who{}
	if g.master != nil {
		whoOf[g.master.String()] = who{masterTitle, masterColor}
	}

	type playerRow struct {
		name, color     *string
		user, character *uuid.UUID
		snapshot        map[string]any
	}
	rows, err := db.Query(ctx, `SELECT name, color, user_id, character_id, finished_with_character_data::text,
		character_snapshot::text FROM player WHERE game_session_id = $1 ORDER BY ctid`, id)
	if err != nil {
		return nil, err
	}
	players, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (playerRow, error) {
		var p playerRow
		var finished, snapshot *string
		err := r.Scan(&p.name, &p.color, &p.user, &p.character, &finished, &snapshot)
		p.snapshot = jsonObject(finished)
		if len(p.snapshot) == 0 {
			p.snapshot = jsonObject(snapshot)
		}
		return p, err
	})
	if err != nil {
		return nil, err
	}
	colorOfHero := map[string]string{}
	for i, p := range players {
		character := strOr(p.snapshot["name"])
		color := colorHex(p.color, coursePalette[i%len(coursePalette)])
		userName, err := fullName(p.user)
		if err != nil {
			return nil, err
		}
		name := orDefault(nonEmpty(userName), orDefault(nonEmpty(p.name), "Игрок"))
		people = append(people, coursePerson{Name: name, Role: "Игрок", Character: character, Color: color})
		if p.user != nil {
			shown := character
			if shown == "" {
				shown = name
			}
			whoOf[p.user.String()] = who{shown, color}
		}
		if p.character != nil {
			colorOfHero[p.character.String()] = color
		}
	}
	voices := map[string]courseVoice{}
	for _, hero := range heroOrder {
		voices["character:"+hero] = courseVoice{Name: heroes[hero], Color: colorOfHero[hero]}
	}
	voices["master"] = courseVoice{Name: masterTitle, Color: masterColor}

	logLines, err := s.sessionBodies(ctx, `SELECT body::text FROM session_log_line WHERE session_id = $1 ORDER BY ctid`, id)
	if err != nil {
		return nil, err
	}
	rollTime := map[string]time.Time{}
	for _, body := range logLines.bodies {
		if body["log_type"] == "roll" && truthy(body["seed"]) {
			if text, ok := body["dt"].(string); ok {
				if at, ok := pyDatetime(text); ok {
					rollTime[pyRepr(body["seed"])] = at
				}
			}
		}
	}
	played, err := s.sessionBodies(ctx, `SELECT body::text, changed_at FROM session_action WHERE session_id = $1 ORDER BY ctid`, id)
	if err != nil {
		return nil, err
	}
	var done []map[string]any
	var doneAt []time.Time
	for i, body := range played.bodies {
		if body["status"] == "completed" {
			done = append(done, body)
			doneAt = append(doneAt, played.times[i])
		}
	}
	toldActions := make([]map[string]any, len(done))
	toldCharacters := make([][][2]string, len(players))
	if rule != "" {
		ask := map[string]any{"system": rule, "names": names}
		acts := []any{}
		for _, a := range done {
			acts = append(acts, map[string]any{"actionKey": a["actionKey"], "workflow": a["workflow"]})
		}
		chars := []any{}
		for _, p := range players {
			data := asMap(p.snapshot["data"])
			if !truthy(p.snapshot["data"]) {
				data = map[string]any{}
			}
			chars = append(chars, map[string]any{"name": strOr(p.snapshot["name"]), "data": data})
		}
		ask["actions"], ask["characters"] = acts, chars
		var told struct {
			Actions    []map[string]any `json:"actions"`
			Characters [][][]any        `json:"characters"`
		}
		// Молчание сервиса правил не глотаем: transcript получит 503 и придёт за ходом игры ещё раз.
		if err := s.Rules.Ask(ctx, "/report", ask, &told); err != nil {
			return nil, err
		}
		for i := range toldActions {
			if i < len(told.Actions) {
				toldActions[i] = told.Actions[i]
			}
		}
		for i := range toldCharacters {
			toldCharacters[i] = [][2]string{}
			if i < len(told.Characters) {
				for _, row := range told.Characters[i] {
					if len(row) == 2 {
						toldCharacters[i] = append(toldCharacters[i], [2]string{pyRepr(row[0]), pyRepr(row[1])})
					}
				}
			}
		}
	}
	var actions []described
	for i, body := range done {
		d := toldActions[i]
		if len(d) == 0 {
			continue
		}
		var seeds []string
		var at *time.Time
		for _, raw := range asList(d["roll_seeds"]) {
			if !truthy(raw) {
				continue
			}
			seeds = append(seeds, pyRepr(raw))
			if t, ok := rollTime[pyRepr(raw)]; ok && (at == nil || t.Before(*at)) {
				t := t
				at = &t
			}
		}
		when := doneAt[i]
		if at != nil {
			when = *at
		}
		w := whoOf[actionActor(body)]
		var lines []string
		for _, l := range asList(d["lines"]) {
			lines = append(lines, pyRepr(l))
		}
		actions = append(actions, described{at: when, who: w.name, color: w.color, title: strOr(d["title"]),
			lines: lines, rollSeeds: seeds})
	}

	var notes []courseEntry
	worlds := []uuid.UUID{}
	for _, sc := range []*uuid.UUID{g.launched, g.scenario} {
		if sc != nil {
			worlds = append(worlds, *sc)
		}
	}
	if len(worlds) > 0 && g.created != nil {
		sql := `SELECT kind, text, game_time, real_at FROM chronicle_line WHERE scenario_id = ANY($1) AND real_at >= $2`
		args := []any{worlds, *g.created}
		if g.finished != nil {
			sql += ` AND real_at <= $3`
			args = append(args, *g.finished)
		}
		rows, err := db.Query(ctx, sql+` ORDER BY ctid`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var kind, text, gameTime *string
			var at time.Time
			if err := rows.Scan(&kind, &text, &gameTime, &at); err != nil {
				rows.Close()
				return nil, err
			}
			k := orDefault(kind, "")
			if strings.HasPrefix(k, "plugin:") || strings.Contains(k, "move") || strings.Contains(k, "roll") {
				continue // ходы и опыт уже есть в ленте из действий
			}
			notes = append(notes, courseEntry{at: at, Kind: "note", Text: cleanText(text, names), GameTime: gameTime,
				Lines: []string{}})
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	entries := buildTimeline(logLines.bodies, actions, notes, whoOf)

	var currencies []currency
	if g.scenario != nil {
		if currencies, err = s.currencies(ctx, db, *g.scenario); err != nil {
			s.Log.Error("ход игры: валюты", "err", err)
			currencies = nil
		}
	}
	cards := []courseCard{}
	for i, p := range players {
		if !truthy(p.snapshot["name"]) {
			continue
		}
		name := pyRepr(p.snapshot["name"])
		card := courseCard{Name: name, Color: colorHex(p.color, coursePalette[i%len(coursePalette)]),
			Rows: orEmpty(toldCharacters[i]), Containers: []courseContainer{}}
		for _, person := range people[1:] {
			if person.Character == name {
				card.Player = person.Name
				break
			}
		}
		if p.character != nil {
			if card.Containers, err = courseContainers(ctx, db, *p.character); err != nil {
				return nil, err
			}
			if card.Wallet, err = courseWallet(ctx, db, *p.character, currencies); err != nil {
				return nil, err
			}
		}
		cards = append(cards, card)
	}

	marks := []courseMark{}
	rows, err = db.Query(ctx, `SELECT real_at, game_time FROM game_time_mark WHERE session_id = $1 ORDER BY real_at ASC`, id)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var at time.Time
		var gameTime string
		if err := rows.Scan(&at, &gameTime); err != nil {
			rows.Close()
			return nil, err
		}
		marks = append(marks, courseMark{At: pyTime(at), GameTime: gameTime})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	recipients, err := s.courseRecipients(ctx, g)
	if err != nil {
		return nil, err
	}
	title := "Игра"
	switch {
	case nonEmpty(g.name) != nil:
		title = *g.name
	case hasScenario:
		title = orDefault(scenarioName, "")
	}
	return &courseOut{
		Title: title, Scenario: orDefault(scenarioName, ""), StartedAt: timeOrNil(g.created), FinishedAt: timeOrNil(g.finished),
		People: people, Voices: voices, Marks: marks, Entries: entries, Characters: cards, Recipients: recipients,
	}, nil
}

func nonEmpty(s *string) *string {
	if s == nil || *s == "" {
		return nil
	}
	return s
}

type bodyRows struct {
	bodies []map[string]any
	times  []time.Time
}

// sessionBodies — тела строк игры; вторая колонка, если есть, — время правки.
func (s *Server) sessionBodies(ctx context.Context, sql string, id uuid.UUID) (bodyRows, error) {
	var out bodyRows
	rows, err := s.DB.Query(ctx, sql, id)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	withTime := len(rows.FieldDescriptions()) > 1
	for rows.Next() {
		var raw *string
		var at *time.Time
		dest := []any{&raw}
		if withTime {
			dest = append(dest, &at)
		}
		if err := rows.Scan(dest...); err != nil {
			return out, err
		}
		var body map[string]any
		if raw == nil || decodeNumbers([]byte(*raw), &body) != nil || body == nil {
			continue
		}
		out.bodies = append(out.bodies, body)
		if at != nil {
			out.times = append(out.times, *at)
		} else {
			out.times = append(out.times, time.Time{})
		}
	}
	return out, rows.Err()
}

// sessionNames — id → имя: отдельно персонажи (по порядку), отдельно всё, на что ссылается текст.
func (s *Server) sessionNames(ctx context.Context, g courseGame) (map[string]string, []string, map[string]string, error) {
	heroes, names := map[string]string{}, map[string]string{}
	var order []string
	worlds := []uuid.UUID{}
	for _, sc := range []*uuid.UUID{g.scenario, g.launched} {
		if sc != nil {
			worlds = append(worlds, *sc)
		}
	}
	if len(worlds) == 0 {
		return heroes, order, names, nil
	}
	queries := []string{
		`SELECT pc.id, pc.name FROM player_character pc JOIN character_scenario cs ON cs.character_id = pc.id
			WHERE cs.scenario_id = ANY($1) ORDER BY pc.ctid`,
		`SELECT id, name FROM npc WHERE scenario_id = ANY($1) ORDER BY ctid`,
		`SELECT id, name FROM location WHERE scenario_id = ANY($1) ORDER BY ctid`,
	}
	for i, sql := range queries {
		rows, err := s.DB.Query(ctx, sql, worlds)
		if err != nil {
			return nil, nil, nil, err
		}
		for rows.Next() {
			var id uuid.UUID
			var name *string
			if err := rows.Scan(&id, &name); err != nil {
				rows.Close()
				return nil, nil, nil, err
			}
			if name == nil || *name == "" {
				continue
			}
			key := id.String()
			names[key] = *name
			if i == 0 {
				if _, seen := heroes[key]; !seen {
					order = append(order, key)
				}
				heroes[key] = *name
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, nil, nil, err
		}
	}
	return heroes, order, names, nil
}

func courseContainers(ctx context.Context, q querier, character uuid.UUID) ([]courseContainer, error) {
	rows, err := q.Query(ctx, `SELECT i.id, i.name, g.name, l.qty FROM inventory i
		LEFT JOIN inventory_item l ON l.inventory_id = i.id LEFT JOIN game_item g ON g.id = l.item_id
		WHERE i.character_id = $1 ORDER BY i.sort_order, i.name, i.id, l.id`, character)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []courseContainer{}
	var current *uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		var name, item *string
		var qty *int
		if err := rows.Scan(&id, &name, &item, &qty); err != nil {
			return nil, err
		}
		if current == nil || *current != id {
			current = &id
			out = append(out, courseContainer{Name: orDefault(nonEmpty(name), "Вещи")})
		}
		if item == nil || *item == "" {
			continue
		}
		c := &out[len(out)-1]
		if qty != nil && *qty > 1 {
			c.Items = append(c.Items, fmt.Sprintf("%s ×%d", *item, *qty))
		} else {
			c.Items = append(c.Items, *item)
		}
	}
	kept := []courseContainer{}
	for _, c := range out {
		if len(c.Items) > 0 {
			sort.Strings(c.Items)
			kept = append(kept, c)
		}
	}
	return kept, rows.Err()
}

func courseWallet(ctx context.Context, q querier, character uuid.UUID, currencies []currency) (string, error) {
	var data *string
	err := q.QueryRow(ctx, `SELECT data::text FROM wallet WHERE character_id = $1 ORDER BY ctid LIMIT 1`, character).Scan(&data)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	titles := map[string]string{}
	for _, c := range currencies {
		title := c.Title
		if title == "" {
			title = c.ID
		}
		titles[c.ID] = title
	}
	var parts []string
	for _, kv := range parseOrdered(nonEmptyRaw(parseOrdered(data).get("balances"))) {
		var amount any
		if decodeNumbers(kv.val, &amount) != nil || !truthy(amount) {
			continue
		}
		title, ok := titles[kv.key]
		if !ok {
			title = kv.key
		}
		parts = append(parts, pyRepr(amount)+" "+title)
	}
	return strings.Join(parts, ", "), nil
}

func nonEmptyRaw(raw json.RawMessage) *string {
	if raw == nil {
		return nil
	}
	s := string(raw)
	return &s
}

// courseRecipients — группа, где создали лобби, иначе личка мастера и игроков с Telegram.
func (s *Server) courseRecipients(ctx context.Context, g courseGame) (map[string]any, error) {
	if g.chat != nil && *g.chat != 0 {
		var thread any
		if g.thread != nil && *g.thread != 0 {
			thread = *g.thread
		}
		return map[string]any{"chat_id": *g.chat, "thread_id": thread}, nil
	}
	rows, err := s.DB.Query(ctx, `SELECT DISTINCT telegram_id FROM "user" WHERE telegram_id IS NOT NULL AND telegram_id <> 0
		AND (id = $1 OR id IN (SELECT user_id FROM player WHERE game_session_id = $2)) ORDER BY telegram_id`, g.master, g.id)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	return map[string]any{"telegram_ids": orEmpty(ids)}, err
}
