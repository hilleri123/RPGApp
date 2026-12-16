package room

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"rpg/internal/auth"
)

// Server — API для браузера мастера. Пускает по пропуску от ядра; пропуск открывает
// ровно одну комнату, поэтому в адресах её нет.
type Server struct {
	Desk   *Desk
	Ticket func(ctx context.Context, raw string) (auth.Claims, error)
	// Origin — адрес сайта. Нужен, когда сервис живёт на своём поддомене.
	Origin string
}

type failure struct {
	status int
	text   string
}

func (f failure) Error() string { return f.text }

var errNoRoom = failure{http.StatusBadRequest, "Сначала вставьте ссылку на комнату"}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		if _, err := s.Desk.Store.Rooms(); err != nil {
			reply(w, http.StatusServiceUnavailable, map[string]string{"detail": "нет базы"})
			return
		}
		reply(w, http.StatusOK, map[string]bool{"ok": true})
	})
	mux.HandleFunc("GET /room", s.guarded(func(*http.Request, auth.Claims) error { return nil }))
	mux.HandleFunc("PATCH /room", s.guarded(s.change))
	mux.HandleFunc("POST /room/test", s.guarded(s.test))
	mux.HandleFunc("PATCH /room/participants/{id}", s.guarded(s.bind))
	return s.cors(mux)
}

func (s *Server) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); origin != "" && origin == s.Origin {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
			if r.Method == http.MethodOptions {
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PATCH")
				w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
				w.Header().Set("Access-Control-Max-Age", "86400")
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// guarded проверяет пропуск, выполняет действие и отвечает свежим видом комнаты.
func (s *Server) guarded(do func(*http.Request, auth.Claims) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, found := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		claims, err := s.Ticket(r.Context(), raw)
		if !found || err != nil {
			reply(w, http.StatusUnauthorized, map[string]string{"detail": "Нужен пропуск к столу"})
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		err = do(r, claims)
		var view any
		if err == nil {
			view, err = s.view(claims.Room)
		}
		var known failure
		switch {
		case err == nil:
			reply(w, http.StatusOK, view)
		case errors.As(err, &known):
			reply(w, known.status, map[string]string{"detail": known.text})
		case errors.Is(err, ErrNotFound):
			reply(w, http.StatusNotFound, map[string]string{"detail": "Не найдено"})
		default:
			log.Printf("%s %s: %v", r.Method, r.URL.Path, err)
			reply(w, http.StatusInternalServerError, map[string]string{"detail": "Внутренняя ошибка"})
		}
	}
}

func read(r *http.Request, into any) error {
	if err := json.NewDecoder(r.Body).Decode(into); err != nil {
		return failure{http.StatusUnprocessableEntity, "Не разобрать запрос"}
	}
	return nil
}

// change правит настройки комнаты. Чего в запросе нет, то остаётся как было.
func (s *Server) change(r *http.Request, claims auth.Claims) error {
	var in struct {
		URL      *string `json:"room_url"`
		Password *string `json:"password"`
		Music    *bool   `json:"music_enabled"`
		Auto     *bool   `json:"auto_connect"`
		// Inside: true — войти, false — выйти.
		Inside *bool `json:"inside"`
	}
	if err := read(r, &in); err != nil {
		return err
	}
	store := s.Desk.Store
	room, err := store.Room(claims.Room)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	before := room
	room.Keep = claims.Keep
	if in.URL != nil {
		room.URL = strings.TrimSpace(*in.URL)
	}
	if room.URL == "" {
		return errNoRoom
	}
	if err := CheckURL(room.URL); err != nil {
		return failure{http.StatusBadRequest, err.Error()}
	}
	if in.Password != nil {
		room.Password = *in.Password
	}
	if in.Music != nil {
		room.Music = *in.Music
	}
	if in.Auto != nil {
		room.Auto = *in.Auto
	}
	if err := store.SaveRoom(room); err != nil {
		return err
	}
	defer s.Desk.Wake()
	asked := func(flag *bool, value bool) bool { return flag != nil && *flag == value }
	switch {
	case asked(in.Inside, false) || asked(in.Auto, false) && before.Auto:
		return store.Stop(claims.Room)
	case asked(in.Inside, true) || room.Auto:
		return store.Start(claims.Room, room.Password != before.Password)
	}
	return nil
}

func (s *Server) test(_ *http.Request, claims auth.Claims) error {
	if err := s.Desk.Store.Start(claims.Room, false); errors.Is(err, ErrNotFound) {
		return errNoRoom
	} else if err != nil {
		return err
	}
	defer s.Desk.Wake()
	return s.Desk.Store.WantTest(claims.Room)
}

func (s *Server) bind(r *http.Request, claims auth.Claims) error {
	var in struct {
		Bind  string `json:"bind"`
		Label string `json:"bind_label"`
	}
	if err := read(r, &in); err != nil {
		return err
	}
	if len(in.Bind) > 200 || len(in.Label) > 400 {
		return failure{http.StatusUnprocessableEntity, "Слишком длинно"}
	}
	return s.Desk.Store.Bind(claims.Room, r.PathValue("id"), in.Bind, in.Label)
}

type tableView struct {
	ID           string        `json:"id"`
	RoomURL      string        `json:"room_url"`
	Status       string        `json:"status"`
	StatusLabel  string        `json:"status_label"`
	StatusDetail string        `json:"status_detail"`
	TestReport   string        `json:"test_report"`
	Created      time.Time     `json:"created_at"`
	Bytes        int64         `json:"bytes"`
	Participants []Participant `json:"participants"`
}

type roomView struct {
	RoomURL     string     `json:"room_url"`
	HasPassword bool       `json:"has_password"`
	Music       bool       `json:"music_enabled"`
	Auto        bool       `json:"auto_connect"`
	Inside      bool       `json:"inside"`
	Warning     string     `json:"warning"`
	Table       *tableView `json:"table"`
}

var labels = map[string]string{
	"joining": "подключается", "live": "в комнате", "lobby": "ждёт в лобби",
	"stopping": "выходит", "ready": "не подключён", "error": "ошибка",
}

func (s *Server) view(label string) (roomView, error) {
	store := s.Desk.Store
	room, err := store.Room(label)
	if errors.Is(err, ErrNotFound) {
		return roomView{}, nil
	} else if err != nil {
		return roomView{}, err
	}
	out := roomView{
		RoomURL: room.URL, HasPassword: room.Password != "", Music: room.Music, Auto: room.Auto,
		Warning: store.Warning(time.Now()),
	}
	run, err := store.Latest(label)
	if errors.Is(err, ErrNotFound) {
		return out, nil
	} else if err != nil {
		return out, err
	}
	people, err := store.Participants(run.ID)
	if err != nil {
		return out, err
	}
	table := tableView{
		ID: run.ID, RoomURL: run.URL, Status: run.Status, StatusLabel: labels[run.Status], StatusDetail: run.Detail,
		TestReport: run.TestReport, Created: run.Created, Participants: people,
	}
	for _, p := range people {
		table.Bytes += p.Bytes
	}
	out.Inside = run.Status == "joining" || run.Status == "live" || run.Status == "lobby"
	out.Table = &table
	return out, nil
}
