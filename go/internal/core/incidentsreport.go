package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Тревоги, сводка и ручки админа над журналом происшествий (incidents.go).

func (s *Server) incidentRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /admin/incidents", s.listIncidents)
	mux.HandleFunc("GET /admin/incidents/{incident_id}", s.getIncident)
	mux.HandleFunc("POST /admin/incidents/report", s.incidentReportNow)
}

// incidentLoop — запись, тревоги раз в минуту, сводка в 9:00 по Москве и чистка старого.
func (s *Server) incidentLoop(ctx context.Context) {
	inc := s.Incidents
	if inc == nil || inc.DB == nil {
		return
	}
	go inc.writeLoop(ctx)
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	var lastAlert time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			if !inc.ready.Load() {
				continue
			}
			if inc.Alerts && now.Sub(lastAlert) >= incidentAlertGap {
				sent, err := s.sendAlerts(ctx)
				if err != nil {
					inc.Log.Warn("тревога админам не ушла", "err", err)
				}
				if sent {
					lastAlert = now
				}
			}
			if local := now.In(moscow); local.Hour() == 9 {
				s.dailyDigest(ctx, local)
			}
		}
	}
}

// dailyDigest — раз в сутки: отметка в Redis, чтобы два ядра (выкатка) не прислали две сводки.
func (s *Server) dailyDigest(ctx context.Context, local time.Time) {
	inc := s.Incidents
	day := incidentDigestKey + ":" + local.Format("2006-01-02")
	ok, err := s.Redis.SetNX(ctx, day, "1", 48*time.Hour).Result()
	if err != nil || !ok {
		return
	}
	if _, err := inc.DB.Exec(ctx, `DELETE FROM ops.incident WHERE last_at < $1`, time.Now().Add(-incidentKeep)); err != nil {
		inc.Log.Warn("журнал происшествий: старое не стёрто", "err", err)
	}
	if !inc.Alerts {
		return
	}
	text, err := s.incidentReport(ctx)
	if err != nil {
		inc.Log.Warn("сводка не собрана", "err", err)
		s.Redis.Del(ctx, day) // до десяти утра попробуем ещё
		return
	}
	if err := s.toAdmins(ctx, text); err != nil {
		inc.Log.Warn("сводка админам не ушла", "err", err)
		s.Redis.Del(ctx, day)
	}
}

// toAdmins — сообщение боту для каждого админа с привязанным Telegram.
func (s *Server) toAdmins(ctx context.Context, text string) error {
	rows, err := s.DB.Query(ctx, `SELECT telegram_id FROM "user" WHERE is_admin AND telegram_id IS NOT NULL`)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		return errors.New("нет админа с Telegram")
	}
	// Хоть одному админу ушло — повторять всем не нужно, иначе он получит то же ещё раз.
	sent := 0
	var failed error
	for _, id := range ids {
		if err := s.Bot.Deliver(map[string]any{"event": "admin_message", "telegram_id": id, "text": text}); err != nil {
			failed = err
			continue
		}
		sent++
	}
	if sent == 0 {
		return failed
	}
	return nil
}

var incidentKinds = map[string]string{"panic": "паника", "error": "ошибка", "http": "ответ 5xx", "gap": "нет у Go"}

