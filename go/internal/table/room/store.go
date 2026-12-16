// Package room — комнаты, в которых сидит бот: настройки, участники, записи.
//
// Всё лежит в SQLite и файлах рядом. Ядро получает копию, а здесь запись живёт,
// пока ядро эту копию не подтвердит.
package room

import (
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"

	"rpg/internal/table/discover"
)

//go:embed schema.sql
var schema string

var ErrNotFound = errors.New("не найдено")

// Бот в комнате или идёт в неё.
const active = `('joining', 'lobby', 'live')`

type Room struct {
	Label, URL, Password string
	Keep, Music, Auto    bool
}

type Run struct {
	ID, Label, URL, Status, Detail string
	TestWanted                     bool
	TestReport                     string
	Created                        time.Time
	Joined, Left                   *time.Time
	Rev                            int64
}

type Participant struct {
	ID        string  `json:"id"`
	JitsiID   string  `json:"jitsi_id"`
	Name      string  `json:"display_name"`
	Bind      string  `json:"bind"`
	BindLabel string  `json:"bind_label"`
	Bytes     int64   `json:"bytes"`
	Seconds   float64 `json:"seconds"`
}

type Segment struct {
	ID, RunID, ParticipantID, File string
	Started, Ended                 time.Time
}

type Span struct {
	ID      string    `json:"id"`
	Path    string    `json:"path"`
	Started time.Time `json:"started_at"`
	Ended   time.Time `json:"ended_at"`
	From    float64   `json:"position_start"`
	To      float64   `json:"position_end"`
}

type Store struct {
	db  *sql.DB
	dir string // записи, которые ядро ещё не подтвердило
}

func OpenStore(dir string) (*Store, error) {
	records := filepath.Join(dir, "records")
	if err := os.MkdirAll(records, 0o755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "table.db")+
		"?_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	// Пишет один процесс, и запросы короткие: одно соединение избавляет от «база занята».
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db, dir: records}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// CheckURL пропускает только ссылки на комнаты Переговорки.
func CheckURL(raw string) error {
	if _, err := discover.RoomCode(raw); err != nil {
		return errors.New("Нужна ссылка на комнату Переговорки: https://peregovorka.mos.ru/room/…")
	}
	return nil
}

func stamp(at time.Time) int64 { return at.UnixMicro() }

func moment(value sql.NullInt64) *time.Time {
	if !value.Valid {
		return nil
	}
	at := time.UnixMicro(value.Int64).UTC()
	return &at
}

