package core

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

// Журнал происшествий ядра — схема ops, таблица incident. Происшествие — то, что потом
// придётся разбирать: паника, запись журнала уровня ERROR, ответ 5xx (кроме 503 «повторите»)
// и всё, чего Go не умеет («нет у Go: …» — отказ клиенту). К нему кладётся слепок: запрос
// или сообщение сокета как есть, строка game_session и мир игры из Redis, если в записи
// была сессия. Одинаковые происшествия (отпечаток: вид, сообщение, ручка, статус, тип
// сообщения) за час сливаются в одну строку со счётчиком, слепок остаётся от первого. Строка
// живёт не дольше 6 часов и не переходит через 9:00: ошибка, которая не кончается, напоминает
// о себе новой тревогой и попадает в каждую сводку.
//
// Новое происшествие уходит админам (user.is_admin с telegram_id) через бота, не чаще раза
// в 10 минут. Каждый день в 9:00 по Москве — сводка: происшествия за сутки, сервисы, игры,
// очередь outbox и место на диске. Хранится 30 дней. INCIDENT_ALERTS=off — без сообщений
// (стенд, дев): журнал пишется всё равно.
//
// Разобрать: GET /admin/incidents (список), GET /admin/incidents/{id} (со слепком),
// POST /admin/incidents/report (сводка сейчас; ?send=true — ещё и в Telegram).

const (
	incidentMerge     = time.Hour
	incidentSpan      = 6 * time.Hour
	incidentKeep      = 30 * 24 * time.Hour
	incidentAlertGap  = 10 * time.Minute
	incidentBodyCap   = 64 << 10
	incidentWorldCap  = 2 << 20
	incidentQueue     = 256
	incidentDigestKey = "ops:digest"
)

// moscow — у Москвы нет перехода на летнее время, база часовых поясов не нужна.
var moscow = time.FixedZone("MSK", 3*3600)

const incidentSchema = `
CREATE TABLE IF NOT EXISTS ops.incident (
	id uuid PRIMARY KEY,
	kind text NOT NULL,
	fingerprint text NOT NULL,
	message text NOT NULL,
	method text NOT NULL DEFAULT '',
	path text NOT NULL DEFAULT '',
	status int NOT NULL DEFAULT 0,
	session_id uuid,
	user_id uuid,
	request jsonb,
	detail jsonb,
	snapshot jsonb,
	stack text NOT NULL DEFAULT '',
	first_at timestamptz NOT NULL DEFAULT now(),
	last_at timestamptz NOT NULL DEFAULT now(),
	count int NOT NULL DEFAULT 1,
	alerted_at timestamptz
);
CREATE INDEX IF NOT EXISTS incident_fingerprint ON ops.incident (fingerprint, last_at DESC);
CREATE INDEX IF NOT EXISTS incident_last ON ops.incident (last_at DESC);
CREATE INDEX IF NOT EXISTS incident_unalerted ON ops.incident (first_at) WHERE alerted_at IS NULL;
`

// Incident — одно происшествие до записи.
type Incident struct {
	Kind    string // panic, error, http, gap
	Message string
	Method  string
	Path    string // шаблон ручки, если он известен: /session/{session_id}/finish
	Status  int
	Session *uuid.UUID
	User    *uuid.UUID
	Request any
	Detail  map[string]any
	Stack   string
	At      time.Time
}

// Incidents принимает происшествия и пишет их в фоне: ни ответ, ни журнал их не ждут.
type Incidents struct {
	DB    *pgxpool.Pool
	Redis *redis.Client
	// Log — журнал без перехвата: ошибка самого журнала происшествий не порождает новое.
	Log *slog.Logger
	// Alerts — слать ли тревоги и сводку админам.
	Alerts bool

	queue   chan Incident
	dropped atomic.Int64
	ready   atomic.Bool
}

// Record ставит происшествие в очередь записи. Очередь полна — оно теряется (и считается).
func (inc *Incidents) Record(i Incident) {
	if inc == nil {
		return
	}
	if inc.queue == nil {
		return
	}
	if i.At.IsZero() {
		i.At = time.Now()
	}
	select {
	case inc.queue <- i:
	default:
		inc.dropped.Add(1)
	}
}

