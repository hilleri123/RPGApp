package room

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"rpg/internal/table/api"
	"rpg/internal/table/media"
)

// Clock — время в логах и отчётах. Смещение фиксированное: tzdata в образе не нужна.
var Clock = time.FixedZone("+03", 3*60*60)

// Core — то, что сервису нужно от сервера игры.
type Core interface {
	States(rooms map[string]api.Room) (map[string]api.State, error)
	PutRun(id string, run any) error
	PutSegment(run, id, participant string, started, ended time.Time, path string) error
}

// Desk держит ботов в комнатах и сдаёт записи сервису transcript.
//
// Сюда никто не звонит. Сервис сам спрашивает ядро раз в секунду, поэтому перезапуск
// любой стороны ничего не теряет: следующий вопрос всё выровняет.
type Desk struct {
	Store   *Store
	Core    Core
	Library *media.Library

	// enter подменяют тесты: настоящий вход идёт в Переговорку.
	enter func(ctx context.Context, s *seat, room Room)

	mu    sync.Mutex
	seats map[string]*seat
	audio map[string]*atomic.Pointer[api.Audio]
	wake  chan struct{}
}

func NewDesk(store *Store, core Core, library *media.Library) *Desk {
	d := &Desk{
		Store: store, Core: core, Library: library,
		seats: map[string]*seat{}, audio: map[string]*atomic.Pointer[api.Audio]{}, wake: make(chan struct{}, 1),
	}
	d.enter = d.sit
	return d
}

// Wake: мастер что-то поменял, ждать следующей секунды незачем.
func (d *Desk) Wake() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// Run работает до конца ctx, потом выводит ботов и дописывает файлы. Заходы при этом
// остаются открытыми: после перезапуска боты вернутся.
func (d *Desk) Run(ctx context.Context) {
	var loops sync.WaitGroup
	for _, loop := range []func(){
		func() { every(ctx, time.Second, 5*time.Second, d.wake, d.seatAll) },
		// Молчание дольше 15 секунд ядро считает поломкой и возвращает музыку в браузеры.
		func() { every(ctx, time.Second, 5*time.Second, nil, d.ask) },
		func() { every(ctx, 2*time.Second, time.Minute, nil, d.deliver) },
	} {
		loops.Add(1)
		go func() { defer loops.Done(); loop() }()
	}
	loops.Wait()
	d.mu.Lock()
	seats := d.seats
	d.seats = map[string]*seat{}
	d.mu.Unlock()
	for _, s := range seats {
		s.stop()
	}
	for _, s := range seats {
		<-s.over
	}
}