func (s *Store) inTx(do func(*sql.Tx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if err := do(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// ── Комната и заходы ────────────────────────────────────────────────────────

type querier interface {
	QueryRow(string, ...any) *sql.Row
	Exec(string, ...any) (sql.Result, error)
}

func readRoom(q querier, label string) (Room, error) {
	r := Room{Label: label}
	err := q.QueryRow(`SELECT room_url, password, keep, music, auto FROM room WHERE label = ?`, label).
		Scan(&r.URL, &r.Password, &r.Keep, &r.Music, &r.Auto)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

func (s *Store) Room(label string) (Room, error) { return readRoom(s.db, label) }

func (s *Store) Rooms() ([]Room, error) {
	rows, err := s.db.Query(`SELECT label, room_url, password, keep, music, auto FROM room ORDER BY label`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Room
	for rows.Next() {
		var r Room
		if err := rows.Scan(&r.Label, &r.URL, &r.Password, &r.Keep, &r.Music, &r.Auto); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func saveRoom(q querier, r Room) error {
	_, err := q.Exec(`INSERT INTO room (label, room_url, password, keep, music, auto) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (label) DO UPDATE SET room_url = excluded.room_url, password = excluded.password,
			keep = excluded.keep, music = excluded.music, auto = excluded.auto`,
		r.Label, strings.TrimSpace(r.URL), r.Password, r.Keep, r.Music, r.Auto)
	return err
}

func (s *Store) SaveRoom(r Room) error { return saveRoom(s.db, r) }

const runColumns = `id, label, room_url, status, detail, test_wanted, test_report, created_at, joined_at, left_at, rev`

func scanRun(row interface{ Scan(...any) error }) (r Run, err error) {
	var created int64
	var joined, left sql.NullInt64
	err = row.Scan(&r.ID, &r.Label, &r.URL, &r.Status, &r.Detail, &r.TestWanted, &r.TestReport, &created, &joined, &left, &r.Rev)
	r.Created, r.Joined, r.Left = time.UnixMicro(created).UTC(), moment(joined), moment(left)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return r, err
}

func (s *Store) runs(where string, args ...any) ([]Run, error) {
	rows, err := s.db.Query(`SELECT `+runColumns+` FROM run WHERE `+where+` ORDER BY created_at, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) Run(id string) (Run, error) {
	return scanRun(s.db.QueryRow(`SELECT `+runColumns+` FROM run WHERE id = ?`, id))
}

func (s *Store) Latest(label string) (Run, error) {
	return scanRun(s.db.QueryRow(
		`SELECT `+runColumns+` FROM run WHERE label = ? ORDER BY created_at DESC, id DESC LIMIT 1`, label))
}

// Open — заходы, которым нужен бот, и те, из которых он ещё не вышел.
func (s *Store) Open() ([]Run, error) {
	return s.runs(`status IN ` + active + ` OR status = 'stopping'`)
}

// Start отправляет бота в комнату. Если он уже там, ничего не меняется; если там
// не та комната, он выйдет из прежней: двух ботов одного стола не бывает.
func (s *Store) Start(label string, restart bool) error {
	return s.inTx(func(tx *sql.Tx) error {
		room, err := readRoom(tx, label)
		if err != nil {
			return err
		}
		var same int
		if err := tx.QueryRow(`SELECT count(*) FROM run WHERE label = ? AND status IN `+active+` AND room_url = ?`,
			label, room.URL).Scan(&same); err != nil {
			return err
		}
		if same > 0 && !restart {
			return nil
		}
		if err := stop(tx, label); err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO run (id, label, room_url, status, created_at) VALUES (?, ?, ?, 'joining', ?)`,
			uuid.NewString(), label, room.URL, stamp(time.Now()))
		return err
	})
}

func stop(q querier, label string) error {
	_, err := q.Exec(`UPDATE run SET status = 'stopping', detail = '', rev = rev + 1 WHERE label = ? AND status IN `+active, label)
	return err
}

func (s *Store) Stop(label string) error { return stop(s.db, label) }

// SetStatus — что с ботом сейчас. Заходу, который уже отпускают, статус не вернуть.
func (s *Store) SetStatus(run, status, detail string) error {
	_, err := s.db.Exec(`UPDATE run SET rev = rev + 1, status = ?1, detail = ?2,
			joined_at = CASE WHEN ?1 = 'live' THEN coalesce(joined_at, ?3) ELSE joined_at END,
			left_at = CASE WHEN ?1 = 'error' THEN ?3 END
		WHERE id = ?4 AND status IN `+active+` AND (status <> ?1 OR detail <> ?2)`,
		status, detail, stamp(time.Now()), run)
	return err
}

// Finish — бот вышел и дописал файлы.
func (s *Store) Finish(run string) error {
	return s.inTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE participant SET live_bytes = 0, live_ms = 0 WHERE run_id = ?`, run); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE run SET status = 'ready', left_at = coalesce(left_at, ?), rev = rev + 1
			WHERE id = ? AND status = 'stopping'`, stamp(time.Now()), run)
		return err
	})
}

func (s *Store) WantTest(label string) error {
	_, err := s.db.Exec(`UPDATE run SET test_wanted = 1 WHERE label = ? AND status IN `+active, label)
	return err
}

func (s *Store) TestDone(run, report string) error {
	_, err := s.db.Exec(`UPDATE run SET test_wanted = 0, test_report = ? WHERE id = ?`, report, run)
	return err
}

// Move: лобби стало игрой. Настройки комнаты переходят, пробная запись стирается.
func (s *Store) Move(from, to string) error {
	room, err := s.Room(from)
	if err != nil {
		return err
	}
	if _, err := s.Room(to); errors.Is(err, ErrNotFound) {
		room.Label, room.Keep = to, true
		if err := s.SaveRoom(room); err != nil {
			return err
		}
		if room.Auto {
			if err := s.Start(to, false); err != nil {
				return err
			}
		}
	} else if err != nil {
		return err
	}
	return s.Erase(from)
}

// Erase стирает комнату вместе с записями.
func (s *Store) Erase(label string) error {
	return s.erase(`SELECT file FROM segment WHERE file <> '' AND run_id IN (SELECT id FROM run WHERE label = ?)`,
		`DELETE FROM room WHERE label = ?`, label)
}

func (s *Store) EraseRun(run string) error {
	return s.erase(`SELECT file FROM segment WHERE file <> '' AND run_id = ?`, `DELETE FROM run WHERE id = ?`, run)
}

func (s *Store) erase(files, remove, key string) error {
	rows, err := s.db.Query(files, key)
	if err != nil {
		return err
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		names = append(names, name)
	}
	rows.Close()
	if _, err := s.db.Exec(remove, key); err != nil {
		return err
	}
	for _, name := range names {
		_ = os.Remove(filepath.Join(s.dir, name))
	}
	return nil
}

// ── Участники ───────────────────────────────────────────────────────────────

// bot — сам бот и служебный участник комнаты: в списке людей их нет.
func bot(jitsiID, name string) bool {
	name, id := strings.ToLower(strings.TrimSpace(name)), strings.ToLower(resource(jitsiID))
	for _, own := range []string{"focus", "стол", "stol"} {
		if name == own || id == own {
			return true
		}
	}
	return false
}

// endpoint — комната ещё не сказала имени, вместо него технический номер.
func endpoint(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	return name == "" || strings.HasPrefix(name, "ssrc-") ||
		len(name) >= 6 && strings.Trim(name, "0123456789abcdef") == ""
}

// Participant заводит или переименовывает участника. Тот, кого мастер уже узнал
// по имени в другом заходе, узнаётся и здесь.
func (s *Store) Participant(run, jitsiID, name string) (id string, err error) {
	name = strings.TrimSpace(name)
	err = s.inTx(func(tx *sql.Tx) error {
		var old, bind string
		err := tx.QueryRow(`SELECT id, name, bind FROM participant WHERE run_id = ? AND jitsi_id = ?`, run, jitsiID).
			Scan(&id, &old, &bind)
		known := err == nil
		if !known && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if name == "" || endpoint(name) && !endpoint(old) {
			name = old
		}
		if known && name == old {
			return nil
		}
		if !known {
			id = uuid.NewString()
			if name == "" {
				name = jitsiID
			}
			if _, err := tx.Exec(`INSERT INTO participant (id, run_id, jitsi_id, name) VALUES (?, ?, ?, ?)`,
				id, run, jitsiID, name); err != nil {
				return err
			}
		} else if _, err := tx.Exec(`UPDATE participant SET name = ? WHERE id = ?`, name, id); err != nil {
			return err
		}
		if bind == "" && !endpoint(name) {
			twins, err := namesakes(tx, run, name)
			if err != nil {
				return err
			}
			for _, twin := range twins {
				if twin.Bind != "" {
					if _, err := tx.Exec(`UPDATE participant SET bind = ?, bind_label = ? WHERE id = ?`,
						twin.Bind, twin.BindLabel, id); err != nil {
						return err
					}
					break
				}
			}
		}
		_, err = tx.Exec(`UPDATE run SET rev = rev + 1 WHERE id = ?`, run)
		return err
	})
	return id, err
}

// namesakes — участники всех заходов этой комнаты с таким же именем. Сравнивает Go:
// lower() в SQLite не знает русских букв.
func namesakes(tx *sql.Tx, run, name string) ([]Participant, error) {
	rows, err := tx.Query(`SELECT p.id, p.name, p.bind, p.bind_label FROM participant p JOIN run r ON r.id = p.run_id
		WHERE r.label = (SELECT label FROM run WHERE id = ?)`, run)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Participant
	for rows.Next() {
		var p Participant
		if err := rows.Scan(&p.ID, &p.Name, &p.Bind, &p.BindLabel); err != nil {
			return nil, err
		}
		if strings.EqualFold(strings.TrimSpace(p.Name), strings.TrimSpace(name)) {
			out = append(out, p)
		}
	}
	return out, rows.Err()
}

// Bind говорит, кто это в игре. Во всех заходах комнаты сразу: человек тот же.
func (s *Store) Bind(label, participant, bind, bindLabel string) error {
	return s.inTx(func(tx *sql.Tx) error {
		var run, name string
		err := tx.QueryRow(`SELECT p.run_id, p.name FROM participant p JOIN run r ON r.id = p.run_id
			WHERE p.id = ? AND r.label = ?`, participant, label).Scan(&run, &name)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		ids := []string{participant}
		if !endpoint(name) {
			twins, err := namesakes(tx, run, name)
			if err != nil {
				return err
			}
			for _, twin := range twins {
				ids = append(ids, twin.ID)
			}
		}
		for _, id := range ids {
			if _, err := tx.Exec(`UPDATE participant SET bind = ?, bind_label = ? WHERE id = ?`, bind, bindLabel, id); err != nil {
				return err
			}
		}
		_, err = tx.Exec(`UPDATE run SET rev = rev + 1 WHERE label = ?`, label)
		return err
	})
}

// Progress — сколько уже наговорено в кусок, который пишется сейчас.
func (s *Store) Progress(run, jitsiID, name string, bytes int64, seconds float64) error {
	id, err := s.Participant(run, jitsiID, name)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE participant SET live_bytes = ?, live_ms = ? WHERE id = ?`, bytes, int64(seconds*1000), id)
	return err
}

// Replaced: у голоса нашёлся хозяин, временный участник не нужен. Если за ним уже есть запись, он остаётся.
func (s *Store) Replaced(run, jitsiID string) error {
	_, err := s.db.Exec(`UPDATE participant SET live_bytes = 0, live_ms = 0 WHERE run_id = ? AND jitsi_id = ?`, run, jitsiID)
	if err == nil {
		_, err = s.db.Exec(`DELETE FROM participant WHERE run_id = ? AND jitsi_id = ?
			AND NOT EXISTS (SELECT 1 FROM segment WHERE participant_id = participant.id)`, run, jitsiID)
	}
	return err
}

// Participants — люди захода и сколько каждый наговорил.
func (s *Store) Participants(run string) ([]Participant, error) {
	rows, err := s.db.Query(`SELECT p.id, p.jitsi_id, p.name, p.bind, p.bind_label,
			p.live_bytes + coalesce(sum(s.bytes), 0), p.live_ms / 1000.0 + coalesce(sum(s.ended_at - s.started_at), 0) / 1e6
		FROM participant p LEFT JOIN segment s ON s.participant_id = p.id
		WHERE p.run_id = ? GROUP BY p.id ORDER BY p.name, p.id`, run)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Participant{}
	for rows.Next() {
		var p Participant
		if err := rows.Scan(&p.ID, &p.JitsiID, &p.Name, &p.Bind, &p.BindLabel, &p.Bytes, &p.Seconds); err != nil {
			return nil, err
		}
		if !bot(p.JitsiID, p.Name) {
			out = append(out, p)
		}
	}
	return out, rows.Err()
}

// ── Запись и музыка ─────────────────────────────────────────────────────────

const unfinished = ".part"

// NewFile даёт файл для следующего куска записи.
func (s *Store) NewFile() (string, error) {
	if left, err := free(s.dir); err == nil && left < stopRecordingAt {
		return "", errors.New("на диске кончилось место")
	}
	file, err := os.CreateTemp(s.dir, "*"+unfinished)
	if err != nil {
		return "", err
	}
	return file.Name(), file.Close()
}

// AddSegment забирает дописанный кусок. Пробную запись из лобби не хранит, только её размер.
func (s *Store) AddSegment(run, jitsiID, name string, started, ended time.Time, path string) error {
	var keep bool
	err := s.db.QueryRow(`SELECT keep FROM room WHERE label = (SELECT label FROM run WHERE id = ?)`, run).Scan(&keep)
	if errors.Is(err, sql.ErrNoRows) { // заход стёрли, пока бот выходил из комнаты
		return os.Remove(path)
	} else if err != nil {
		return err
	}
	participant, err := s.Participant(run, jitsiID, name)
	if err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	id, file := uuid.NewString(), ""
	if keep {
		file = id + ".ogg"
		if err := os.Rename(path, filepath.Join(s.dir, file)); err != nil {
			return err
		}
	} else {
		_ = os.Remove(path)
	}
	return s.inTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO segment (id, run_id, participant_id, file, started_at, ended_at, bytes)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, id, run, participant, file, stamp(started), stamp(ended), info.Size()); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE participant SET live_bytes = 0, live_ms = 0 WHERE id = ?`, participant); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE run SET rev = rev + 1 WHERE id = ?`, run)
		return err
	})
}

func (s *Store) AddSpan(run string, span Span) error {
	_, err := s.db.Exec(`INSERT INTO span (id, run_id, path, started_at, ended_at, position_from, position_to)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, uuid.NewString(), run, span.Path, stamp(span.Started), stamp(span.Ended), span.From, span.To)
	if err == nil {
		_, err = s.db.Exec(`UPDATE run SET rev = rev + 1 WHERE id = ?`, run)
	}
	return err
}

