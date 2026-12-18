// Package rules — всё, чем автор правил пользуется, чтобы описать ход: прочитать сцену,
// попросить бросок, изменить объекты, сказать, кто что видит.
//
// Своей базы у правил нет, и в игру они не пишут. Ядро присылает сцену и прежнее состояние
// хода, правила возвращают новое состояние и список операций, а применяет их ядро: в свой
// черёд и одной транзакцией.
package rules

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
)

// Action — один ход правил: «Свободный бросок», «Нанести урон».
//
// Методы получают Turn и меняют его. Ошибка Refuse отклоняет шаг: ход остаётся прежним,
// а текст видит тот, кто его прислал.
type Action interface {
	Key() string
	Start(*Turn) error
	Submit(*Turn) error
	// Patch сохраняет черновик: стадия хода не меняется.
	Patch(*Turn) error
	// Offer — кнопка хода в сцене. false — сейчас он недоступен никому.
	Offer(*Scene) (Offer, bool)
	// Visible — кому показать ход в нынешнем состоянии. Пусто — всем за столом.
	Visible(*Turn) []string
}

type (
	// Object — персонаж, NPC, предмет, препятствие или контейнер. Data понимают только правила.
	Object struct {
		ID         string         `json:"id"`
		Name       string         `json:"name"`
		Tags       []string       `json:"tags"`
		Data       map[string]any `json:"data"`
		Containers []Container    `json:"containers"`
		// Только у предметов.
		Qty      int  `json:"qty"`
		Equipped bool `json:"equipped"`
	}
	Container struct {
		ID        string         `json:"id"`
		Name      string         `json:"name"`
		Data      map[string]any `json:"data"`
		IsDefault bool           `json:"is_default"`
		Items     []Object       `json:"items"`
	}
	Scene struct {
		ID         string         `json:"id"`
		Name       string         `json:"name"`
		Data       map[string]any `json:"data"`
		Location   *Object        `json:"location"`
		Characters []Object       `json:"characters"`
		NPCs       []Object       `json:"npcs"`
		Items      []Object       `json:"items"`
		Obstacles  []Object       `json:"obstacles"`
	}
	Participants struct {
		GM        string `json:"gmUserId"`
		Initiator string `json:"initiatorUserId"`
	}
	Player struct {
		ID   string `json:"id"`
		User struct {
			ID       string `json:"id"`
			FullName string `json:"full_name"`
		} `json:"user"`
	}
	// Workflow — состояние хода. Ядро хранит его, не заглядывая внутрь, а экран рисует по нему стадию.
	Workflow struct {
		ActionKey string         `json:"actionKey"`
		StageKey  string         `json:"stageKey"`
		StageData map[string]any `json:"stageData"`
		Context   map[string]any `json:"context"`
		Status    string         `json:"status"`
		Tags      []string       `json:"tags"`
	}
	// Roll — бросок, который сделало ядро.
	Roll struct {
		Expression string `json:"expression"`
		Dice       []int  `json:"dice"`
		Sides      []int  `json:"dice_sides"`
		Total      int    `json:"total"`
		SeedHash   string `json:"seed_hash"`
		// Gesture — хэш самого рисунка, SeedImage — где он сохранён. Пусто, если рисунка не было.
		Gesture   string  `json:"gesture"`
		SeedImage *string `json:"seed_image"`
	}
	// Ask — просьба бросить кости. Salt делает от одного рисунка разные броски: каждому участнику свой.
	Ask struct {
		ID         string `json:"id"`
		Expression string `json:"expression"`
		Seed       string `json:"seed"`
		Salt       string `json:"salt,omitempty"`
	}
	Issue struct {
		Path    string `json:"path"`
		Message string `json:"message"`
		Level   string `json:"level"`
	}
)

const (
	Active    = "active"
	Completed = "completed"
)

