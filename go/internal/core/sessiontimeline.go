package core

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Время игры (timeline_manager.set_session_time): мастер ставит текущее время стола, оно ложится
// в документ Redis и отметкой в game_time_mark — по ним итог игры сверяет запись с ходом сюжета.

// gameTimeForm — формы, которые Go разбирает сам: дата, дата со временем через T или пробел,
// доли до шести знаков, пояс Z или ±HH:MM. Прочее fromisoformat пусть разбирает Python.
var gameTimeForm = regexp.MustCompile(`^(\d{4})-(\d{2})-(\d{2})(?:[T ](\d{2}):(\d{2})(?::(\d{2})(?:\.(\d{1,6}))?)?(Z|[+-]\d{2}:\d{2})?)?$`)

// gameTime — разобранное время: dump — как его пишет pydantic, mark — format_game_time (UTC без пояса).
type gameTime struct {
	dump, mark string
}

func parseGameTime(v string) (gameTime, bool) {
	// parse_game_time: value.replace("Z", "+00:00") — Z где угодно, кроме конца, Go не разбирает.
	if strings.Count(v, "Z") > 1 || strings.Contains(v, "Z") && !strings.HasSuffix(v, "Z") {
		return gameTime{}, false
	}
	p := gameTimeForm.FindStringSubmatch(v)
	if p == nil {
		return gameTime{}, false
	}
	num := func(s string) int { n, _ := strconv.Atoi(s); return n }
	y, mo, d := num(p[1]), num(p[2]), num(p[3])
	h, mi, sec := num(p[4]), num(p[5]), num(p[6])
	if y < 1 || mo < 1 || mo > 12 || d < 1 || d > daysIn(y, mo) || h > 23 || mi > 59 || sec > 59 {
		return gameTime{}, false
	}
	us := 0
	if p[7] != "" {
		us = num((p[7] + "000000")[:6])
	}
	zone, offset := "", 0
	switch tz := p[8]; {
	case tz == "Z":
		zone = "Z"
	case tz != "":
		oh, om := num(tz[1:3]), num(tz[4:6])
		if oh > 23 || om > 59 {
			return gameTime{}, false
		}
		offset = (oh*60 + om) * 60
		if tz[0] == '-' {
			offset = -offset
		}
		zone = tz
		if offset == 0 {
			zone = "Z"
		}
	}
	local := time.Date(y, time.Month(mo), d, h, mi, sec, us*1000, time.UTC)
	dump := local.Format("2006-01-02T15:04:05")
	if us != 0 {
		dump += fmt.Sprintf(".%06d", us)
	}
	dump += zone
	// astimezone(utc): из местного времени вычитается смещение пояса.
	mark := local.Add(-time.Duration(offset) * time.Second).Format("2006-01-02T15:04:05")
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
				return wsAction{}, false // fromisoformat примет, а Go такой вид не пишет: пусть ведёт Python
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