func (s *Store) Spans(run string) ([]Span, error) {
	rows, err := s.db.Query(`SELECT id, path, started_at, ended_at, position_from, position_to FROM span
		WHERE run_id = ? ORDER BY started_at`, run)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Span{}
	for rows.Next() {
		var p Span
		var from, to int64
		if err := rows.Scan(&p.ID, &p.Path, &from, &to, &p.From, &p.To); err != nil {
			return nil, err
		}
		p.Started, p.Ended = time.UnixMicro(from).UTC(), time.UnixMicro(to).UTC()
		out = append(out, p)
	}
	return out, rows.Err()
}

// ── Что ещё не дошло до ядра ────────────────────────────────────────────────

// Unsent — заходы, о которых ядро знает не всё. Пробные из лобби ядру не нужны.
func (s *Store) Unsent() ([]Run, error) {
	return s.runs(`(rev > sent_rev OR EXISTS (SELECT 1 FROM segment WHERE run_id = run.id AND file <> ''))
		AND label IN (SELECT label FROM room WHERE keep)`)
}

func (s *Store) Segments(run string) ([]Segment, error) {
	rows, err := s.db.Query(`SELECT id, run_id, participant_id, file, started_at, ended_at FROM segment
		WHERE run_id = ? AND file <> '' ORDER BY started_at, id`, run)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Segment
	for rows.Next() {
		var g Segment
		var from, to int64
		if err := rows.Scan(&g.ID, &g.RunID, &g.ParticipantID, &g.File, &from, &to); err != nil {
			return nil, err
		}
		g.Started, g.Ended = time.UnixMicro(from).UTC(), time.UnixMicro(to).UTC()
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *Store) Path(segment Segment) string { return filepath.Join(s.dir, segment.File) }

func (s *Store) RunSent(run string, rev int64) error {
	_, err := s.db.Exec(`UPDATE run SET sent_rev = max(sent_rev, ?) WHERE id = ?`, rev, run)
	return err
}

// Confirmed: у ядра есть точная копия куска, здесь он больше не нужен.
func (s *Store) Confirmed(segment Segment) error {
	err := s.inTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE segment SET file = '' WHERE id = ?`, segment.ID); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE run SET rev = rev + 1 WHERE id = ?`, segment.RunID)
		return err
	})
	if err == nil {
		_ = os.Remove(s.Path(segment))
	}
	return err
}

