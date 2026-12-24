package core

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Время игры (timeline_manager.set_session_time): мастер ставит текущее время стола, оно ложится
// в документ Redis и отметкой в game_time_mark — по ним итог игры сверяет запись с ходом сюжета.

// gameTime — разобранное время: dump — как его пишет pydantic, mark — format_game_time (UTC без пояса).
type gameTime struct {
	dump, mark string
}

// parseGameTime — parse_game_time: fromisoformat после замены Z на +00:00.
func parseGameTime(v string) (gameTime, bool) {
	p, ok := pyISOParts(strings.ReplaceAll(v, "Z", "+00:00"))
	if !ok {
		return gameTime{}, false
	}
	// Смещение меньше минуты, но не ноль: как его запишет pydantic, не проверено — пусть ведёт Python.
	if p.offsetFine && p.offset/60 == 0 {
		return gameTime{}, false
	}
	local := p.date.Add(time.Duration(p.h)*time.Hour + time.Duration(p.mi)*time.Minute +
		time.Duration(p.sec)*time.Second + time.Duration(p.us)*time.Microsecond)
	dump := local.Format("2006-01-02T15:04:05")
	if p.us != 0 {
		dump += fmt.Sprintf(".%06d", p.us)
	}
	if p.zone {
		// pydantic пишет пояс до минут, секунды смещения отбрасывает.
		minutes := p.offset / 60
		switch {
		case p.offset == 0 && p.offsetUS == 0:
			dump += "Z"
		case minutes < 0:
			dump += fmt.Sprintf("-%02d:%02d", -minutes/60, -minutes%60)
		default:
			dump += fmt.Sprintf("+%02d:%02d", minutes/60, minutes%60)
		}
	}
	// astimezone(utc): из местного времени вычитается полное смещение пояса.
	shift := time.Duration(p.offset)*time.Second + time.Duration(p.offsetUS)*time.Microsecond
	mark := local.Add(-shift).Format("2006-01-02T15:04:05")
	return gameTime{dump: dump, mark: mark}, true
}

func parseTimelineAction(b *Body) (wsAction, bool) {
	role, kind, ok := actionBase(b)
	if !ok || role != "master" || kind != "set_session_time" {
		return wsAction{}, false
	}
	when, ok := reqStr(b, "time")
	if !ok || b.Err() != nil {
		return wsAction{}, false
	}
	var at gameTime
	known := when != ""
	if known {
		if at, ok = parseGameTime(when); !ok {
			if pyFromISO(strings.ReplaceAll(when, "Z", "+00:00")) {
				return wsAction{}, false // fromisoformat примет, а Go такое смещение не пишет: пусть ведёт Python
			}
			known = false // ValueError — parse_game_time вернёт None, и Python откажет
		}
	}
	return wsAction{role: "master", kind: kind, fields: []string{"timeline"}, runtime: true,
		run: func(ctx context.Context, s *Server, w *liveWorld, _ User) (bool, error) {
			if !known {
				return false, nil // parse_game_time — None
			}
			value, _ := json.Marshal(at.dump)
			if err := s.Redis.Do(ctx, "JSON.SET", sessionKey(w.session, w.launched), ".timeline.current_time",
				string(value)).Err(); err != nil {
				return false, err
			}
			// _remember_game_time: отметка не держит действие — ошибку Python глотает.
			if _, err := s.DB.Exec(ctx, `INSERT INTO game_time_mark (id, session_id, real_at, game_time) VALUES ($1, $2, now(), $3)`,
				uuid.New(), w.session, at.mark); err != nil {
				s.Log.Warn("время игры: отметка не записана", "session", w.session, "err", err)
			}
			return true, nil
		}}, true
}
