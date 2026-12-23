package core

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Папка одного подхода (app/services/approach_pack.py): мир, хроника, стенограмма, речь
// и сыгранная музыка. По ней ИИ мастера пишет рассказ о сессии.

const approachPrompt = `По этой папке напиши рассказ о сессии и короткое саммари.

world.md — персонажи, NPC, локации и заметки.
chronicle.md — хроника.
runs — стенограммы, кто говорил и какая музыка играла.
speech — записи речи.
music — файлы, которые реально звучали.
`

func (s *Server) approachPackRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /scenarios/{scenario_id}/approaches/{session_id}/pack", s.approachPack)
}

// safeName — имя файла без опасных знаков, не длиннее 80.
func safeName(value, fallback string) string {
	var b strings.Builder
	for _, r := range value {
		if unicode.IsLetter(r) || unicode.IsNumber(r) || strings.ContainsRune(" ._-", r) {
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
	}
	cleaned := b.String()
	for strings.Contains(cleaned, "..") {
		cleaned = strings.ReplaceAll(cleaned, "..", "_")
	}
	cleaned = strings.Trim(cleaned, " .")
	if cleaned == "" {
		cleaned = fallback
	}
	if runes := []rune(cleaned); len(runes) > 80 {
		cleaned = string(runes[:80])
	}
	return cleaned
}

// mediaFile — файл внутри общего каталога media или "", если путь ведёт наружу.
func (s *Server) mediaFile(relative string) string {
	if relative == "" || s.Media == nil || filepath.IsAbs(relative) {
		return ""
	}
	for _, part := range strings.Split(filepath.ToSlash(relative), "/") {
		if part == ".." {
			return ""
		}
	}
	root, err := filepath.EvalSymlinks(s.Media.Root)
	if err != nil {
		return ""
	}
	path, err := filepath.EvalSymlinks(filepath.Join(s.Media.Root, relative))
	if err != nil {
		return ""
	}
	if rel, err := filepath.Rel(root, path); err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return ""
	}
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return ""
	}
	return path
}

func block(title string, lines []string) string {
	body := strings.Join(lines, "\n")
	if body == "" {
		return "# " + title + "\n\nПусто.\n"
	}
	return "# " + title + "\n\n" + body + "\n"
}

// entry — "## имя\nстрока\nстрока" без пустых краёв, как у Python.
func entry(name string, rest ...*string) string {
	parts := []string{"## " + name}
	for _, r := range rest {
		text := ""
		if r != nil {
			text = strings.TrimSpace(*r)
		}
		parts = append(parts, text)
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

func (s *Server) worldText(ctx context.Context, world *uuid.UUID) (string, string, error) {
	sections := []struct {
		title, sql string
	}{
		{"Персонажи", `SELECT name, short_desc, story FROM player_character
			WHERE id IN (SELECT character_id FROM character_scenario WHERE scenario_id = $1) ORDER BY name ASC`},
		{"NPC", `SELECT name, description_for_players, description_for_master FROM npc WHERE scenario_id = $1 ORDER BY name ASC`},
		{"Локации", `SELECT name, description_for_players, description_for_master FROM location WHERE scenario_id = $1 ORDER BY name ASC`},
		{"Заметки", `SELECT name, text, NULL::text FROM note WHERE scenario_id = $1 ORDER BY name ASC`},
	}
	parts := []string{"# Мир подхода\n"}
	for _, sec := range sections {
		var lines []string
		if world != nil {
			rows, err := s.DB.Query(ctx, sec.sql, *world)
			if err != nil {
				return "", "", err
			}
			lines, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (string, error) {
				var name string
				var a, b *string
				err := row.Scan(&name, &a, &b)
				if sec.title == "Заметки" {
					return entry(name, a), err
				}
				return entry(name, a, b), err
			})
			if err != nil {
				return "", "", err
			}
		}
		parts = append(parts, block(sec.title, lines))
	}
	var chronicle []string
	if world != nil {
		rows, err := s.DB.Query(ctx, `SELECT text, game_time FROM chronicle_line WHERE scenario_id = $1 ORDER BY real_at ASC`, *world)
		if err != nil {
			return "", "", err
		}
		chronicle, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (string, error) {
			var text string
			var stamp *string
			err := row.Scan(&text, &stamp)
			when := ""
			if stamp != nil && *stamp != "" {
				when = *stamp + " "
			}
			return strings.TrimRight("- "+when+text, " \t\n\r\v\f"), err
		})
		if err != nil {
			return "", "", err
		}
	}
	return strings.Join(parts, "\n"), block("Хроника", chronicle), nil
}

// speakerOf — кто говорит: имя в комнате и роль в игре.
func speakerOf(name, jitsi, bind string, names map[uuid.UUID]string) string {
	shown, role := strings.TrimSpace(name), bindLabel(bind, names)
	if shown != "" && role != "" && role != shown {
		return shown + " — " + role
	}
	for _, v := range []string{role, shown, jitsi} {
		if v != "" {
			return v
		}
	}
	return "участник"
}

