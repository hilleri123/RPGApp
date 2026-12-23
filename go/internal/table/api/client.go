// Package api — разговор с сервером: ядро говорит, что играет, и отдаёт музыку, transcript принимает запись.
package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"rpg/internal/auth"
)

// Audio — что сейчас играет в сессии.
type Audio struct {
	Path       string  `json:"path"`
	Volume     float64 `json:"volume"`
	Loop       bool    `json:"loop"`
	Playing    bool    `json:"playing"`
	Position   float64 `json:"position_sec"`
	PositionAt string  `json:"position_at"`
	// Заготовка трека: играет кусок файла от StartSec до EndSec (nil — до конца).
	StartSec float64  `json:"start_sec"`
	EndSec   *float64 `json:"end_sec"`
}

// Cut — играет ли кусок файла, а не файл целиком.
func (a *Audio) Cut() bool { return a.StartSec > 0 || a.EndSec != nil }

// Source — что именно звучит: файл и кусок в нём.
func (a *Audio) Source() string {
	if !a.Cut() {
		return a.Path
	}
	end := ""
	if a.EndSec != nil {
		end = strconv.FormatFloat(*a.EndSec, 'f', 3, 64)
	}
	return a.Path + "#" + strconv.FormatFloat(a.StartSec, 'f', 3, 64) + "-" + end
}

// Within переводит место в файле в место внутри куска: по кругу — снова с начала куска,
// один раз — не дальше его конца.
func (a *Audio) Within(pos float64) float64 {
	if !a.Cut() {
		return pos
	}
	if pos < a.StartSec {
		return a.StartSec
	}
	if a.EndSec == nil || *a.EndSec <= a.StartSec || pos < *a.EndSec {
		return pos
	}
	if !a.Loop {
		return *a.EndSec
	}
	return a.StartSec + math.Mod(pos-a.StartSec, *a.EndSec-a.StartSec)
}

// State — что ядро знает о комнате.
type State struct {
	State   string `json:"state"` // open | closed | moved
	MovedTo string `json:"moved_to"`
	Audio   *Audio `json:"audio"`
}

// ErrGone: эта запись не нужна, игру прервали или удалили.
var ErrGone = errors.New("запись больше не нужна")

type Client struct {
	Base    string // ядро
	Records string // transcript, куда сдаётся запись
	Auth    *auth.Identity
	HTTP    *http.Client
}

func New(core, records, secret string) Client {
	core = strings.TrimRight(core, "/")
	return Client{
		Base: core, Records: strings.TrimRight(records, "/"), HTTP: &http.Client{},
		Auth: &auth.Identity{URL: core + "/auth/token", ID: "table-bridge", Secret: secret},
	}
}

func (c Client) do(ctx context.Context, method, target, kind string, body io.Reader, into any) error {
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return err
	}
	if file, ok := body.(*os.File); ok {
		info, err := file.Stat()
		if err != nil {
			return err
		}
		req.ContentLength = info.Size()
	}
	if err := c.Auth.Sign(req); err != nil {
		return err
	}
	req.Header.Set("Content-Type", kind)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusGone:
		return ErrGone
	case resp.StatusCode == http.StatusUnauthorized:
		c.Auth.Drop()
		fallthrough
	case resp.StatusCode != http.StatusOK:
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		return fmt.Errorf("%s: %s %s", req.URL.Path, resp.Status, raw)
	}
	return json.NewDecoder(resp.Body).Decode(into)
}

func (c Client) json(method, target string, body, into any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return c.do(ctx, method, target, "application/json", bytes.NewReader(raw), into)
}

// Room — что ядру надо знать о комнате: звучит ли в ней музыка сессии и куда звать игроков.
type Room struct {
	Music    bool   `json:"music"`
	URL      string `json:"room_url"`
	Password string `json:"password"`
}

// States спрашивает о комнатах по меткам.
func (c Client) States(rooms map[string]Room) (map[string]State, error) {
	var out map[string]State
	return out, c.json(http.MethodPost, c.Base+"/internal/tables/state", map[string]any{"rooms": rooms}, &out)
}

// PutRun отдаёт свежую копию захода: кто был, что играло, чем кончилось.
func (c Client) PutRun(id string, run any) error {
	var out struct{}
	return c.json(http.MethodPut, c.Records+"/runs/"+id, run, &out)
}

// PutSegment отдаёт кусок записи и сверяет, что сохранили ровно его.
func (c Client) PutSegment(run, id, participant string, started, ended time.Time, path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, file); err != nil {
		return err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	query := url.Values{
		"participant_id": {participant},
		"started_at":     {started.UTC().Format(time.RFC3339Nano)},
		"ended_at":       {ended.UTC().Format(time.RFC3339Nano)},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	var out struct {
		SHA256 string `json:"sha256"`
	}
	if err := c.do(ctx, http.MethodPut, c.Records+"/runs/"+run+"/segments/"+id+"?"+query.Encode(),
		"audio/ogg", file, &out); err != nil {
		return err
	}
	if want := hex.EncodeToString(sum.Sum(nil)); out.SHA256 != want {
		return fmt.Errorf("кусок %s дошёл с ошибкой", id)
	}
	return nil
}

// Track скачивает песню.
func (c Client) Track(ctx context.Context, path string, into io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Base+(&url.URL{Path: "/media/" + path}).EscapedPath(), nil)
	if err != nil {
		return err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("трек %s: %s", path, resp.Status)
	}
	_, err = io.Copy(into, resp.Body)
	return err
}