// Request — шаг хода, каким его присылает ядро.
type Request struct {
	System       string       `json:"system"`
	Kind         string       `json:"kind"` // start, submit, patch
	ActionKey    string       `json:"actionKey"`
	Actor        string       `json:"actorUserId"`
	Participants Participants `json:"participants"`
	Scene        Scene        `json:"scene"`
	Players      []Player     `json:"players"`
	Links        struct {
		CharacterToUser map[string]string `json:"characterToUserId"`
	} `json:"links"`
	Workflow *Workflow `json:"workflow"`
	// Input — то, что прислал экран.
	Input map[string]any `json:"input"`
	// Rolls — броски, о которых правила просили в прошлый раз.
	Rolls map[string]Roll `json:"rolls"`
}

// Response — ответ ядру. Непустой Need значит «брось это и спроси снова»: остальное тогда пусто.
type Response struct {
	OK             bool             `json:"ok"`
	Issues         []Issue          `json:"issues"`
	Workflow       *Workflow        `json:"workflow"`
	ParticipantIDs []string         `json:"participantIds"`
	Operations     []map[string]any `json:"operations"`
	LogEvents      []map[string]any `json:"logEvents"`
	CanClose       bool             `json:"can_close"`
	Need           []Ask            `json:"need,omitempty"`
}

// Turn — один шаг хода: запрос и то, что правила решили в ответ.
type Turn struct {
	Request
	// CanClose — участник может убрать окно хода.
	CanClose bool

	ops  []map[string]any
	logs []map[string]any
	need []Ask
}

type refusal struct{ issue Issue }

func (r refusal) Error() string { return r.issue.Message }

// Refuse отклоняет шаг с текстом для человека. path — поле, в котором ошибка, или пусто.
func Refuse(path, format string, args ...any) error {
	return refusal{Issue{Path: path, Message: fmt.Sprintf(format, args...), Level: "error"}}
}

// ErrStage — на такой стадии ход ничего не ждёт.
var ErrStage = Refuse("", "Неизвестная стадия хода")

// NoDraft — ход без черновиков: экран присылает решение целиком. Встраивается в Action.
type NoDraft struct{}

func (NoDraft) Patch(*Turn) error {
	return Refuse("", "У этого хода черновик не сохраняется")
}

var errNeedRoll = errors.New("нужен бросок")

// Roll бросает кости по рисунку игрока. Бросает ядро, поэтому в первый раз приходит ошибка:
// её надо просто вернуть. Ядро бросит и вызовет тот же шаг сначала, уже с результатом.
//
//	roll, err := t.Roll("damage", seed, "2d6")
//	if err != nil {
//		return err
//	}
func (t *Turn) Roll(id, seed, expression string) (Roll, error) {
	rolls, err := t.RollAll(Ask{ID: id, Expression: expression, Seed: seed})
	return rolls[id], err
}

// RollAll — то же для нескольких бросков разом. Ответ — по ID просьбы.
func (t *Turn) RollAll(asks ...Ask) (map[string]Roll, error) {
	for _, ask := range asks {
		if _, ok := t.Rolls[ask.ID]; !ok && !slices.Contains(t.need, ask) {
			t.need = append(t.need, ask)
		}
	}
	if len(t.need) > 0 {
		return nil, errNeedRoll
	}
	return t.Rolls, nil
}

// ── кто есть кто ────────────────────────────────────────────────────────────

func (t *Turn) IsGM() bool { return t.Actor != "" && t.Actor == t.Participants.GM }

// OnlyGM отказывает всем, кроме мастера. what — начало фразы: «Начать состязание».
func (t *Turn) OnlyGM(what string) error {
	if !t.IsGM() {
		return Refuse("", "%s может только мастер", what)
	}
	return nil
}

// Character — персонаж этой сцены.
func (t *Turn) Character(id string) *Object { return find(t.Scene.Characters, id) }

func (t *Turn) NPC(id string) *Object { return find(t.Scene.NPCs, id) }

func (t *Turn) Obstacle(id string) *Object { return find(t.Scene.Obstacles, id) }

// PlayerOf — кто играет за персонажа. Пусто — никто.
func (t *Turn) PlayerOf(character string) string { return t.Links.CharacterToUser[character] }

