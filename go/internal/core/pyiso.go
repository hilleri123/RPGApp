package core

import (
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// pyFromISO — пройдёт ли строка datetime.fromisoformat у Python 3.11: дата YYYY-MM-DD или
// YYYYMMDD, за ней через любой один знак время HH[:MM[:SS[.ffffff]]] (или слитно) и пояс.
func pyFromISO(v string) bool {
	_, ok := pyISOParts(v)
	return ok
}

// isoParts — разобранное fromisoformat время. zone — был ли пояс; offset — его смещение,
// offsetFine — смещение с секундами или долями (такое pydantic пишет по-своему).
type isoParts struct {
	date           time.Time
	h, mi, sec, us int
	zone           bool
	offset         int // секунды
	offsetUS       int // доли секунды смещения, со знаком смещения
	offsetFine     bool
}

// pyISOParts — datetime.fromisoformat у Python 3.11: разбор или отказ.
func pyISOParts(v string) (isoParts, bool) {
	var p isoParts
	date, rest := v, ""
	if wk, n := isoWeekDate(v); n > 0 {
		if !wk {
			return p, false
		}
		y, _ := digits(v[0:4])
		week, day := 0, 1
		if v[4] == '-' {
			week, _ = digits(v[6:8])
			if n == 10 {
				day, _ = digits(v[9:10])
			}
		} else {
			week, _ = digits(v[5:7])
			if n == 8 {
				day, _ = digits(v[7:8])
			}
		}
		// Понедельник первой недели — неделя, где 4 января.
		jan4 := time.Date(y, 1, 4, 0, 0, 0, 0, time.UTC)
		monday := jan4.AddDate(0, 0, -((int(jan4.Weekday()) + 6) % 7))
		p.date = monday.AddDate(0, 0, (week-1)*7+day-1)
		rest = v[n:]
		if rest == "" {
			return p, true
		}
		return p, pyTailParts(rest, &p)
	}
	switch {
	case len(v) >= 10 && v[4] == '-':
		date, rest = v[:10], v[10:]
	case len(v) >= 8:
		date, rest = v[:8], v[8:]
	default:
		return p, false
	}
	var y, m, d int
	var ok bool
	if strings.Contains(date, "-") {
		if date[7] != '-' {
			return p, false
		}
		y, ok = digits(date[0:4])
		m, ok = and(ok, date[5:7])
		d, ok = and(ok, date[8:10])
	} else {
		y, ok = digits(date[0:4])
		m, ok = and(ok, date[4:6])
		d, ok = and(ok, date[6:8])
	}
	if !ok || y < 1 || m < 1 || m > 12 || d < 1 || d > daysIn(y, m) {
		return p, false
	}
	p.date = time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
	if rest == "" {
		return p, true
	}
	return p, pyTailParts(rest, &p)
}

// pyTail — разделитель (любой один знак) и время с поясом.
func pyTail(rest string) bool {
	var p isoParts
	return pyTailParts(rest, &p)
}

func pyTailParts(rest string, p *isoParts) bool {
	_, size := utf8.DecodeRuneInString(rest)
	clock := rest[size:]
	if clock == "" {
		return false
	}
	if i := strings.IndexAny(clock, "Z+-"); i >= 0 {
		zone := clock[i:]
		if !pyOffset(zone) {
			return false
		}
		p.zone = true
		if zone != "Z" {
			h, m, s, us, _ := pyClockParts(zone[1:])
			p.offset = h*3600 + m*60 + s
			p.offsetFine = s != 0 || us != 0
			p.offsetUS = us
			if zone[0] == '-' {
				p.offset, p.offsetUS = -p.offset, -us
			}
		}
		clock = clock[:i]
	}
	var ok bool
	p.h, p.mi, p.sec, p.us, ok = pyClockParts(clock)
	return ok
}

func digits(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	return n, err == nil
}

func and(ok bool, s string) (int, bool) {
	n, good := digits(s)
	return n, ok && good
}

func daysIn(y, m int) int {
	return time.Date(y, time.Month(m)+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

// pyClock — HH, HH:MM, HH:MM:SS, HH:MM:SS.ffffff или слитно HHMM, HHMMSS; доли через . или ,.
func pyClock(c string) bool {
	_, _, _, _, ok := pyClockParts(c)
	return ok
}

// pyClockParts — то же с разбором; доли длиннее шести знаков отрезаются.
func pyClockParts(c string) (h, m, s, us int, ok bool) {
	frac := ""
	if i := strings.IndexAny(c, ".,"); i >= 0 {
		c, frac = c[:i], c[i+1:]
		if _, ok := digits(frac); !ok {
			return 0, 0, 0, 0, false
		}
	}
	var parts []string
	if strings.Contains(c, ":") {
		parts = strings.Split(c, ":")
	} else {
		if len(c)%2 != 0 {
			return 0, 0, 0, 0, false
		}
		for i := 0; i < len(c); i += 2 {
			parts = append(parts, c[i:i+2])
		}
	}
	if len(parts) == 0 || len(parts) > 3 || frac != "" && len(parts) != 3 {
		return 0, 0, 0, 0, false
	}
	limits := []int{23, 59, 59}
	values := make([]int, 3)
	for i, p := range parts {
		if len(p) != 2 {
			return 0, 0, 0, 0, false
		}
		n, good := digits(p)
		if !good || n > limits[i] {
			return 0, 0, 0, 0, false
		}
		values[i] = n
	}
	if frac != "" {
		us, _ = digits((frac + "000000")[:6])
	}
	return values[0], values[1], values[2], us, true
}

// pyOffset — Z или ±HH[:MM[:SS[.ffffff]]], меньше суток.
func pyOffset(o string) bool {
	if o == "Z" {
		return true
	}
	if len(o) < 3 || o[0] != '+' && o[0] != '-' {
		return false
	}
	return pyClock(o[1:])
}

// isoWeekDate — YYYY-Www[-D] или YYYYWww[D]. n — длина даты; 0 — это не недельная дата.
func isoWeekDate(v string) (ok bool, n int) {
	var week, day string
	switch {
	case len(v) >= 8 && v[4] == '-' && v[5] == 'W':
		week, n = v[6:8], 8
		if len(v) >= 10 && v[8] == '-' {
			day, n = v[9:10], 10
		}
	case len(v) >= 7 && v[4] == 'W':
		week, n = v[5:7], 7
		if len(v) >= 8 && v[7] >= '0' && v[7] <= '9' {
			day, n = v[7:8], 8
		}
	default:
		return false, 0
	}
	y, good := digits(v[0:4])
	w, good := and(good, week)
	d := 1
	if day != "" {
		d, good = and(good, day)
	}
	if !good || y < 1 || w < 1 || d < 1 || d > 7 {
		return false, n
	}
	// В году 53 недели, если 28 декабря приходится на 53-ю.
	_, last := time.Date(y, 12, 28, 0, 0, 0, 0, time.UTC).ISOWeek()
	return w <= last, n
}