// Start заводит очередь. Без Start Record ничего не делает (unit-тесты).
func (inc *Incidents) Start() {
	if inc != nil && inc.queue == nil {
		inc.queue = make(chan Incident, incidentQueue)
	}
}

func (inc *Incidents) schema(ctx context.Context) error {
	for _, sql := range []string{"CREATE SCHEMA IF NOT EXISTS ops", incidentSchema} {
		if _, err := inc.DB.Exec(ctx, sql); err != nil {
			return err
		}
	}
	inc.ready.Store(true)
	return nil
}

// writeLoop — запись очереди в базу. Схему заводит сам: ядро — хозяин схемы ops.
func (inc *Incidents) writeLoop(ctx context.Context) {
	for !inc.ready.Load() {
		if err := inc.schema(ctx); err != nil {
			inc.Log.Warn("журнал происшествий: схема не заведена", "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Second):
			}
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case i := <-inc.queue:
			if err := inc.write(ctx, i); err != nil && ctx.Err() == nil {
				inc.Log.Warn("журнал происшествий: не записано", "err", err, "kind", i.Kind, "message", i.Message)
			}
		}
	}
}

var uuidInPath = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)

// pathShape — путь без id: одна и та же ручка разных игр — одно происшествие.
func pathShape(path string) string { return uuidInPath.ReplaceAllString(path, "{id}") }

func (i Incident) fingerprint() string {
	h := sha1.New()
	msgType, _ := i.Detail["msg_type"].(string)
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00%d\x00%s", i.Kind, i.Message, i.Path, i.Status, msgType)
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// mergeSince — с какого начала строка ещё годится для слияния: не старше 6 часов и той же сводки.
func mergeSince(at time.Time) time.Time {
	local := at.In(moscow)
	digest := time.Date(local.Year(), local.Month(), local.Day(), 9, 0, 0, 0, moscow)
	if digest.After(at) {
		digest = digest.AddDate(0, 0, -1)
	}
	if since := at.Add(-incidentSpan); since.After(digest) {
		return since
	}
	return digest
}

func (inc *Incidents) write(ctx context.Context, i Incident) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	i.Message, i.Method, i.Path, i.Stack = pgText(i.Message), pgText(i.Method), pgText(i.Path), pgText(i.Stack)
	fp := i.fingerprint()
	tag, err := inc.DB.Exec(ctx, `UPDATE ops.incident SET count = count + 1, last_at = $2
		WHERE id = (SELECT id FROM ops.incident WHERE fingerprint = $1 AND last_at > $3 AND first_at >= $4 ORDER BY last_at DESC LIMIT 1)`,
		fp, i.At, i.At.Add(-incidentMerge), mergeSince(i.At))
	if err != nil {
		return err
	}
	if tag.RowsAffected() > 0 {
		return nil
	}
	var snapshot any
	if i.Session != nil {
		snapshot = inc.snapshot(ctx, *i.Session)
	}
	if n := inc.dropped.Swap(0); n > 0 {
		if i.Detail == nil {
			i.Detail = map[string]any{}
		}
		i.Detail["dropped_before"] = n
	}
	insert := func(request, detail, snapshot any) error {
		_, err := inc.DB.Exec(ctx, `INSERT INTO ops.incident (id, kind, fingerprint, message, method, path, status,
		session_id, user_id, request, detail, snapshot, stack, first_at, last_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $14)`,
			uuid.New(), i.Kind, fp, cut(i.Message, 2000), i.Method, i.Path, i.Status, i.Session, i.User,
			incidentJSON(request), incidentJSON(detail), incidentJSON(snapshot), i.Stack, i.At)
		return err
	}
	if err = insert(i.Request, i.Detail, snapshot); err != nil && ctx.Err() == nil {
		// Лучше происшествие без слепка, чем никакого.
		err = insert(nil, map[string]any{"write_error": err.Error()}, nil)
	}
	return err
}

// pgText — строка, которую примет Postgres: без нулевого байта и битого UTF-8.
func pgText(s string) string {
	return strings.ReplaceAll(strings.ToValidUTF8(s, "\uFFFD"), "\x00", "")
}

// pgValue — то же на любой глубине разобранного JSON.
func pgValue(v any) any {
	switch x := v.(type) {
	case string:
		return pgText(x)
	case []any:
		for i := range x {
			x[i] = pgValue(x[i])
		}
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, item := range x {
			out[pgText(k)] = pgValue(item)
		}
		return out
	}
	return v
}

