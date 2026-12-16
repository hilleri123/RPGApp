package room

import (
	"context"
	"errors"
	"log"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"rpg/internal/table/api"
	"rpg/internal/table/discover"
	"rpg/internal/table/jingle"
	"rpg/internal/table/media"
	"rpg/internal/table/xmpp"
)

// seat — бот, который сидит в одной комнате.
type seat struct {
	run   Run
	audio *atomic.Pointer[api.Audio]
	music atomic.Bool
	auto  atomic.Bool
	test  atomic.Bool
	live  atomic.Bool
	stop  context.CancelFunc
	over  chan struct{}

	mu    sync.Mutex
	nicks map[string]string
}

// sit входит в комнату и остаётся в ней, пока не отпустят. Любой выход закрывает звонок
// и дописывает файлы.
func (d *Desk) sit(ctx context.Context, s *seat, room Room) {
	run := s.run.ID
	phase := "joining"
	status := func(state, detail string) {
		phase = state
		s.live.Store(state == "live")
		if err := d.Store.SetStatus(run, state, detail); err != nil {
			log.Printf("статус: %v", err)
		}
	}
	defer s.live.Store(false)
	fail := func(err error) {
		if ctx.Err() != nil {
			return
		}
		detail := err.Error()
		if strings.Contains(detail, "i/o timeout") || strings.Contains(detail, "TLS handshake timeout") {
			detail = "Переговорка не ответила вовремя"
		}
		log.Printf("стол %s: %v", run, err)
		if s.test.Load() {
			_ = d.Store.TestDone(run, "Стол: ошибка входа, "+detail)
		}
		if !s.auto.Load() {
			status("error", detail)
			return
		}
		status("joining", detail+", вхожу снова")
		select {
		case <-time.After(3 * time.Second):
		case <-ctx.Done():
		}
	}

	status("joining", "ищу комнату")
	cfg, err := discover.Discover(room.URL)
	if err != nil {
		fail(err)
		return
	}
	status("joining", cfg.Websocket)
	session, err := xmpp.Dial(cfg, room.Password)
	if err != nil {
		fail(err)
		return
	}
	defer session.Leave()
	if ctx.Err() != nil {
		return
	}
	var closeMedia func()
	defer func() {
		if closeMedia != nil {
			closeMedia()
		}
	}()
	book := media.NewBook()
	var cue *media.OpenCue
	played := func(audio *api.Audio) {
		closed, next := media.Follow(cue, audio, time.Now())
		cue = next
		if closed != nil {
			if err := d.Store.AddSpan(run, Span{
				Path: closed.Path, Started: closed.Started, Ended: closed.Ended, From: closed.From, To: closed.To,
			}); err != nil {
				log.Printf("отрезок музыки: %v", err)
			}
		}
	}
	defer func() { played(nil) }()

	_ = session.SetMuted(!s.music.Load())
	muted := !s.music.Load()
	gotJingle := false
	pulse := time.NewTicker(time.Second)
	defer pulse.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-pulse.C:
			if want := !s.music.Load(); want != muted {
				if err := session.SetMuted(want); err != nil {
					log.Printf("микрофон: %v", err)
				} else {
					muted = want
				}
			}
			if muted || phase != "live" {
				played(nil) // комната музыку не слышит
			} else {
				played(s.audio.Load())
			}
			if s.test.Load() && (phase == "live" || phase == "lobby") {
				s.test.Store(false)
				text := connectionReport(cfg.Websocket, phase, !muted, gotJingle)
				if err := session.Chat(text); err != nil {
					text += ". В чат не отправилось: " + err.Error()
				}
				if err := d.Store.TestDone(run, text); err != nil {
					log.Printf("отчёт теста: %v", err)
				}
			}
		case event, ok := <-session.Events:
			if !ok {
				fail(errors.New("соединение закрыто"))
				return
			}
			switch event.Kind {
			case "lobby":
				status("lobby", "модератор ещё не пустил")
			case "joined":
				_ = session.SetMuted(muted)
				status("live", cfg.Room+"@"+cfg.MUC)
			case "sources":
				book.Merge(event.Data)
			case "occupant":
				if event.Data == "focus" || strings.HasSuffix(event.From, "/focus") {
					continue
				}
				s.remember(event.From, event.Data)
				if _, err := d.Store.Participant(run, resource(event.From), event.Data); err != nil {
					log.Printf("участник: %v", err)
				}
			case "jingle":
				if jingle.IsP2P(event.Data, event.From) {
					if err := session.Decline(event.Data, event.From); err != nil {
						log.Printf("отказ от прямого звонка: %v", err)
					}
					continue
				}
				gotJingle = true
				if err := session.Ack(event.Data, event.From); err != nil {
					log.Printf("подтверждение видеомоста: %v", err)
				}
				call := media.Call{
					Audio: s.audio, Open: d.Library.Open, Book: book, NewFile: d.Store.NewFile,
					OnChunk: func(id, name string, started, ended time.Time, path string) {
						if err := d.Store.AddSegment(run, id, s.nick(id, name), started, ended, path); err != nil {
							log.Printf("кусок записи: %v", err)
							_ = os.Remove(path)
						}
					},
					OnProgress: func(id, name string, bytes int64, seconds float64, replaced string) {
						if replaced != "" {
							if err := d.Store.Replaced(run, replaced); err != nil {
								log.Printf("участник: %v", err)
							}
						}
						if id != "" {
							if err := d.Store.Progress(run, id, s.nick(id, name), bytes, seconds); err != nil {
								log.Printf("участник: %v", err)
							}
						}
					},
					OnLink: func(up bool) {
						detail := cfg.Room + "@" + cfg.MUC
						if !up {
							detail = "в комнате, но звук не проходит"
						}
						if err := d.Store.SetStatus(run, "live", detail); err != nil {
							log.Printf("статус: %v", err)
						}
					},
				}
				offer, err := jingle.ParseOffer(event.Data, event.From)
				if err != nil {
					log.Printf("разбор предложения видеомоста: %v", err)
					continue
				}
				answer, ssrc, done, err := call.Answer(ctx, event.Data, event.From)
				if err != nil {
					status("live", err.Error())
					continue
				}
				if err := session.Accept(offer, answer, ssrc); err != nil {
					done()
					status("live", err.Error())
					continue
				}
				log.Printf("видеомост принят %s", offer.SID)
				// Переехал видеомост — комната зовёт заново, прежний звонок закрываем.
				if closeMedia != nil {
					closeMedia()
				}
				closeMedia = done
			case "closed":
				fail(errors.New(event.Data))
				return
			}
		}
	}
}

func resource(jid string) string { return jid[strings.LastIndex(jid, "/")+1:] }

// Голос приходит с техническим номером, а имя — отдельно, при входе в комнату.
func (s *seat) remember(jid, name string) {
	if name = strings.TrimSpace(name); name == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.nicks == nil {
		s.nicks = map[string]string{}
	}
	s.nicks[jid], s.nicks[resource(jid)] = name, name
}

func (s *seat) nick(id, fallback string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, key := range []string{id, resource(id), fallback} {
		if name := s.nicks[key]; name != "" {
			return name
		}
	}
	return fallback
}

func connectionReport(websocket, phase string, music, sound bool) string {
	where, mic, link := "в комнате", "микрофон выключен", "ответа Jingle ещё нет"
	if phase == "lobby" {
		where = "ждёт в лобби"
	}
	if music {
		mic = "микрофон включён"
	}
	if sound {
		link = "Jingle есть"
	}
	return "Стол " + time.Now().In(Clock).Format("15:04:05") + ": " + strings.Join([]string{websocket, where, mic, link}, ", ")
}
