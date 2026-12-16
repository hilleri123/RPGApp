package transcript

import (
	"bytes"
	"cmp"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"text/template"
	"time"
	_ "time/tzdata"
)

//go:embed game.tex.tmpl
var gameTex string

var moscow = func() *time.Location {
	zone, err := time.LoadLocation("Europe/Moscow")
	if err != nil {
		panic(err)
	}
	return zone
}()

var texSpecial = strings.NewReplacer(
	`\`, `\textbackslash{}`, "&", `\&`, "%", `\%`, "$", `\$`, "#", `\#`, "_", `\_`, "{", `\{`, "}", `\}`,
	"~", `\textasciitilde{}`, "^", `\textasciicircum{}`, "<", `\textless{}`, ">", `\textgreater{}`,
	// «[» сразу после переноса строки LaTeX принял бы за необязательный аргумент.
	"[", "{[}", "]", "{]}",
	// Стрелок нет в шрифтах PT, берём из математического.
	"→", `\ensuremath{\rightarrow}`, "←", `\ensuremath{\leftarrow}`,
	"↔", `\ensuremath{\leftrightarrow}`, "⇒", `\ensuremath{\Rightarrow}`,
)

// Эмодзи и прочее, чего нет в шрифтах PT: сборка не должна ломаться на квадратиках.
var unprintable = regexp.MustCompile(`[\x{10000}-\x{10FFFF}\x{2600}-\x{27BF}\x{FE0F}\x{200D}\x00-\x08\x0B-\x1F]`)

func tex(text string) string { return texSpecial.Replace(unprintable.ReplaceAllString(text, "")) }

var blankLine = regexp.MustCompile(`\n\s*\n`)

func texParagraphs(text string) string {
	var out []string
	for _, chunk := range blankLine.Split(text, -1) {
		if chunk = strings.TrimSpace(chunk); chunk != "" {
			out = append(out, strings.ReplaceAll(tex(chunk), "\n", " "))
		}
	}
	return strings.Join(out, "\n\n")
}

func local(t *time.Time, layout string) string {
	if t == nil {
		return ""
	}
	return t.In(moscow).Format(layout)
}

type page struct {
	*Course
	Recap     string
	Entries   []Entry
	HadSpeech bool
	Colors    []texColor
	Date      string
	Duration  string
}

type texColor struct{ Name, Hex string }

// color — имя цвета в документе; без цвета — запасное.
func (p *page) color(hex, fallback string) string {
	for _, c := range p.Colors {
		if c.Hex == hex {
			return c.Name
		}
	}
	return fallback
}

func (p *page) use(hex string) {
	if hex != "" && p.color(hex, "") == "" {
		p.Colors = append(p.Colors, texColor{fmt.Sprintf("who%d", len(p.Colors)), hex})
	}
}

// renderTex — исходник PDF.
func renderTex(course *Course, entries []Entry, recap string) (string, error) {
	p := &page{Course: course, Recap: recap, Entries: entries, Date: local(cmp.Or(course.Started, course.Finished), "02.01.2006")}
	for _, person := range course.People {
		p.use(person.Color)
	}
	for _, e := range entries {
		p.use(e.Color)
		p.HadSpeech = p.HadSpeech || e.Kind == "speech"
	}
	for _, card := range course.Characters {
		p.use(card.Color)
	}
	if course.Started != nil && course.Finished != nil && course.Finished.After(*course.Started) {
		minutes := int(course.Finished.Sub(*course.Started).Minutes())
		p.Duration = fmt.Sprintf("%d мин", minutes)
		if minutes >= 60 {
			p.Duration = fmt.Sprintf("%d ч %02d мин", minutes/60, minutes%60)
		}
	}
	t, err := template.New("game").Delims("<<", ">>").Funcs(template.FuncMap{
		"tex": tex, "paragraphs": texParagraphs, "join": strings.Join, "color": p.color,
		"hm": func(t any) string {
			if moment, ok := t.(time.Time); ok {
				return local(&moment, "15:04")
			}
			return local(t.(*time.Time), "15:04")
		},
	}).Parse(gameTex)
	if err != nil {
		return "", err
	}
	var out bytes.Buffer
	err = t.Execute(&out, p)
	return out.String(), err
}

var notInName = regexp.MustCompile(`[^\p{L}\p{N}_\-. \s]+`)

// fileName — под каким именем PDF увидят люди.
func fileName(course *Course) string {
	title := strings.Trim(notInName.ReplaceAllString(strings.ReplaceAll(course.Title, ":", "-"), ""), " .")
	return strings.TrimSpace(cut(cmp.Or(title, "игра"), 60)+" "+local(course.Started, "02.01.2006")) + ".pdf"
}

// permanentError — повтор не поможет: тот же исходник не соберётся и в следующий раз.
type permanentError struct{ error }

// compilePDF запускает XeLaTeX без shell-escape во временной папке. Ошибка — с хвостом лога.
func compilePDF(ctx context.Context, source string) ([]byte, error) {
	folder, err := os.MkdirTemp("", "report-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(folder)
	if err := os.WriteFile(filepath.Join(folder, "report.tex"), []byte(source), 0o600); err != nil {
		return nil, err
	}
	limited, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	command := exec.CommandContext(limited, "xelatex",
		"-no-shell-escape", "-interaction=nonstopmode", "-halt-on-error", "report.tex")
	command.Dir = folder
	output, err := command.CombinedOutput()
	if ctx.Err() != nil { // сервис останавливают
		return nil, ctx.Err()
	}
	var refused *exec.ExitError
	if errors.As(err, &refused) && limited.Err() == nil {
		if raw, err := os.ReadFile(filepath.Join(folder, "report.log")); err == nil {
			output = raw
		}
		return nil, permanentError{fmt.Errorf("xelatex не собрал PDF:\n%s", tail(string(output), 1500))}
	} else if err != nil {
		return nil, fmt.Errorf("xelatex: %w", err)
	}
	return os.ReadFile(filepath.Join(folder, "report.pdf"))
}

func tail(text string, limit int) string {
	letters := []rune(strings.ToValidUTF8(text, ""))
	return string(letters[max(len(letters)-limit, 0):])
}