// sendAlerts — новые происшествия одним сообщением. true — что-то отправлено.
func (s *Server) sendAlerts(ctx context.Context) (bool, error) {
	cutoff := time.Now()
	rows, err := s.DB.Query(ctx, `SELECT id, kind, message, method, path, status, count, first_at, session_id
		FROM ops.incident WHERE alerted_at IS NULL AND first_at <= $1 ORDER BY first_at LIMIT 11`, cutoff)
	if err != nil {
		return false, err
	}
	type row struct {
		ID      uuid.UUID
		Kind    string
		Message string
		Method  string
		Path    string
		Status  int
		Count   int
		First   time.Time
		Session *uuid.UUID
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		err := r.Scan(&x.ID, &x.Kind, &x.Message, &x.Method, &x.Path, &x.Status, &x.Count, &x.First, &x.Session)
		return x, err
	})
	if err != nil || len(list) == 0 {
		return false, err
	}
	var total int
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM ops.incident WHERE alerted_at IS NULL AND first_at <= $1`, cutoff).Scan(&total); err != nil {
		return false, err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "⚠ Ядро: новые происшествия (%d)\n", total)
	for n, x := range list {
		if n == 10 {
			break
		}
		if strings.HasPrefix(x.Message, "нет у Go") {
			fmt.Fprintf(&b, "\n• %s %s", x.First.In(moscow).Format("15:04"), cut(x.Message, 300))
		} else {
			fmt.Fprintf(&b, "\n• %s %s — %s", x.First.In(moscow).Format("15:04"), incidentKinds[x.Kind], cut(x.Message, 300))
		}
		if x.Path != "" {
			fmt.Fprintf(&b, "\n  %s %s", x.Method, x.Path)
			if x.Status != 0 {
				fmt.Fprintf(&b, " → %d", x.Status)
			}
		}
		if x.Session != nil {
			fmt.Fprintf(&b, "\n  сессия %s", x.Session)
		}
		fmt.Fprintf(&b, "\n  id %s", x.ID)
	}
	if total > 10 {
		fmt.Fprintf(&b, "\n\n…и ещё %d. Весь список: GET /api/admin/incidents", total-10)
	}
	if err := s.toAdmins(ctx, b.String()); err != nil {
		return false, err
	}
	_, err = s.DB.Exec(ctx, `UPDATE ops.incident SET alerted_at = now() WHERE alerted_at IS NULL AND first_at <= $1`, cutoff)
	return true, err
}

// incidentReport — сводка за сутки.
func (s *Server) incidentReport(ctx context.Context) (string, error) {
	now := time.Now()
	since := now.Add(-24 * time.Hour)
	var b strings.Builder
	fmt.Fprintf(&b, "Сводка ядра на %s МСК\n", now.In(moscow).Format("02.01 15:04"))

	rows, err := s.DB.Query(ctx, `SELECT kind, count(*) FILTER (WHERE first_at > $1), coalesce(sum(count), 0)
		FROM ops.incident WHERE last_at > $1 GROUP BY kind ORDER BY kind`, since)
	if err != nil {
		return "", err
	}
	var parts []string
	var fresh, all int
	for rows.Next() {
		var kind string
		var n, c int
		if err := rows.Scan(&kind, &n, &c); err != nil {
			rows.Close()
			return "", err
		}
		fresh += n
		all += c
		parts = append(parts, fmt.Sprintf("%s %d", incidentKinds[kind], c))
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", err
	}
	if all == 0 {
		b.WriteString("\nПроисшествий за сутки нет.\n")
	} else {
		fmt.Fprintf(&b, "\nПроисшествия за сутки: %d раз, новых %d (%s)\n", all, fresh, strings.Join(parts, " · "))
		top, err := s.DB.Query(ctx, `SELECT kind, message, path, count FROM ops.incident WHERE last_at > $1
			ORDER BY count DESC, last_at DESC LIMIT 5`, since)
		if err != nil {
			return "", err
		}
		for top.Next() {
			var kind, message, path string
			var count int
			if err := top.Scan(&kind, &message, &path, &count); err != nil {
				top.Close()
				return "", err
			}
			if strings.HasPrefix(message, "нет у Go") {
				fmt.Fprintf(&b, "  %d× %s", count, cut(message, 160))
			} else {
				fmt.Fprintf(&b, "  %d× %s: %s", count, incidentKinds[kind], cut(message, 160))
			}
			if path != "" {
				fmt.Fprintf(&b, " (%s)", path)
			}
			b.WriteString("\n")
		}
		top.Close()
	}

	b.WriteString("\nСервисы: ")
	var health []string
	for _, svc := range s.healthTargets() {
		health = append(health, svc.name+" "+s.probe(ctx, svc.url))
	}
	b.WriteString(strings.Join(health, " · "))
	if polled := s.tablePolled.Load(); polled == 0 {
		b.WriteString("\nСтол (переговорка): с запуска ядра не спрашивал")
	} else {
		fmt.Fprintf(&b, "\nСтол (переговорка): последний опрос %s назад", time.Since(time.Unix(polled, 0)).Round(time.Second))
	}

	var games, pending int
	_ = s.DB.QueryRow(ctx, `SELECT count(*) FROM game_session WHERE status = 'active' AND NOT is_test`).Scan(&games)
	_ = s.DB.QueryRow(ctx, `SELECT count(*) FROM outbox_event`).Scan(&pending)
	fmt.Fprintf(&b, "\nИгр идёт: %d · событий в outbox ждёт отправки: %d", games, pending)
	if s.Media != nil && s.Media.Root != "" {
		var st syscall.Statfs_t
		if syscall.Statfs(s.Media.Root, &st) == nil {
			free := float64(st.Bavail) * float64(st.Bsize) / (1 << 30)
			fmt.Fprintf(&b, "\nДиск /media: свободно %.1f ГБ", free)
		}
	}
	if n := s.Incidents.dropped.Load(); n > 0 {
		fmt.Fprintf(&b, "\nПотеряно происшествий (очередь была полна): %d", n)
	}
	return b.String(), nil
}

type healthTarget struct{ name, url string }

func (s *Server) healthTargets() []healthTarget {
	var out []healthTarget
	if s.Rules != nil && s.Rules.URL != "" {
		out = append(out, healthTarget{"правила", s.Rules.URL + "/health"})
	}
	if s.Transcript != nil && s.Transcript.URL != "" {
		out = append(out, healthTarget{"записи", s.Transcript.URL + "/health"})
	}
	if s.Accounts != nil && s.Accounts.URL != "" {
		out = append(out, healthTarget{"вход", s.Accounts.URL + "/health"})
	}
	return out
}

func (s *Server) probe(ctx context.Context, url string) string {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "?"
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "не отвечает"
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return strconv.Itoa(resp.StatusCode)
	}
	return "ок"
}

// ---- ручки админа ----

func (s *Server) incidentAdmin(w http.ResponseWriter, r *http.Request) error {
	if _, err := s.admin(w, r); err != nil {
		return err
	}
	if s.Incidents == nil || !s.Incidents.ready.Load() {
		return failure{status: http.StatusServiceUnavailable, detail: "Журнал происшествий ещё не готов"}
	}
	return nil
}

type incidentOut struct {
	ID          uuid.UUID       `json:"id"`
	Kind        string          `json:"kind"`
	Message     string          `json:"message"`
	Method      string          `json:"method"`
	Path        string          `json:"path"`
	Status      int             `json:"status"`
	SessionID   *uuid.UUID      `json:"session_id"`
	UserID      *uuid.UUID      `json:"user_id"`
	FirstAt     time.Time       `json:"first_at"`
	LastAt      time.Time       `json:"last_at"`
	Count       int             `json:"count"`
	AlertedAt   *time.Time      `json:"alerted_at"`
	HasSnapshot bool            `json:"has_snapshot"`
	Request     json.RawMessage `json:"request,omitempty"`
	Detail      json.RawMessage `json:"detail,omitempty"`
	Snapshot    json.RawMessage `json:"snapshot,omitempty"`
	Stack       string          `json:"stack,omitempty"`
}

const incidentListColumns = `id, kind, message, method, path, status, session_id, user_id, first_at, last_at, count,
	alerted_at, snapshot IS NOT NULL`

func scanIncident(r pgx.CollectableRow) (incidentOut, error) {
	var x incidentOut
	err := r.Scan(&x.ID, &x.Kind, &x.Message, &x.Method, &x.Path, &x.Status, &x.SessionID, &x.UserID, &x.FirstAt,
		&x.LastAt, &x.Count, &x.AlertedAt, &x.HasSnapshot)
	return x, err
}

func (s *Server) listIncidents(w http.ResponseWriter, r *http.Request) {
	if err := s.incidentAdmin(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	q := r.URL.Query()
	limit := 50
	if n, err := strconv.Atoi(q.Get("limit")); err == nil && n > 0 && n <= 500 {
		limit = n
	}
	where, args := []string{"true"}, []any{}
	if kind := q.Get("kind"); kind != "" {
		args = append(args, kind)
		where = append(where, fmt.Sprintf("kind = $%d", len(args)))
	}
	if sid, err := uuid.Parse(q.Get("session_id")); err == nil {
		args = append(args, sid)
		where = append(where, fmt.Sprintf("session_id = $%d", len(args)))
	}
	args = append(args, limit)
	rows, err := s.DB.Query(r.Context(), `SELECT `+incidentListColumns+` FROM ops.incident WHERE `+
		strings.Join(where, " AND ")+fmt.Sprintf(` ORDER BY last_at DESC LIMIT $%d`, len(args)), args...)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	list, err := pgx.CollectRows(rows, scanIncident)
	if list == nil {
		list = []incidentOut{}
	}
	s.answer(w, r, list, err)
}

func (s *Server) getIncident(w http.ResponseWriter, r *http.Request) {
	if err := s.incidentAdmin(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := uuid.Parse(r.PathValue("incident_id"))
	if err != nil {
		s.answer(w, r, nil, failure{status: http.StatusNotFound, detail: "Происшествие не найдено"})
		return
	}
	var x incidentOut
	err = s.DB.QueryRow(r.Context(), `SELECT `+incidentListColumns+`, request, detail, snapshot, stack
		FROM ops.incident WHERE id = $1`, id).Scan(&x.ID, &x.Kind, &x.Message, &x.Method, &x.Path, &x.Status,
		&x.SessionID, &x.UserID, &x.FirstAt, &x.LastAt, &x.Count, &x.AlertedAt, &x.HasSnapshot,
		&x.Request, &x.Detail, &x.Snapshot, &x.Stack)
	if errors.Is(err, pgx.ErrNoRows) {
		err = failure{status: http.StatusNotFound, detail: "Происшествие не найдено"}
	}
	s.answer(w, r, x, err)
}

func (s *Server) incidentReportNow(w http.ResponseWriter, r *http.Request) {
	if err := s.incidentAdmin(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	text, err := s.incidentReport(r.Context())
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	sent := false
	if r.URL.Query().Get("send") == "true" {
		if err := s.toAdmins(r.Context(), text); err != nil {
			s.answer(w, r, nil, failure{status: http.StatusConflict, detail: err.Error()})
			return
		}
		sent = true
	}
	s.answer(w, r, map[string]any{"text": text, "sent": sent}, nil)
}