// snapshot — состояние игры на момент записи: строка сессии и мир в Redis.
func (inc *Incidents) snapshot(ctx context.Context, session uuid.UUID) map[string]any {
	out := map[string]any{"taken_at": time.Now().UTC().Format(time.RFC3339Nano)}
	var row json.RawMessage
	var launched *uuid.UUID
	err := inc.DB.QueryRow(ctx, `SELECT to_jsonb(gs), gs.launched_scenario_id FROM game_session gs WHERE gs.id = $1`,
		session).Scan(&row, &launched)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		out["game_session"] = nil
	case err != nil:
		out["game_session_error"] = err.Error()
	default:
		out["game_session"] = row
	}
	if inc.Redis == nil {
		return out
	}
	key := sessionKey(session, launched)
	out["world_key"] = key
	raw, err := inc.Redis.Do(ctx, "JSON.GET", key).Text()
	switch {
	case errors.Is(err, redis.Nil) || err == nil && (raw == "" || raw == "null"):
		out["world"] = nil
	case err != nil:
		out["world_error"] = err.Error()
	case len(raw) > incidentWorldCap:
		out["world_too_big"] = len(raw)
	default:
		out["world"] = json.RawMessage(raw)
	}
	return out
}

func incidentJSON(v any) []byte {
	if v == nil {
		return nil
	}
	if m, ok := v.(map[string]any); ok && len(m) == 0 {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		text := fmt.Sprint(v)
		if raw, ok := v.(json.RawMessage); ok {
			text = string(raw)
		}
		b, _ = json.Marshal(map[string]string{"unmarshalable": text})
	}
	var clean any
	if decodeNumbers(b, &clean) != nil {
		return b
	}
	if out, err := json.Marshal(pgValue(clean)); err == nil {
		return out
	}
	return b
}

func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// ---- журнал: записи ERROR и «нет у Go» становятся происшествиями ----

// incidentRaw — атрибут записи журнала, который идёт только в слепок (сообщение сокета
// как есть), а в текст журнала не попадает.
func incidentRaw(raw []byte) slog.Attr {
	return slog.Any("incident.raw", json.RawMessage(append([]byte(nil), raw...)))
}

// LogHandler оборачивает журнал ядра: запись уходит дальше как была (без incident.*),
// а нужные ещё и в журнал происшествий.
func (inc *Incidents) LogHandler(inner slog.Handler) slog.Handler {
	return &incidentHandler{inner: inner, inc: inc}
}

type incidentHandler struct {
	inner slog.Handler
	inc   *Incidents
	attrs []slog.Attr
}

func (h *incidentHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.inner.Enabled(ctx, l)
}

func (h *incidentHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &incidentHandler{inner: h.inner.WithAttrs(plainAttrs(attrs)), inc: h.inc, attrs: append(append([]slog.Attr(nil), h.attrs...), attrs...)}
}

func (h *incidentHandler) WithGroup(name string) slog.Handler {
	return &incidentHandler{inner: h.inner.WithGroup(name), inc: h.inc, attrs: h.attrs}
}

func plainAttrs(attrs []slog.Attr) []slog.Attr {
	out := attrs[:0:0]
	for _, a := range attrs {
		if !strings.HasPrefix(a.Key, "incident.") {
			out = append(out, a)
		}
	}
	return out
}

func incidentWorthy(r slog.Record) (string, bool) {
	switch {
	case r.Level >= slog.LevelError:
		return "error", true
	case r.Level >= slog.LevelWarn && strings.HasPrefix(r.Message, "нет у Go"):
		return "gap", true
	}
	return "", false
}

func (h *incidentHandler) Handle(ctx context.Context, r slog.Record) error {
	plain := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	var all []slog.Attr
	r.Attrs(func(a slog.Attr) bool {
		all = append(all, a)
		if !strings.HasPrefix(a.Key, "incident.") {
			plain.AddAttrs(a)
		}
		return true
	})
	if kind, ok := incidentWorthy(r); ok && h.inc != nil {
		i := Incident{Kind: kind, Message: r.Message, At: r.Time, Detail: map[string]any{}}
		for _, a := range append(append([]slog.Attr(nil), h.attrs...), all...) {
			h.fill(&i, a)
		}
		if holder, _ := ctx.Value(incidentReqKey{}).(*incidentReq); holder != nil {
			holder.fillFrom(&i)
			if holder.hold(i) {
				return h.inner.Handle(ctx, plain)
			}
		}
		h.inc.Record(i)
	}
	return h.inner.Handle(ctx, plain)
}

