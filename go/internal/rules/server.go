package rules

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"
	"slices"
)

// System — одна игра: её ходы, карточки и то, что о ней рассказать в итогах.
type System struct {
	ID string
	// Actions — ходы в том порядке, в каком их кнопки стоят в сцене.
	Actions []Action
	// Sheets — карточки по виду: character, npc, item, scene, wallet.
	Sheets        map[string]Sheet
	TellAction    func(Played) *Entry
	TellCharacter func(Object) []Row
}

// Book — все системы. common — ходы, которые есть в каждой.
type Book struct {
	common  []Action
	systems map[string]System
}

func NewBook(common []Action, systems ...System) *Book {
	b := &Book{common: common, systems: map[string]System{}}
	for _, system := range systems {
		b.systems[system.ID] = system
	}
	return b
}

func (b *Book) find(system, key string) Action {
	for _, action := range append(slices.Clone(b.systems[system].Actions), b.common...) {
		if action.Key() == key {
			return action
		}
	}
	return nil
}

// ErrUnknown — такого хода в системе нет: ядро и сервис разной версии.
var ErrUnknown = errors.New("неизвестный ход")

// Run выполняет один шаг хода.
func (b *Book) Run(request Request) (Response, error) {
	action := b.find(request.System, request.ActionKey)
	if action == nil {
		return Response{}, fmt.Errorf("%w: %s в %s", ErrUnknown, request.ActionKey, request.System)
	}
	var before *Workflow
	if request.Workflow != nil {
		if err := convert(request.Workflow, &before); err != nil {
			return Response{}, err
		}
	}
	t := &Turn{Request: request}
	err := step(action, t)

	var refused refusal
	switch {
	case errors.Is(err, errNeedRoll):
		return Response{OK: true, Need: t.need}, nil
	case errors.As(err, &refused):
		// Отклонённый шаг ничего не меняет, даже если правила успели начать.
		t = &Turn{Request: request}
		t.Workflow = before
		visible := []string{}
		if before != nil {
			visible = action.Visible(t)
		}
		return finish(Response{Issues: []Issue{refused.issue}, Workflow: before, ParticipantIDs: visible}), nil
	case err != nil:
		return Response{}, err
	}
	if request.Kind == "patch" {
		t.Workflow.StageKey = before.StageKey
	}
	return finish(Response{
		OK: true, Workflow: t.Workflow, ParticipantIDs: action.Visible(t),
		Operations: t.ops, LogEvents: t.logs, CanClose: t.CanClose,
	}), nil
}

func step(action Action, t *Turn) error {
	if t.Kind == "start" {
		t.Workflow = nil
		return action.Start(t)
	}
	if t.Workflow == nil {
		return errors.New("ход не начат")
	}
	if t.Workflow.Status != Active {
		return Refuse("", "Этот ход уже закончен")
	}
	switch t.Kind {
	case "submit":
		return action.Submit(t)
	case "patch":
		return action.Patch(t)
	}
	return fmt.Errorf("неизвестный шаг %q", t.Kind)
}

// finish ставит пустые списки вместо null: ядро и экран ждут списков.
func finish(r Response) Response {
	if r.Issues == nil {
		r.Issues = []Issue{}
	}
	if r.ParticipantIDs == nil {
		r.ParticipantIDs = []string{}
	}
	if r.Operations == nil {
		r.Operations = []map[string]any{}
	}
	if r.LogEvents == nil {
		r.LogEvents = []map[string]any{}
	}
	if w := r.Workflow; w != nil {
		if w.StageData == nil {
			w.StageData = map[string]any{}
		}
		if w.Context == nil {
			w.Context = map[string]any{}
		}
		if w.Tags == nil {
			w.Tags = []string{}
		}
	}
	return r
}

// maxBody — сцена со всеми персонажами и вещами. Рисунки бросков ядро сюда не шлёт.
const maxBody = 32 << 20

func (b *Book) Handler(log *slog.Logger) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusOK, map[string]bool{"ok": true})
	})
	mux.HandleFunc("POST /turn", answer(log, b.Run))
	mux.HandleFunc("POST /card", answer(log, b.Card))
	mux.HandleFunc("POST /convert", answer(log, b.Convert))
	mux.HandleFunc("POST /report", answer(log, b.Tell))
	mux.HandleFunc("POST /print", answer(log, b.Print))
	mux.HandleFunc("POST /scene", answer(log, func(ask struct {
		System string `json:"system"`
		Scene  Scene  `json:"scene"`
	}) (map[string][]map[string]any, error) {
		return b.Offered(ask.System, &ask.Scene)
	}))
	return mux
}

// answer разбирает запрос, вызывает правила и отдаёт их ответ.
func answer[In, Out any](log *slog.Logger, do func(In) (Out, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Ошибка в одном ходе не должна ронять правила остальным столам.
		defer func() {
			if broken := recover(); broken != nil {
				log.Error("правила упали", "path", r.URL.Path, "err", broken, "stack", string(debug.Stack()))
				reply(w, http.StatusInternalServerError, map[string]string{"detail": "Ошибка в правилах"})
			}
		}()
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		var in In
		if err == nil {
			err = decode(raw, &in)
		}
		if err != nil {
			reply(w, http.StatusUnprocessableEntity, map[string]string{"detail": "Запрос не разобран: " + err.Error()})
			return
		}
		out, err := do(in)
		switch {
		case errors.Is(err, ErrUnknown):
			reply(w, http.StatusNotFound, map[string]string{"detail": err.Error()})
		case err != nil:
			log.Error("правила не ответили", "path", r.URL.Path, "err", err)
			reply(w, http.StatusInternalServerError, map[string]string{"detail": "Ошибка в правилах"})
		default:
			reply(w, http.StatusOK, out)
		}
	}
}

func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
