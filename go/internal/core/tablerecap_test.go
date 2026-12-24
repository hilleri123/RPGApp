package core

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestRecapDraft(t *testing.T) {
	noon := "полдень"
	got := recapDraft([]saidLine{{name: "Мастер", text: "Входим", gameTime: &noon}, {name: "участник", text: "Тихо"}},
		[]string{"запись"}, nil)
	want := "Черновик стола.\n\nРеплики\n- Мастер [полдень]: Входим\n- участник: Тихо\n\nХроника\n- запись\n"
	if got != want {
		t.Fatalf("черновик:\n%q\nждали\n%q", got, want)
	}
	if got := recapDraft(nil, nil, nil); got != "Черновик стола.\n\nЗа этот стол ещё нет реплик, хроники и ходов.\n" {
		t.Fatalf("пустой черновик: %q", got)
	}
	if got := recapParagraphs("a\n\n \n\nb\n\nc\n\nd\n\ne\n\nf\n\ng"); strings.Join(got, "|") != "a|b|c|d|e|f" {
		t.Fatalf("абзацы: %q", got)
	}
}

// TestRecapWithYandex — с ключом: модель правит черновик, к абзацам рисуются картинки.
func TestRecapWithYandex(t *testing.T) {
	png := []byte("\x89PNG картинка")
	var polls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Api-Key ключ" {
			t.Errorf("%s без ключа", r.URL.Path)
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch {
		case r.URL.Path == "/llm":
			if r.Header.Get("x-folder-id") != "папка" || body["modelUri"] != "gpt://папка/yandexgpt/latest" {
				t.Errorf("запрос к модели: %v", body)
			}
			text := dig(body["messages"].([]any)[1], "text").(string)
			if strings.Contains(text, "сломай") {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if strings.Contains(text, "молчи") {
				_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"alternatives": []any{}}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"alternatives": []any{
				map[string]any{"message": map[string]any{"text": "  Первый абзац.\n\nВторой абзац.  "}}}}})
		case r.URL.Path == "/art":
			seed := dig(body, "generationOptions", "seed").(string)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "op" + seed})
		case r.URL.Path == "/ops/op0":
			if polls.Add(1) == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{"done": false})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"done": true, "response": map[string]any{
				"image": base64.StdEncoding.EncodeToString(png)}})
		case r.URL.Path == "/ops/op1":
			_ = json.NewEncoder(w).Encode(map[string]any{"done": true})
		default:
			t.Errorf("лишний запрос %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	oldLLM, oldArt, oldOps, oldPause := yandexLLM, yandexArt, yandexOps, yandexPause
	yandexLLM, yandexArt, yandexOps, yandexPause = srv.URL+"/llm", srv.URL+"/art", srv.URL+"/ops/", time.Millisecond
	defer func() { yandexLLM, yandexArt, yandexOps, yandexPause = oldLLM, oldArt, oldOps, oldPause }()

	root := t.TempDir()
	s := &Server{Media: &Media{Root: root}, Yandex: &Yandex{Key: "ключ", Folder: "папка"}}
	ctx := context.Background()
	text, err := s.Yandex.polish(ctx, "черновик")
	if err != nil || text != "Первый абзац.\n\nВторой абзац." {
		t.Fatalf("правка: %q %v", text, err)
	}
	if text, err := s.Yandex.polish(ctx, "молчи"); err != nil || text != "молчи" {
		t.Fatalf("пустой ответ модели: %q %v", text, err)
	}
	if _, err := s.Yandex.polish(ctx, "сломай"); err == nil {
		t.Fatal("ошибка модели проглочена")
	}
	recap := uuid.New()
	images := s.illustrate(ctx, recap, recapParagraphs(text))
	if len(images) != 2 || images[0].URL == nil || images[0].Error != nil {
		t.Fatalf("картинки: %+v", images)
	}
	if *images[0].URL != "/media/table/recap/"+recap.String()+"-0.png" {
		t.Fatalf("адрес картинки: %s", *images[0].URL)
	}
	saved, err := os.ReadFile(filepath.Join(root, "table", "recap", recap.String()+"-0.png"))
	if err != nil || string(saved) != string(png) {
		t.Fatalf("файл картинки: %q %v", saved, err)
	}
	if images[1].URL != nil || images[1].Error != "пустой ответ" {
		t.Fatalf("пустая картинка: %+v", images[1])
	}

	s.Yandex = &Yandex{}
	if text, _ := s.Yandex.polish(ctx, "как есть"); text != "как есть" {
		t.Fatalf("без ключа черновик меняется: %q", text)
	}
	long := strings.Repeat("я", 600)
	images = s.illustrate(ctx, recap, []string{long})
	if images[0].Error != "YANDEX_API_KEY не задан, картинка не запрошена" || len([]rune(images[0].Prompt)) != 500 {
		t.Fatalf("без ключа: %+v", images[0])
	}
}