func (h *incidentHandler) fill(i *Incident, a slog.Attr) {
	v := a.Value.Resolve()
	switch a.Key {
	case "incident.raw":
		i.Request = v.Any()
		return
	case "session", "session_id":
		if id, err := uuid.Parse(fmt.Sprint(v.Any())); err == nil {
			i.Session = &id
		}
	case "user", "user_id":
		if id, err := uuid.Parse(fmt.Sprint(v.Any())); err == nil {
			i.User = &id
		}
	case "path":
		if i.Path == "" {
			i.Path = pathShape(v.String())
		}
	case "method":
		i.Method = v.String()
	}
	switch x := v.Any().(type) {
	case error:
		i.Detail[a.Key] = x.Error()
	case fmt.Stringer:
		i.Detail[a.Key] = x.String()
	default:
		i.Detail[a.Key] = x
	}
}

// ---- HTTP: паника и 5xx ----

type incidentReqKey struct{}

// incidentReq — что известно о запросе, пока он идёт: кто (Who) и тело.
type incidentReq struct {
	r    *http.Request
	user atomic.Pointer[uuid.UUID]
	body *cappedBody

	// Записи журнала этого запроса ждут его ответа: ошибка и вызванный ею 5xx — одно происшествие.
	mu     sync.Mutex
	causes []Incident
	open   bool
}

// hold придерживает запись до ответа. false — запрос уже закончился (или это сокет).
func (q *incidentReq) hold(i Incident) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.open {
		return false
	}
	q.causes = append(q.causes, i)
	return true
}

func (q *incidentReq) release() []Incident {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := q.causes
	q.causes, q.open = nil, false
	return out
}

func (q *incidentReq) fillFrom(i *Incident) {
	if i.Method == "" {
		i.Method = q.r.Method
	}
	if i.Path == "" {
		i.Path = pathShape(q.r.URL.Path)
	}
	if i.User == nil {
		i.User = q.user.Load()
	}
	if i.Request == nil {
		i.Request = q.request()
	}
	if i.Session == nil {
		for _, name := range []string{"session_id", "id"} {
			if id, err := uuid.Parse(q.r.PathValue(name)); err == nil && strings.Contains(q.r.Pattern, "session") {
				i.Session = &id
				break
			}
		}
	}
}

var secretPath = regexp.MustCompile(`(?i)/(auth|login|password|token|assistant)`)
var secretKey = regexp.MustCompile(`(?i)pass|token|secret|code`)

func (q *incidentReq) request() map[string]any {
	out := map[string]any{"url": q.r.URL.Path}
	if q.r.URL.RawQuery != "" {
		out["query"] = redactQuery(q.r.URL.RawQuery)
	}
	if q.body == nil || q.body.buf.Len() == 0 {
		return out
	}
	if secretPath.MatchString(q.r.URL.Path) {
		out["body"] = "скрыто: вход и токены"
		return out
	}
	var v any
	if err := json.Unmarshal(q.body.buf.Bytes(), &v); err == nil {
		out["body"] = redact(v)
	} else if text := q.body.buf.String(); secretKey.MatchString(text) {
		// Обрезанный или битый JSON по полям не разобрать, а пароль в нём может быть.
		out["body"] = fmt.Sprintf("скрыто: не разобрано, %d байт", len(text))
	} else {
		out["body"] = text
	}
	if q.body.cut {
		out["body_cut"] = true
	}
	return out
}

func redactQuery(raw string) string {
	q, err := url.ParseQuery(raw)
	if err != nil {
		return "скрыто: не разобрано"
	}
	for k := range q {
		if secretKey.MatchString(k) {
			q[k] = []string{"***"}
		}
	}
	return q.Encode()
}

