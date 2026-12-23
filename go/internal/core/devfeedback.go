package core

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Комментарии тестировщика с дев-стенда (app/routes/dev_feedback.py): текст, снимок экрана
// и состояние приложения. Только для дева: без FeedbackDir ручек нет. Комментарий ложится
// папкой: comment.md — главное, meta.json — состояние, screenshot.png — экран.

const (
	maxScreenshot = 15 << 20
	maxMeta       = 4 << 20
)

func (s *Server) feedbackRoutes(mux *http.ServeMux) {
	if s.FeedbackDir == "" {
		return
	}
	mux.HandleFunc("POST /dev/feedback", s.createFeedback)
	mux.HandleFunc("GET /dev/feedback", s.listFeedback)
}

var notSlugWord = regexp.MustCompile(`[^\p{L}\p{N}_\-]+`)

func feedbackSlug(text string) string {
	slug := strings.Trim(notSlugWord.ReplaceAllString(strings.ToLower(strings.TrimSpace(text)), "-"), "-")
	if slug == "" {
		slug = "comment"
	}
	if runes := []rune(slug); len(runes) > 48 {
		slug = string(runes[:48])
	}
	return slug
}

// metaField — поле состояния в порядке, в каком его прислали.
type metaField struct {
	key   string
	value json.RawMessage
}

// parseMeta — объект состояния с порядком полей. Не объект — {"raw": первые 10000 знаков}.
func parseMeta(meta string) []metaField {
	dec := json.NewDecoder(strings.NewReader(meta))
	var fields []metaField
	ok := func() bool {
		tok, err := dec.Token()
		if err != nil || tok != json.Delim('{') {
			return false
		}
		for dec.More() {
			tok, err := dec.Token()
			if err != nil {
				return false
			}
			key, _ := tok.(string)
			var value json.RawMessage
			if err := dec.Decode(&value); err != nil {
				return false
			}
			fields = setField(fields, key, value)
		}
		if _, err := dec.Token(); err != nil {
			return false
		}
		_, err = dec.Token()
		return err == io.EOF
	}()
	if !ok {
		raw := meta
		if utf8.RuneCountInString(raw) > 10000 {
			raw = string([]rune(raw)[:10000])
		}
		value, _ := json.Marshal(raw)
		return []metaField{{"raw", value}}
	}
	return fields
}

func setField(fields []metaField, key string, value json.RawMessage) []metaField {
	for i := range fields {
		if fields[i].key == key {
			fields[i].value = value
			return fields
		}
	}
	return append(fields, metaField{key, value})
}

func metaJSON(fields []metaField) []byte {
	var buf bytes.Buffer
	buf.WriteString("{")
	for i, f := range fields {
		if i > 0 {
			buf.WriteString(",")
		}
		key, _ := marshalNoEscape(f.key)
		buf.WriteString("\n  ")
		buf.Write(key)
		buf.WriteString(": ")
		var value bytes.Buffer
		if err := json.Indent(&value, f.value, "  ", "  "); err != nil {
			value.Reset()
			value.Write(f.value)
		}
		buf.Write(value.Bytes())
	}
	if len(fields) > 0 {
		buf.WriteString("\n")
	}
	buf.WriteString("}")
	return buf.Bytes()
}

func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	err := enc.Encode(v)
	return bytes.TrimRight(buf.Bytes(), "\n"), err
}

