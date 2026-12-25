package core

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Черновик истории стола: POST /sessions/{id}/table/recap (app/services/table_recap.py).
// По последнему заходу бота: реплики с игровым временем, хроника и ходы сценария. С ключом
// Яндекса черновик правит модель и к абзацам рисуются картинки. Хроника мастера не трогается:
// черновик — отдельная строка table_recap.

// Yandex — ключ облака Яндекса для черновика; без ключа черновик собирается без модели.
type Yandex struct {
	Key, Folder string
	HTTP        *http.Client
}

var (
	yandexLLM = "https://llm.api.cloud.yandex.net/foundationModels/v1/completion"
	yandexArt = "https://llm.api.cloud.yandex.net/foundationModels/v1/imageGenerationAsync"
	yandexOps = "https://operation.api.cloud.yandex.net/operations/"
	// yandexPause — пауза между опросами картинки, yandexWait — сколько её ждать.
	yandexPause = 2 * time.Second
	yandexWait  = 180 * time.Second
)

func (y *Yandex) enabled() bool { return y != nil && y.Key != "" && y.Folder != "" }

func (y *Yandex) client() *http.Client {
	if y.HTTP != nil {
		return y.HTTP
	}
	return http.DefaultClient
}

func (y *Yandex) post(ctx context.Context, url string, body any) (map[string]any, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Api-Key "+y.Key)
	req.Header.Set("x-folder-id", y.Folder)
	req.Header.Set("Content-Type", "application/json")
	return y.do(req)
}

func (y *Yandex) do(req *http.Request) (map[string]any, error) {
	resp, err := y.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP Error %d: %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func dig(v any, keys ...string) any {
	for _, k := range keys {
		m, _ := v.(map[string]any)
		v = m[k]
	}
	return v
}

// polish — черновик, поправленный моделью; без ключа или пустого ответа — как был.
func (y *Yandex) polish(ctx context.Context, draft string) (string, error) {
	if !y.enabled() {
		return draft, nil
	}
	result, err := y.post(ctx, yandexLLM, map[string]any{
		"modelUri":          "gpt://" + y.Folder + "/yandexgpt/latest",
		"completionOptions": map[string]any{"stream": false, "temperature": 0.4, "maxTokens": "2000"},
		"messages": []map[string]string{
			{"role": "system", "text": "Собери черновик истории настольной игры по репликам, хронике и ходам. Не выдумывай события, которых нет во входе. Хронику мастера не заменяй, это отдельный черновик."},
			{"role": "user", "text": draft},
		},
	})
	if err != nil {
		return "", err
	}
	alternatives, _ := dig(result, "result", "alternatives").([]any)
	if len(alternatives) == 0 {
		return draft, nil
	}
	text, _ := dig(alternatives[0], "message", "text").(string)
	if text = pyStrip(text); text != "" {
		return text, nil
	}
	return draft, nil
}

type recapImage struct {
	Paragraph string  `json:"paragraph"`
	Prompt    string  `json:"prompt"`
	URL       *string `json:"url"`
	Error     any     `json:"error"`
}

// illustrate — по картинке на абзац. Ошибка одной картинки пишется в неё же, остальные идут дальше.
func (s *Server) illustrate(ctx context.Context, recap uuid.UUID, paragraphs []string) []recapImage {
	y := s.Yandex
	images := []recapImage{}
	for index, paragraph := range paragraphs {
		prompt := paragraph
		if r := []rune(paragraph); len(r) > 500 {
			prompt = string(r[:500])
		}
		item := recapImage{Paragraph: paragraph, Prompt: prompt}
		if !y.enabled() {
			item.Error = "YANDEX_API_KEY не задан, картинка не запрошена"
			images = append(images, item)
			continue
		}
		if err := s.drawRecap(ctx, recap, index, &item); err != nil {
			item.Error = err.Error()
		}
		images = append(images, item)
	}
	return images
}

func (s *Server) drawRecap(ctx context.Context, recap uuid.UUID, index int, item *recapImage) error {
	y := s.Yandex
	started, err := y.post(ctx, yandexArt, map[string]any{
		"modelUri": "art://" + y.Folder + "/yandex-art/latest",
		"generationOptions": map[string]any{"seed": fmt.Sprint(index),
			"aspectRatio": map[string]string{"widthRatio": "1", "heightRatio": "1"}},
		"messages": []map[string]string{{"text": item.Prompt}},
	})
	if err != nil {
		return err
	}
	operation, _ := started["id"].(string)
	image := ""
	deadline := time.Now().Add(yandexWait)
	for operation != "" && time.Now().Before(deadline) && image == "" {
		poll, cancel := context.WithTimeout(ctx, 30*time.Second)
		req, err := http.NewRequestWithContext(poll, http.MethodGet, yandexOps+operation, nil)
		if err != nil {
			cancel()
			return err
		}
		req.Header.Set("Authorization", "Api-Key "+y.Key)
		polled, err := y.do(req)
		cancel()
		if err != nil {
			return err
		}
		image, _ = dig(polled, "response", "image").(string)
		if done, _ := polled["done"].(bool); done && image == "" {
			if e := polled["error"]; e != nil && e != false && e != "" {
				item.Error = e
			} else {
				item.Error = "пустой ответ"
			}
			return nil
		}
		if image == "" {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(yandexPause):
			}
		}
	}
	if image == "" {
		return nil
	}
	payload, err := base64.StdEncoding.DecodeString(image)
	if err != nil {
		return err
	}
	relative := fmt.Sprintf("table/recap/%s-%d.png", recap, index)
	dest := filepath.Join(s.Media.Root, filepath.FromSlash(relative))
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(dest, payload, 0o644); err != nil {
		return err
	}
	url := "/media/" + relative
	item.URL = &url
	return nil
}