func redact(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, inner := range x {
			if secretKey.MatchString(k) {
				x[k] = "***"
			} else {
				x[k] = redact(inner)
			}
		}
	case []any:
		for n := range x {
			x[n] = redact(x[n])
		}
	}
	return v
}

// cappedBody запоминает первые incidentBodyCap байт тела, которые прочла ручка.
type cappedBody struct {
	inner io.ReadCloser
	buf   bytes.Buffer
	cut   bool
}

func (b *cappedBody) Read(p []byte) (int, error) {
	n, err := b.inner.Read(p)
	if n > 0 {
		room := incidentBodyCap - b.buf.Len()
		switch {
		case room >= n:
			b.buf.Write(p[:n])
		case room > 0:
			b.buf.Write(p[:room])
			b.cut = true
		default:
			b.cut = true
		}
	}
	return n, err
}

func (b *cappedBody) Close() error { return b.inner.Close() }

// noteWho — Who узнал человека: происшествие по этому запросу будет с ним.
func noteWho(r *http.Request, id uuid.UUID) {
	if q, _ := r.Context().Value(incidentReqKey{}).(*incidentReq); q != nil {
		q.user.Store(&id)
	}
}

// statusRecorder — статус ответа и начало тела ошибки.
type statusRecorder struct {
	http.ResponseWriter
	status  int
	errBody bytes.Buffer
}

func (w *statusRecorder) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusRecorder) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.status >= 500 && w.errBody.Len() < 2048 {
		w.errBody.Write(p[:min(len(p), 2048-w.errBody.Len())])
	}
	return w.ResponseWriter.Write(p)
}

func (w *statusRecorder) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusRecorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func isUpgrade(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

// Middleware — паника ручки становится ответом 500 и происшествием со стеком; ответ 5xx
// (кроме 503: «сервис не ответил, повторите») — происшествием с запросом.
func (inc *Incidents) Middleware(next http.Handler) http.Handler {
	if inc == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := &incidentReq{}
		if r.Body != nil && r.Method != http.MethodGet && !strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
			q.body = &cappedBody{inner: r.Body}
			r.Body = q.body
		}
		r = r.WithContext(context.WithValue(r.Context(), incidentReqKey{}, q))
		q.r = r
		if isUpgrade(r) {
			// Сокет: ответ уже не написать, но стол не должен падать вместе с ручкой.
			defer func() {
				if p := recover(); p != nil {
					inc.panicked(q, p, 0)
				}
			}()
			next.ServeHTTP(w, r)
			return
		}
		rec := &statusRecorder{ResponseWriter: w}
		q.open = true
		defer func() {
			causes := q.release()
			if p := recover(); p != nil {
				inc.recordAll(causes)
				if p == http.ErrAbortHandler {
					panic(p)
				}
				if rec.status == 0 {
					fail(rec, http.StatusInternalServerError, "Internal Server Error")
				}
				inc.panicked(q, p, rec.status)
				return
			}
			if rec.status >= 500 && rec.status != http.StatusServiceUnavailable {
				i := Incident{Kind: "http", Status: rec.status, Message: strings.TrimSpace(cut(rec.errBody.String(), 500))}
				if i.Message == "" {
					i.Message = http.StatusText(rec.status)
				}
				q.fillFrom(&i)
				if r.Pattern != "" {
					i.Path = r.Pattern
				}
				// Первая ошибка журнала и есть причина ответа: отдельной строкой она только удвоила бы счёт.
				for n, c := range causes {
					if c.Kind == "error" {
						c.Detail["cause"] = c.Message
						i.Detail = c.Detail
						causes = append(causes[:n:n], causes[n+1:]...)
						break
					}
				}
				inc.Record(i)
			}
			inc.recordAll(causes)
		}()
		next.ServeHTTP(rec, r)
	})
}

func (inc *Incidents) recordAll(list []Incident) {
	for _, i := range list {
		inc.Record(i)
	}
}

func (inc *Incidents) panicked(q *incidentReq, p any, status int) {
	i := Incident{Kind: "panic", Status: status, Message: fmt.Sprint(p), Stack: string(debug.Stack())}
	q.fillFrom(&i)
	if q.r.Pattern != "" {
		i.Path = q.r.Pattern
	}
	inc.Log.Error("паника в ручке", "path", q.r.URL.Path, "panic", i.Message)
	inc.Record(i)
}