func (s *Server) buildApproachZip(ctx context.Context, session uuid.UUID, name *string, world *uuid.UUID) ([]byte, string, error) {
	worldMD, chronicleMD, err := s.worldText(ctx, world)
	if err != nil {
		return nil, "", err
	}
	var buf bytes.Buffer
	archive := zip.NewWriter(&buf)
	put := func(name string, data []byte) error {
		f, err := archive.Create(name)
		if err == nil {
			_, err = f.Write(data)
		}
		return err
	}
	for _, f := range []struct{ name, text string }{
		{"prompt.txt", approachPrompt}, {"world.md", worldMD}, {"chronicle.md", chronicleMD},
	} {
		if err := put(f.name, []byte(f.text)); err != nil {
			return nil, "", err
		}
	}
	recorded, err := s.recordedRuns(ctx, []uuid.UUID{session})
	if err != nil {
		return nil, "", err
	}
	runs := recorded[session.String()]
	marks, err := s.timeMarks(ctx, session)
	if err != nil {
		return nil, "", err
	}
	names, err := s.characterNames(ctx, runs)
	if err != nil {
		return nil, "", err
	}
	if len(runs) == 0 {
		if err := put("runs/README.txt", []byte("Запусков стола у этого подхода нет.\n")); err != nil {
			return nil, "", err
		}
	}
	musicAdded := map[string]bool{}
	for index, run := range runs {
		folder := fmt.Sprintf("runs/%02d", index+1)
		labels := map[string]string{}
		for _, p := range run.Participants {
			labels[p.ID] = speakerOf(p.Name, p.Jitsi, p.Bind, names)
		}
		people, _ := recordingStats(run)
		who := make([]string, 0, len(people))
		for _, p := range people {
			who = append(who, fmt.Sprintf("- %s: %d байт, %.0f с", labels[p.ParticipantID], p.Bytes, p.Seconds))
		}
		said := make([]string, 0, len(run.Utterances))
		for _, line := range run.Utterances {
			var started, text string
			_ = json.Unmarshal(line.Started, &started)
			_ = json.Unmarshal(line.Text, &text)
			stamp := ""
			if t := gameTimeAt(marks, moment(started)); t != nil && *t != "" {
				stamp = " [" + *t + "]"
			}
			said = append(said, "- "+labels[line.ParticipantID]+stamp+": "+text)
		}
		if err := put(folder+"/transcript.md", []byte(block("Кто говорил", who)+"\n"+block("Стенограмма", said))); err != nil {
			return nil, "", err
		}
		var spans []struct {
			Path string  `json:"path"`
			From float64 `json:"position_start"`
			To   float64 `json:"position_end"`
		}
		_ = json.Unmarshal(run.Music, &spans)
		music := make([]string, 0, len(spans))
		for _, span := range spans {
			arc := ""
			if stored := s.mediaFile(span.Path); stored != "" {
				arcName := "music/" + safeName(strings.ReplaceAll(span.Path, "/", "_"), filepath.Base(stored))
				if !musicAdded[arcName] {
					data, err := os.ReadFile(stored)
					if err != nil {
						return nil, "", err
					}
					if err := put(arcName, data); err != nil {
						return nil, "", err
					}
					musicAdded[arcName] = true
				}
				arc = " (" + arcName + ")"
			}
			music = append(music, fmt.Sprintf("- %s%s: %.1f–%.1f с", span.Path, arc, span.From, span.To))
		}
		if err := put(folder+"/music.md", []byte(block("Музыка", music))); err != nil {
			return nil, "", err
		}
		spoken := 0
		for _, segment := range run.Segments {
			_, voice, err := s.Transcript.call(ctx, http.MethodGet, "/segments/"+segment.ID+"/audio", nil)
			var d detailed
			if errors.As(err, &d) && d.status == http.StatusNotFound {
				continue // распознано, а сам файл не сохранился
			} else if err != nil {
				return nil, "", err
			}
			spoken++
			file := fmt.Sprintf("%s/speech/%02d-%s.ogg", folder, spoken, safeName(labels[segment.ParticipantID], "voice"))
			if err := put(file, voice); err != nil {
				return nil, "", err
			}
		}
	}
	if err := archive.Close(); err != nil {
		return nil, "", err
	}
	title := ""
	if name != nil {
		title = *name
	}
	return buf.Bytes(), safeName(title, "approach") + ".zip", nil
}

// characterNames — имена персонажей, за которыми закреплены голоса.
func (s *Server) characterNames(ctx context.Context, runs []recordedRun) (map[uuid.UUID]string, error) {
	names := map[uuid.UUID]string{}
	var heroes []uuid.UUID
	for _, run := range runs {
		for _, p := range run.Participants {
			if id, ok := boundCharacter(p.Bind); ok {
				heroes = append(heroes, id)
			}
		}
	}
	if len(heroes) == 0 {
		return names, nil
	}
	rows, err := s.DB.Query(ctx, `SELECT id, name FROM player_character WHERE id = ANY($1)`, heroes)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		names[id] = name
	}
	return names, rows.Err()
}

func (s *Server) approachPack(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	scenarioID, scErr := PathID(r, "scenario_id")
	sessionID, sessErr := PathID(r, "session_id")
	if err := mergeProblems(scErr, sessErr); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	sc, err := s.scenario(ctx, s.DB, scenarioID)
	if err == nil {
		_, err = s.RequireScenario(ctx, u, sc, PermRead, true)
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	var name *string
	var prep, launched *uuid.UUID
	err = s.DB.QueryRow(ctx, `SELECT name, scenario_id, launched_scenario_id FROM game_session WHERE id = $1`, sessionID).
		Scan(&name, &prep, &launched)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !(prep != nil && *prep == scenarioID || launched != nil && *launched == scenarioID) {
		err = failure{status: http.StatusNotFound, detail: "Подход не найден"}
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	world := launched
	if world == nil {
		world = prep
	}
	payload, filename, err := s.buildApproachZip(ctx, sessionID, name, world)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="approach.zip"; filename*=UTF-8''`+pyQuote(filename))
	_, _ = w.Write(payload)
}

// pyQuote — urllib.parse.quote: всё, кроме букв, цифр и "_.-~/", в %XX.
func pyQuote(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("_.-~/", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}
