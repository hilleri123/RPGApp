package core

import (
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Комнаты наблюдателя: GET /session-obs/rooms. По строке на каждый код наблюдателя в
// идущих играх человека; админ видит все игры. Вход по коду анонимный, но список отдаёт
// коды, поэтому чужие игры в него не попадают.

type observerRoom struct {
	Code         string     `json:"code"`
	SessionID    uuid.UUID  `json:"session_id"`
	SessionName  string     `json:"session_name"`
	ScenarioName string     `json:"scenario_name"`
	MasterName   string     `json:"master_name"`
	PlayerCount  int        `json:"player_count"`
	RuleIDStr    string     `json:"rule_id_str"`
	CreatedAt    *pyTime    `json:"created_at"`
	created      *time.Time // для сортировки
}

var (
	observerRoomSorts  = []string{"name", "scenario", "master", "players", "created"}
	observerRoomOrders = []string{"asc", "desc"}
)

// literal — Literal у FastAPI: «Input should be 'a', 'b' or 'c'».
func (q *query) literal(name string, options []string, fallback string) string {
	v, ok := q.raw(name)
	if !ok {
		return fallback
	}
	if slices.Contains(options, v) {
		return v
	}
	quoted := make([]string, len(options))
	for i, o := range options {
		quoted[i] = "'" + o + "'"
	}
	q.bad(name, "literal_error", "Input should be "+strings.Join(quoted[:len(quoted)-1], ", ")+" or "+quoted[len(quoted)-1])
	return fallback
}

func (s *Server) observerRooms(w http.ResponseWriter, r *http.Request) {
	u, err := s.Who(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	q := &query{r: r}
	search, _ := q.raw("search")
	if utf8.RuneCountInString(search) > 200 {
		q.bad("search", "string_too_long", "String should have at most 200 characters")
	}
	sort := q.literal("sort", observerRoomSorts, "created")
	order := q.literal("order", observerRoomOrders, "desc")
	if err := q.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	var viewer *uuid.UUID
	if !u.IsAdmin {
		viewer = &u.ID
	}
	ctx := r.Context()
	previews, err := s.sessionPreviews(ctx, viewer)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	rooms := []observerRoom{}
	for _, p := range previews {
		list, err := s.loadObservers(ctx, &liveWorld{session: p.ID, launched: p.LaunchedScenarioID})
		if err != nil {
			// Документ не по модели: что ответит Python, пусть отвечает он.
			s.Log.Info("комнаты наблюдателя отданы Python", "session", p.ID, "err", err)
			s.toPython(w, r)
			return
		}
		if len(list) == 0 {
			continue
		}
		if p.Name == nil || p.RuleIDStr == nil {
			// У Python схема требует строку: он ответит ошибкой, Go её не повторяет.
			s.toPython(w, r)
			return
		}
		room := observerRoom{SessionID: p.ID, SessionName: *p.Name, PlayerCount: len(p.Players),
			RuleIDStr: *p.RuleIDStr, CreatedAt: p.CreatedAt}
		if p.Scenario != nil {
			room.ScenarioName = p.Scenario.Name
		}
		if p.Master != nil && p.Master.FullName != nil {
			room.MasterName = *p.Master.FullName
		}
		if p.CreatedAt != nil {
			t := time.Time(*p.CreatedAt)
			room.created = &t
		}
		for _, o := range list {
			room.Code = o.Code
			rooms = append(rooms, room)
		}
	}
	for _, x := range rooms {
		for _, t := range []string{search, x.Code, x.SessionName, x.ScenarioName, x.MasterName, x.RuleIDStr} {
			if !pyLowerSure(t) {
				s.toPython(w, r)
				return
			}
		}
	}
	if needle := pyLower(pyStrip(search)); needle != "" {
		rooms = slices.DeleteFunc(rooms, func(x observerRoom) bool {
			hay := pyLower(strings.Join([]string{x.Code, x.SessionName, x.ScenarioName, x.MasterName, x.RuleIDStr}, " "))
			return !strings.Contains(hay, needle)
		})
	}
	cmp := func(a, b observerRoom) int {
		switch sort {
		case "name":
			return strings.Compare(pyLower(a.SessionName), pyLower(b.SessionName))
		case "scenario":
			return strings.Compare(pyLower(a.ScenarioName), pyLower(b.ScenarioName))
		case "master":
			return strings.Compare(pyLower(a.MasterName), pyLower(b.MasterName))
		case "players":
			return a.PlayerCount - b.PlayerCount
		}
		switch {
		case a.created == nil && b.created == nil:
			return 0
		case a.created == nil:
			return -1
		case b.created == nil:
			return 1
		}
		return a.created.Compare(*b.created)
	}
	// sort(reverse=True) у Python устойчив: равные остаются в прежнем порядке.
	slices.SortStableFunc(rooms, func(a, b observerRoom) int {
		if order == "desc" {
			return cmp(b, a)
		}
		return cmp(a, b)
	})
	s.answer(w, r, rooms, nil)
}

// pyLower — str.lower у Python там, где он расходится с простым ToLower: «İ» даёт две
// буквы. Сигму в конце слова Python пишет «ς» — такие строки Go не берёт (pyLowerSure).
func pyLower(s string) string {
	return strings.ToLower(strings.ReplaceAll(s, "İ", "i\u0307"))
}

func pyLowerSure(s string) bool { return !strings.ContainsRune(s, 'Σ') }
