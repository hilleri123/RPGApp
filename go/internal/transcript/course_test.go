package transcript

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// Одна игра через прежний сборщик на Python: новый обязан дать тот же документ.
type oldReport struct {
	Course   json.RawMessage `json:"course"`
	Recap    string          `json:"recap"`
	Source   string          `json:"source"`
	Tex      string          `json:"tex"`
	TexMute  string          `json:"tex_mute"`
	FileName string          `json:"file_name"`
	Speech   []struct {
		At   time.Time `json:"at"`
		Bind string    `json:"bind"`
		Name string    `json:"display_name"`
		Text string    `json:"text"`
	} `json:"speech"`
}

func sample(t *testing.T) (oldReport, *Course, []*Run) {
	t.Helper()
	raw, err := os.ReadFile("testdata/old_report.json")
	if err != nil {
		t.Fatal(err)
	}
	var old oldReport
	if err := json.Unmarshal(raw, &old); err != nil {
		t.Fatal(err)
	}
	var course Course
	if err := json.Unmarshal(old.Course, &course); err != nil {
		t.Fatal(err)
	}
	run := &Run{}
	for _, s := range old.Speech {
		id := s.Bind + "|" + s.Name
		run.Participants = append(run.Participants, Participant{ID: id, Name: s.Name, Bind: s.Bind})
		run.Utterances = append(run.Utterances, Utterance{ParticipantID: id, Text: s.Text, Started: s.At})
	}
	return old, &course, []*Run{run}
}

func same(t *testing.T, what, got, want string) {
	t.Helper()
	// Раздел сам начинает абзац: пустая строка перед ним ничего не меняет.
	plain := func(text string) []string {
		for strings.Contains(text, "\n\n\\sectionhead") {
			text = strings.ReplaceAll(text, "\n\n\\sectionhead", "\n\\sectionhead")
		}
		return strings.Split(text, "\n")
	}
	a, b := plain(got), plain(want)
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			t.Fatalf("%s, строка %d:\n есть %q\nнадо %q", what, i+1, a[i], b[i])
		}
	}
	if len(a) != len(b) {
		t.Fatalf("%s: строк %d, надо %d", what, len(a), len(b))
	}
}

func TestReportIsTheSameAsBefore(t *testing.T) {
	old, course, runs := sample(t)
	entries := course.timeline(runs)
	same(t, "вход пересказа", recapSource(entries), old.Source)
	got, err := renderTex(course, entries, old.Recap)
	if err != nil {
		t.Fatal(err)
	}
	same(t, "документ", strings.TrimSpace(got), old.Tex)
	if got, err = renderTex(course, course.timeline(nil), ""); err != nil {
		t.Fatal(err)
	}
	same(t, "игра без записи", strings.TrimSpace(got), old.TexMute)
	if got := fileName(course); got != old.FileName {
		t.Fatalf("имя файла %q, надо %q", got, old.FileName)
	}
}

func TestTexKeepsTextButNotCommands(t *testing.T) {
	for in, want := range map[string]string{
		`50% & $5 #1 a_b {x} ~ ^ \`: `50\% \& \$5 \#1 a\_b \{x\} \textasciitilde{} \textasciicircum{} \textbackslash{}`,
		"Удар 🎲 [d6]":               "Удар  {[}d6{]}",
	} {
		if got := tex(in); got != want {
			t.Errorf("%q → %q, надо %q", in, got, want)
		}
	}
}
