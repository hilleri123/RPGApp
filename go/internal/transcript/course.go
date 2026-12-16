package transcript

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"rpg/internal/auth"
)

// Course — ход игры без речи. Его отдаёт ядро: только оно знает правила, имена и журнал.
type Course struct {
	Title    string     `json:"title"`
	Scenario string     `json:"scenario"`
	Started  *time.Time `json:"started_at"`
	Finished *time.Time `json:"finished_at"`
	People   []Person   `json:"people"`
	// Voices — кто скрывается за привязкой голоса: master, character:<id>.
	Voices     map[string]Voice `json:"voices"`
	Marks      []Mark           `json:"marks"`
	Entries    []Entry          `json:"entries"`
	Characters []Card           `json:"characters"`
	Recipients Recipients       `json:"recipients"`
}

type Person struct {
	Name      string `json:"name"`
	Role      string `json:"role"`
	Character string `json:"character"`
	Color     string `json:"color"`
}

type Voice struct {
	Name  string `json:"name"`
	Color string `json:"color"`
}

// Mark — с какого реального времени на часах игры стояло это игровое.
type Mark struct {
	At       time.Time `json:"at"`
	GameTime string    `json:"game_time"`
}

type Entry struct {
	At       time.Time `json:"at"`
	Kind     string    `json:"kind"` // speech | action | roll | note
	Who      string    `json:"who"`
	Text     string    `json:"text"`
	Lines    []string  `json:"lines"`
	Color    string    `json:"color"`
	GameTime *string   `json:"game_time"`
}

type Card struct {
	Name       string      `json:"name"`
	Player     string      `json:"player"`
	Color      string      `json:"color"`
	Rows       [][2]string `json:"rows"`
	Wallet     string      `json:"wallet"`
	Containers []struct {
		Name  string   `json:"name"`
		Items []string `json:"items"`
	} `json:"containers"`
}

// Recipients: группа, где создали лобби, иначе мастер и игроки лично.
type Recipients struct {
	ChatID      int64   `json:"chat_id,omitempty"`
	ThreadID    int64   `json:"thread_id,omitempty"`
	TelegramIDs []int64 `json:"telegram_ids,omitempty"`
}

func (r Recipients) empty() bool { return r.ChatID == 0 && len(r.TelegramIDs) == 0 }

// Core отдаёт ход игры.
type Core struct {
	URL  string
	Auth *auth.Identity
	HTTP *http.Client
}

// Course спрашивает у ядра ход игры. ErrGone — такой игры уже нет.
func (c *Core) Course(ctx context.Context, session string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.URL+"/internal/games/"+session+"/course", nil)
	if err != nil {
		return nil, err
	}
	if err := c.Auth.Sign(req); err != nil {
		return nil, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("ядро не отвечает: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	switch {
	case err != nil:
		return nil, fmt.Errorf("ядро не отвечает: %w", err)
	case resp.StatusCode == http.StatusGone:
		return nil, ErrGone
	case resp.StatusCode != http.StatusOK:
		if resp.StatusCode == http.StatusUnauthorized {
			c.Auth.Drop()
		}
		return nil, fmt.Errorf("ядро не отдало ход игры: %s", resp.Status)
	}
	var course Course
	if err := json.Unmarshal(raw, &course); err != nil {
		return nil, fmt.Errorf("ход игры не разобрать: %w", err)
	}
	return raw, nil
}

// Реплики одного человека с паузой не больше этой склеиваются в абзац.
const speechJoin = 45 * time.Second

// При равном времени ход идёт раньше реплики о нём.
var kindOrder = map[string]int{"note": 0, "action": 1, "roll": 2, "speech": 3}

// timeline вплетает речь в ход игры по времени.
func (c *Course) timeline(runs []*Run) []Entry {
	entries := slices.Clone(c.Entries)
	for _, run := range runs {
		voices := map[string]Voice{}
		for _, p := range run.Participants {
			voice, known := c.Voices[p.Bind]
			if !known {
				voice.Name = cmp.Or(p.Name, "Участник")
			}
			voices[p.ID] = voice
		}
		for _, u := range run.Utterances {
			if text := strings.TrimSpace(u.Text); text != "" {
				voice := voices[u.ParticipantID]
				entries = append(entries, Entry{
					At: u.Started, Kind: "speech", Who: voice.Name, Color: voice.Color, Text: text, GameTime: c.gameTime(u.Started),
				})
			}
		}
	}
	slices.SortStableFunc(entries, func(a, b Entry) int {
		return cmp.Or(a.At.Compare(b.At), kindOrder[a.Kind]-kindOrder[b.Kind])
	})
	merged := entries[:0]
	var said time.Time
	for _, e := range entries {
		if e.Kind != "speech" {
			merged = append(merged, e)
			continue
		}
		if last := len(merged) - 1; last >= 0 && merged[last].Kind == "speech" && merged[last].Who == e.Who &&
			e.At.Sub(said) <= speechJoin {
			merged[last].Text += " " + e.Text
		} else {
			merged = append(merged, e)
		}
		said = e.At
	}
	return merged
}

func (c *Course) gameTime(at time.Time) *string {
	var shown *string
	for i := range c.Marks {
		if c.Marks[i].At.After(at) {
			break
		}
		shown = &c.Marks[i].GameTime
	}
	return shown
}

// recapSource — лента текстом, из неё помощник пишет пересказ.
func recapSource(entries []Entry) string {
	lines := make([]string, 0, len(entries))
	for _, e := range entries {
		switch e.Kind {
		case "speech":
			lines = append(lines, e.Who+": "+e.Text)
		case "action", "roll":
			detail := ""
			if len(e.Lines) > 0 {
				detail = ": " + strings.Join(e.Lines, "; ")
			}
			lines = append(lines, "["+cmp.Or(e.Who, "Мастер")+" — "+e.Text+detail+"]")
		default:
			lines = append(lines, "["+e.Text+"]")
		}
	}
	return strings.Join(lines, "\n")
}