type saidLine struct {
	name, text string
	gameTime   *string
}

// recapDraft — draft_from_sources: читаемый черновик без модели.
func recapDraft(said []saidLine, chronicle, moves []string) string {
	lines := []string{"Черновик стола.", ""}
	if len(said) > 0 {
		lines = append(lines, "Реплики")
		for _, x := range said {
			stamp := ""
			if x.gameTime != nil && *x.gameTime != "" {
				stamp = " [" + *x.gameTime + "]"
			}
			lines = append(lines, "- "+x.name+stamp+": "+x.text)
		}
		lines = append(lines, "")
	}
	for _, part := range []struct {
		title string
		lines []string
	}{{"Хроника", chronicle}, {"Ходы", moves}} {
		if len(part.lines) == 0 {
			continue
		}
		lines = append(lines, part.title)
		for _, l := range part.lines {
			lines = append(lines, "- "+l)
		}
		lines = append(lines, "")
	}
	if len(lines) <= 2 {
		lines = append(lines, "За этот стол ещё нет реплик, хроники и ходов.")
	}
	return pyStrip(strings.Join(lines, "\n")) + "\n"
}

// recapParagraphs — paragraphs_of: до шести непустых абзацев.
func recapParagraphs(text string) []string {
	out := []string{}
	for _, part := range strings.Split(text, "\n\n") {
		if p := pyStrip(part); p != "" {
			out = append(out, p)
		}
	}
	if len(out) > 6 {
		out = out[:6]
	}
	return out
}

func lastN(list []string, n int) []string {
	if len(list) > n {
		return list[len(list)-n:]
	}
	return list
}

func (s *Server) createRecap(w http.ResponseWriter, r *http.Request) {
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
	ctx := r.Context()
	var master, scenario *uuid.UUID
	err = s.DB.QueryRow(ctx, `SELECT master_id, scenario_id FROM game_session WHERE id = $1`, id).Scan(&master, &scenario)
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
	recorded, err := s.recordedRuns(ctx, []uuid.UUID{id})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	runs := recorded[id.String()]
	if len(runs) == 0 {
		s.answer(w, r, nil, failure{status: http.StatusNotFound, detail: "Записи ещё нет"})
		return
	}
	run := runs[len(runs)-1]
	runID, err := uuid.Parse(run.ID)
	if err != nil {
		s.pythonOr(w, r, nil, func() { s.brokenData(w, r, "id записи стола", "run", run.ID) })
		return
	}
	names := map[string]string{}
	for _, p := range run.Participants {
		names[p.ID] = p.Name
		if p.Name == "" {
			names[p.ID] = "участник"
		}
	}
	marks, err := s.timeMarks(ctx, id)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	said := []saidLine{}
	for _, x := range run.Utterances {
		var text, started string
		name, known := names[x.ParticipantID]
		if json.Unmarshal(x.Text, &text) != nil || json.Unmarshal(x.Started, &started) != nil || !known {
			// Python здесь падает (нет имени, текст не строкой): с Python пусть падает он. Без
			// Python черновик собирается без этой реплики.
			if !s.NoPython {
				s.toPython(w, r)
				return
			}
			s.Log.Error("данные не по модели: реплика записи стола", "run", run.ID, "participant", x.ParticipantID)
			continue
		}
		if pyStrip(text) == "" {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, started)
		if err != nil && !s.NoPython {
			s.toPython(w, r)
			return
		}
		if err != nil {
			t, ok := pyDatetime(started)
			if !ok {
				s.Log.Error("данные не по модели: время реплики записи стола", "run", run.ID, "started", started)
				continue
			}
			at = t
		}
		said = append(said, saidLine{name: name, text: text, gameTime: gameTimeAt(marks, at)})
	}
	var chronicle, moves []string
	if scenario != nil {
		rows, err := s.DB.Query(ctx, `SELECT kind, text, game_time FROM chronicle_line WHERE scenario_id = $1
			ORDER BY real_at ASC`, *scenario)
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		type line struct {
			kind, text string
			game       *string
		}
		lines, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (line, error) {
			var l line
			return l, row.Scan(&l.kind, &l.text, &l.game)
		})
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		for _, l := range lines {
			text := pyStrip(orDefault(l.game, "") + " " + l.text)
			if strings.Contains(l.kind, "move") || strings.Contains(l.kind, "roll") || strings.HasPrefix(l.kind, "plugin:") {
				moves = append(moves, text)
			} else {
				chronicle = append(chronicle, text)
			}
		}
	}
	draft, err := s.Yandex.polish(ctx, recapDraft(said, lastN(chronicle, 40), lastN(moves, 40)))
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	recap := uuid.New()
	images := s.illustrate(ctx, recap, recapParagraphs(draft))
	stored, err := json.Marshal(images)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO table_recap (id, game_session_id, run_id, text, images, created_at)
		VALUES ($1, $2, $3, $4, $5, now())`, recap, id, runID, draft, string(stored)); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.answer(w, r, map[string]any{"id": recap, "text": draft, "images": images}, nil)
}