// CharacterOf — персонаж, за которого в этой сцене играет человек.
func (t *Turn) CharacterOf(user string) *Object {
	for i, c := range t.Scene.Characters {
		if user != "" && t.Links.CharacterToUser[c.ID] == user {
			return &t.Scene.Characters[i]
		}
	}
	return nil
}

func find(objects []Object, id string) *Object {
	i := slices.IndexFunc(objects, func(o Object) bool { return o.ID == id })
	if i < 0 {
		return nil
	}
	return &objects[i]
}

// Int — целое из data: нет поля или там не число — ноль.
func (o *Object) Int(key string) int { return Int(o.Data[key]) }

// ── состояние хода ──────────────────────────────────────────────────────────

// Begin заводит ход на первой стадии.
func (t *Turn) Begin(stage string, context any) {
	t.Workflow = &Workflow{ActionKey: t.ActionKey, StageKey: stage, Status: Active}
	t.SaveContext(context)
}

// Finish завершает ход.
func (t *Turn) Finish(stage string) {
	t.Workflow.StageKey, t.Workflow.Status = stage, Completed
}

// LoadContext раскладывает память хода в структуру, SaveContext кладёт её обратно.
func (t *Turn) LoadContext(into any) error { return convert(t.Workflow.Context, into) }

func (t *Turn) SaveContext(from any) {
	t.Workflow.Context = nil
	if err := convert(noNulls(from), &t.Workflow.Context); err != nil {
		panic(err) // структура автора правил не превращается в объект JSON
	}
}

// Stage кладёт поле в данные стадии: их читает экран.
func (t *Turn) Stage(key string, value any) {
	if t.Workflow.StageData == nil {
		t.Workflow.StageData = map[string]any{}
	}
	t.Workflow.StageData[key] = noNulls(value)
}

// ReadInput раскладывает присланное экраном в структуру.
func (t *Turn) ReadInput(into any) error {
	if err := convert(t.Input, into); err != nil {
		return Refuse("input", "Экран прислал не то, что ждали: %v", err)
	}
	return nil
}

func convert(from, into any) error {
	raw, err := json.Marshal(from)
	if err != nil {
		return err
	}
	return decode(raw, into)
}

// decode оставляет числа такими, какими они пришли: 1 не превращается в 1.0 и обратно.
func decode(raw []byte, into any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	return d.Decode(into)
}

// noNulls заменяет nil-списки пустыми: экраны ждут [], а не null.
func noNulls(value any) any {
	v := reflect.ValueOf(value)
	if !v.IsValid() {
		return nil
	}
	out := reflect.New(v.Type()).Elem()
	out.Set(v)
	fillEmpty(out)
	return out.Interface()
}

func fillEmpty(v reflect.Value) {
	switch v.Kind() {
	case reflect.Slice:
		if v.IsNil() {
			v.Set(reflect.MakeSlice(v.Type(), 0, 0))
			return
		}
		if simple(v.Type().Elem()) {
			return
		}
		list := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		reflect.Copy(list, v)
		v.Set(list)
		for i := range v.Len() {
			fillEmpty(v.Index(i))
		}
	case reflect.Map:
		if v.IsNil() || simple(v.Type().Elem()) {
			return
		}
		out := reflect.MakeMapWithSize(v.Type(), v.Len())
		for _, key := range v.MapKeys() {
			item := reflect.New(v.Type().Elem()).Elem()
			item.Set(v.MapIndex(key))
			fillEmpty(item)
			out.SetMapIndex(key, item)
		}
		v.Set(out)
	case reflect.Struct:
		for i := range v.NumField() {
			if f := v.Type().Field(i); f.IsExported() || f.Anonymous {
				fillEmpty(v.Field(i))
			}
		}
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() {
			return
		}
		inner := reflect.New(v.Elem().Type())
		inner.Elem().Set(v.Elem())
		fillEmpty(inner.Elem())
		if v.Kind() == reflect.Pointer {
			v.Set(inner)
		} else {
			v.Set(inner.Elem())
		}
	}
}

func simple(t reflect.Type) bool { return t.Kind() <= reflect.Complex128 || t.Kind() == reflect.String }