// every зовёт do снова и снова. Не вышло — пауза растёт, но не больше longest.
func every(ctx context.Context, pause, longest time.Duration, wake <-chan struct{}, do func() error) {
	wait, last := pause, ""
	for {
		if err := do(); err != nil {
			wait = min(wait*2, longest)
			if text := err.Error(); text != last { // одна и та же беда — одна строка в логе
				log.Printf("%v", err)
				last = text
			}
		} else {
			wait, last = pause, ""
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-wake:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// seatAll сажает и выводит ботов так, как записано в базе.
func (d *Desk) seatAll() error {
	runs, err := d.Store.Open()
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	open := map[string]bool{}
	for _, run := range runs {
		open[run.ID] = true
		current := d.seats[run.ID]
		if run.Status == "stopping" {
			if current == nil { // бота нет: вышел или не пережил перезапуск
				if err := d.Store.Finish(run.ID); err != nil {
					return err
				}
				if room, err := d.Store.Room(run.Label); err == nil && !room.Keep {
					if err := d.Store.EraseRun(run.ID); err != nil {
						return err
					}
				}
			} else {
				current.stop()
			}
			continue
		}
		room, err := d.Store.Room(run.Label)
		if err != nil {
			return err
		}
		if current == nil && d.occupied(run.Label) {
			continue // прежний бот ещё выходит: двое в одной комнате не нужны
		}
		if current == nil {
			ctx, cancel := context.WithCancel(context.Background())
			current = &seat{run: run, audio: d.audioOf(run.Label), stop: cancel, over: make(chan struct{})}
			current.music.Store(room.Music)
			current.auto.Store(room.Auto)
			d.seats[run.ID] = current
			go func(s *seat) {
				defer close(s.over)
				d.enter(ctx, s, room)
				cancel()
				d.mu.Lock()
				delete(d.seats, s.run.ID)
				d.mu.Unlock()
				d.Wake()
			}(current)
		}
		current.music.Store(room.Music)
		current.auto.Store(room.Auto)
		if run.TestWanted {
			current.test.Store(true)
		}
	}
	for id, s := range d.seats {
		if !open[id] { // заход стёрли
			s.stop()
		}
	}
	return nil
}

func (d *Desk) occupied(label string) bool {
	for _, s := range d.seats {
		if s.run.Label == label {
			return true
		}
	}
	return false
}

func (d *Desk) audioOf(label string) *atomic.Pointer[api.Audio] {
	if d.audio[label] == nil {
		d.audio[label] = &atomic.Pointer[api.Audio]{}
	}
	return d.audio[label]
}

// ask узнаёт у ядра, что играет и не кончилась ли игра, и говорит, где музыку слышно.
func (d *Desk) ask() error {
	rooms, err := d.Store.Rooms()
	if err != nil || len(rooms) == 0 {
		return err
	}
	d.mu.Lock()
	sounding := map[string]bool{}
	for _, s := range d.seats {
		if s.live.Load() && s.music.Load() {
			sounding[s.run.Label] = true
		}
	}
	d.mu.Unlock()
	question := map[string]api.Room{}
	for _, room := range rooms {
		question[room.Label] = api.Room{Music: sounding[room.Label], URL: room.URL, Password: room.Password}
	}
	states, err := d.Core.States(question)
	if err != nil {
		return err
	}
	for _, room := range rooms {
		state, known := states[room.Label]
		if !known {
			continue
		}
		switch state.State {
		case "open":
			d.mu.Lock()
			d.audioOf(room.Label).Store(state.Audio)
			d.mu.Unlock()
			continue
		case "moved":
			if err := d.Store.Move(room.Label, state.MovedTo); err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
		case "closed":
			if !room.Keep {
				err = d.Store.Erase(room.Label)
			} else if err = d.Store.Stop(room.Label); err == nil {
				err = d.Store.Forget(room.Label)
			}
			if err != nil {
				return err
			}
		}
		d.mu.Lock()
		delete(d.audio, room.Label)
		d.mu.Unlock()
		d.Wake()
	}
	return nil
}

type runCopy struct {
	Label        string        `json:"label"`
	RoomURL      string        `json:"room_url"`
	Status       string        `json:"status"`
	Detail       string        `json:"detail"`
	Created      time.Time     `json:"created_at"`
	Joined       *time.Time    `json:"joined_at"`
	Left         *time.Time    `json:"left_at"`
	Waiting      int           `json:"segments_waiting"` // кусков, которые ещё не отправлены
	Participants []Participant `json:"participants"`
	Music        []Span        `json:"music"`
}

// deliver сдаёт всё, чего на сервере ещё нет: сначала сам заход, потом куски записи.
func (d *Desk) deliver() error {
	runs, err := d.Store.Unsent()
	if err != nil {
		return err
	}
	var troubles []error
	for _, run := range runs {
		err := d.deliverRun(run)
		if errors.Is(err, api.ErrGone) {
			log.Printf("стол %s: игру прервали, запись стираю", run.ID)
			err = d.Store.EraseRun(run.ID)
		}
		if err != nil { // чужая беда не задерживает остальные столы
			troubles = append(troubles, fmt.Errorf("стол %s: %w", run.ID, err))
		}
	}
	return errors.Join(troubles...)
}

func (d *Desk) deliverRun(run Run) error {
	segments, err := d.Store.Segments(run.ID)
	if err != nil {
		return err
	}
	people, err := d.Store.Participants(run.ID)
	if err != nil {
		return err
	}
	music, err := d.Store.Spans(run.ID)
	if err != nil {
		return err
	}
	if err := d.Core.PutRun(run.ID, runCopy{
		Label: run.Label, RoomURL: run.URL, Status: run.Status, Detail: run.Detail,
		Created: run.Created, Joined: run.Joined, Left: run.Left,
		Waiting: len(segments), Participants: people, Music: music,
	}); err != nil {
		return err
	}
	if err := d.Store.RunSent(run.ID, run.Rev); err != nil {
		return err
	}
	for _, g := range segments {
		err := d.Core.PutSegment(run.ID, g.ID, g.ParticipantID, g.Started, g.Ended, d.Store.Path(g))
		if errors.Is(err, os.ErrNotExist) {
			log.Printf("стол %s: файл куска %s пропал, отдаю запись без него", run.ID, g.ID)
		} else if err != nil {
			return err
		}
		if err := d.Store.Confirmed(g); err != nil {
			return err
		}
	}
	return nil
}