// pyText — значение так, как его печатает f-строка Python.
func pyText(raw json.RawMessage) string {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return string(raw)
	}
	switch x := v.(type) {
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return "False"
	case nil:
		return "None"
	case float64:
		if x == float64(int64(x)) && !bytes.ContainsAny(raw, ".eE") {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	return string(raw)
}

func pyTruthy(raw json.RawMessage) bool { return rawTruthy(raw) }

func errorsMD(raw json.RawMessage) string {
	var list []json.RawMessage
	if !pyTruthy(raw) || json.Unmarshal(raw, &list) != nil || len(list) == 0 {
		return "_нет_\n"
	}
	if len(list) > 30 {
		list = list[len(list)-30:]
	}
	var lines []string
	for _, item := range list {
		var e map[string]json.RawMessage
		if json.Unmarshal(item, &e) != nil {
			continue
		}
		get := func(key string) string {
			if v, ok := e[key]; ok {
				return pyText(v)
			}
			return ""
		}
		text := get("message")
		if runes := []rune(text); len(runes) > 500 {
			text = string(runes[:500])
		}
		text = strings.ReplaceAll(text, "\n", " ")
		lines = append(lines, fmt.Sprintf("- `%s` **%s** %s", get("at"), get("kind"), text))
	}
	return strings.Join(lines, "\n") + "\n"
}

type feedbackUser struct {
	ID      string  `json:"id"`
	Name    *string `json:"name"`
	IsAdmin bool    `json:"is_admin"`
}

func commentMD(title, text, url string, who *feedbackUser, meta []metaField, created time.Time, folder string) string {
	byKey := map[string]json.RawMessage{}
	for _, f := range meta {
		byKey[f.key] = f.value
	}
	var ctx map[string]json.RawMessage
	if pyTruthy(byKey["context"]) {
		_ = json.Unmarshal(byKey["context"], &ctx)
	}
	if title == "" {
		title = "Без заголовка"
	}
	body := strings.TrimSpace(text)
	if body == "" {
		body = "_без текста_"
	}
	person := "не вошёл"
	if who != nil {
		name := ""
		if who.Name != nil {
			name = *who.Name
		}
		person = name + " (" + who.ID + ")"
	}
	lines := []string{"# " + title, "", body, "", "## Где",
		"- Когда: " + created.Format("2006-01-02 15:04:05"), "- URL: " + url, "- Кто: " + person}
	for _, kv := range [][2]string{{"role", "Роль"}, {"session_id", "Сессия"}, {"lobby_id", "Лобби"},
		{"scenario_id", "Сценарий"}, {"viewport", "Окно"}} {
		if v, ok := ctx[kv[0]]; ok && pyTruthy(v) {
			lines = append(lines, "- "+kv[1]+": "+pyText(v))
		}
	}
	lines = append(lines, "- Папка: dev_feedback/"+folder, "", "## Ошибки консоли и запросов", errorsMD(byKey["errors"]),
		"Полное состояние — meta.json, экран — screenshot.png.", "")
	return strings.Join(lines, "\n")
}

// pyIsoformat — datetime.isoformat() без часового пояса.
func pyIsoformat(t time.Time) string {
	out := t.Format("2006-01-02T15:04:05")
	if us := t.Nanosecond() / 1000; us != 0 {
		out += fmt.Sprintf(".%06d", us)
	}
	return out
}

func (s *Server) feedbackAuthor(r *http.Request) *feedbackUser {
	token := cookie(r, "access_token")
	if token == "" {
		return nil
	}
	id, err := s.userID(r.Context(), token)
	if err != nil {
		return nil
	}
	var who feedbackUser
	err = s.DB.QueryRow(r.Context(), `SELECT id::text, full_name, coalesce(is_admin, false) FROM "user" WHERE id = $1`, id).
		Scan(&who.ID, &who.Name, &who.IsAdmin)
	if err != nil {
		return nil
	}
	return &who
}

func (s *Server) createFeedback(w http.ResponseWriter, r *http.Request) {
	kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	r.Body = http.MaxBytesReader(w, r.Body, maxScreenshot+maxMeta+(1<<20))
	switch kind {
	case "multipart/form-data":
		_ = r.ParseMultipartForm(1 << 20)
	case "application/x-www-form-urlencoded":
		_ = r.ParseForm()
	}
	field := func(name, fallback string) string {
		if r.PostForm != nil {
			if v, ok := r.PostForm[name]; ok && len(v) > 0 {
				return v[0]
			}
		}
		return fallback
	}
	title, text, url, meta := field("title", ""), field("text", ""), field("url", ""), field("meta", "{}")
	if strings.TrimSpace(title) == "" && strings.TrimSpace(text) == "" {
		s.answer(w, r, nil, failure{status: http.StatusBadRequest, detail: "Нужен заголовок или текст"})
		return
	}
	if len(meta) > maxMeta {
		s.answer(w, r, nil, failure{status: http.StatusRequestEntityTooLarge, detail: "Состояние слишком большое"})
		return
	}
	if meta == "" {
		meta = "{}"
	}
	fields := parseMeta(meta)
	var shot []byte
	if r.MultipartForm != nil {
		if files := r.MultipartForm.File["screenshot"]; len(files) > 0 {
			f, err := files[0].Open()
			if err != nil {
				s.answer(w, r, nil, err)
				return
			}
			shot, err = io.ReadAll(io.LimitReader(f, maxScreenshot+1))
			f.Close()
			if err != nil {
				s.answer(w, r, nil, err)
				return
			}
			if len(shot) > maxScreenshot {
				s.answer(w, r, nil, failure{status: http.StatusRequestEntityTooLarge, detail: "Снимок больше 15 МБ"})
				return
			}
		}
	}
	who := s.feedbackAuthor(r)
	created := time.Now()
	folder := created.Format("2006-01-02_15-04-05") + "_" + feedbackSlug(title)
	name := folder
	for suffix := 2; ; suffix++ {
		if _, err := os.Stat(filepath.Join(s.FeedbackDir, name)); os.IsNotExist(err) {
			break
		}
		name = fmt.Sprintf("%s-%d", folder, suffix)
	}
	target := filepath.Join(s.FeedbackDir, name)
	if err := os.MkdirAll(target, 0o755); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	for _, kv := range []struct {
		key   string
		value any
	}{{"title", title}, {"text", text}, {"url", url}, {"user", who}, {"created_at", pyIsoformat(created)}} {
		raw, _ := marshalNoEscape(kv.value)
		fields = setField(fields, kv.key, raw)
	}
	files := map[string][]byte{
		"meta.json":  metaJSON(fields),
		"comment.md": []byte(commentMD(title, text, url, who, fields, created, name)),
	}
	if len(shot) > 0 {
		files["screenshot.png"] = shot
	}
	for file, data := range files {
		if err := os.WriteFile(filepath.Join(target, file), data, 0o644); err != nil {
			s.answer(w, r, nil, err)
			return
		}
	}
	s.answer(w, r, map[string]any{"ok": true, "folder": name}, nil)
}

func (s *Server) listFeedback(w http.ResponseWriter, r *http.Request) {
	q := &query{r: r}
	limit := q.Int("limit", 20)
	if err := q.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	type item struct {
		Folder        string          `json:"folder"`
		Title         string          `json:"title"`
		URL           string          `json:"url"`
		CreatedAt     json.RawMessage `json:"created_at"`
		HasScreenshot bool            `json:"has_screenshot"`
	}
	out := []item{}
	entries, err := os.ReadDir(s.FeedbackDir)
	if err != nil {
		s.answer(w, r, out, nil)
		return
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	names = names[:min(len(names), max(1, min(limit, 200)))]
	for _, folder := range names {
		raw, err := os.ReadFile(filepath.Join(s.FeedbackDir, folder, "meta.json"))
		if err != nil {
			continue
		}
		var meta map[string]json.RawMessage
		if json.Unmarshal(raw, &meta) != nil {
			continue
		}
		str := func(key string) string {
			var v string
			if pyTruthy(meta[key]) {
				_ = json.Unmarshal(meta[key], &v)
			}
			return v
		}
		_, shotErr := os.Stat(filepath.Join(s.FeedbackDir, folder, "screenshot.png"))
		out = append(out, item{folder, str("title"), str("url"), rawOrNull(meta["created_at"]), shotErr == nil})
	}
	s.answer(w, r, out, nil)
}