// Backlog — сколько кусков ждёт отправки и когда закончился самый старый.
func (s *Store) Backlog() (count int, oldest time.Time, err error) {
	var ended sql.NullInt64
	err = s.db.QueryRow(`SELECT count(*), min(ended_at) FROM segment WHERE file <> ''`).Scan(&count, &ended)
	if at := moment(ended); at != nil {
		oldest = *at
	}
	return count, oldest, err
}

// Forget убирает комнаты, которые закрыты и целиком переданы ядру.
func (s *Store) Forget(label string) error {
	var left int
	err := s.db.QueryRow(`SELECT count(*) FROM run WHERE label = ? AND (status NOT IN ('ready', 'error') OR rev > sent_rev
		OR EXISTS (SELECT 1 FROM segment WHERE run_id = run.id AND file <> ''))`, label).Scan(&left)
	if err != nil || left > 0 {
		return err
	}
	return s.Erase(label)
}

// Recover прибирает после прошлого процесса: недописанный файл уже никто не допишет.
func (s *Store) Recover() error {
	parts, err := filepath.Glob(filepath.Join(s.dir, "*"+unfinished))
	for _, part := range parts {
		_ = os.Remove(part)
	}
	return err
}

// ── Место на диске ──────────────────────────────────────────────────────────

const (
	warnDiskAt      = 2 << 30   // предупредить мастера
	stopRecordingAt = 300 << 20 // дальше не писать: на сервере живут и другие сайты
)

// Warning — о чём мастеру пора знать. Пусто, если всё в порядке.
func (s *Store) Warning(now time.Time) string {
	if left, err := free(s.dir); err == nil && left < stopRecordingAt {
		return "На сервере записи кончилось место, речь не пишется."
	} else if err == nil && left < warnDiskAt {
		return fmt.Sprintf("На сервере записи осталось %.1f ГБ. Освободите место до длинной игры.", float64(left)/(1<<30))
	}
	if count, oldest, err := s.Backlog(); err == nil && count > 0 && now.Sub(oldest) > 5*time.Minute {
		return fmt.Sprintf("Запись не доходит до сайта, ждут отправки: %d. Она цела и уйдёт, когда связь вернётся.", count)
	}
	return ""
}
