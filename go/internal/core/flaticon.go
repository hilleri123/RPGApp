package core

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Поиск иконок через публичный поиск Flaticon (app/services/flaticon.py). Ключ API не нужен.

const (
	flaticonSite = "https://www.flaticon.com"
	flaticonHome = "https://www.flaticon.com/ru/free-icons/"
)

var flaticonBrowser = map[string]string{
	"User-Agent":      "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36",
	"Accept-Language": "ru-RU,ru;q=0.9,en;q=0.8",
}

func (s *Server) flaticonRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /integrations/flaticon/credits", s.flaticonCredits)
	mux.HandleFunc("POST /integrations/flaticon/credits", s.rememberFlaticonCredit)
	mux.HandleFunc("GET /integrations/flaticon/search", s.flaticonSearch)
	mux.HandleFunc("GET /integrations/flaticon/icons/{icon_id}", s.flaticonIcon)
}

var notSlug = regexp.MustCompile(`[^a-z0-9]+`)

func authorPage(name string) string {
	slug := strings.Trim(notSlug.ReplaceAllString(strings.ToLower(strings.TrimSpace(name)), "-"), "-")
	if slug == "" {
		return flaticonHome
	}
	return "https://www.flaticon.com/authors/" + slug
}

// creditAuthor — автор так, как его пишет подпись: без лишних пробелов, не длиннее 80.
func creditAuthor(name string) (string, string) {
	clean := strings.Join(strings.Fields(name), " ")
	if runes := []rune(clean); len(runes) > 80 {
		clean = string(runes[:80])
	}
	if clean == "" {
		return "Flaticon", flaticonHome
	}
	return clean, authorPage(clean)
}

func (s *Server) flaticonCredits(w http.ResponseWriter, r *http.Request) {
	rows, err := s.DB.Query(r.Context(), `SELECT author_name, author_url FROM flaticon_credit ORDER BY author_name`)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	type credit struct {
		Name string `json:"author_name"`
		URL  string `json:"author_url"`
	}
	items := []credit{}
	seen := map[string]bool{}
	for rows.Next() {
		var name string
		var link *string
		if err := rows.Scan(&name, &link); err != nil {
			rows.Close()
			s.answer(w, r, nil, err)
			return
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		u := flaticonHome
		if link != nil && *link != "" {
			u = *link
		}
		items = append(items, credit{name, u})
	}
	if err := rows.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.answer(w, r, map[string]any{"items": items}, nil)
}

func (s *Server) rememberAuthor(ctx context.Context, icon int, name, link string) error {
	_, err := s.DB.Exec(ctx, `INSERT INTO flaticon_credit (icon_id, author_name, author_url, created_at) VALUES ($1, $2, $3, now())
		ON CONFLICT (icon_id) DO UPDATE SET author_name = $2, author_url = $3`, icon, name, link)
	return err
}

func (s *Server) rememberFlaticonCredit(w http.ResponseWriter, r *http.Request) {
	if _, err := s.Who(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	body, err := modelBody(raw)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	body.Required("icon_id")
	icon := body.IntOrNil("icon_id")
	if body.Has("icon_id") && icon == nil && body.Err() == nil {
		body.bad("icon_id", "int_type", "Input should be a valid integer")
	}
	if icon != nil && *icon <= 0 {
		body.bad("icon_id", "greater_than", "Input should be greater than 0")
	}
	author := body.Str("author_name", false)
	if err := body.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	given := ""
	if author != nil {
		given = *author
	}
	name, link := creditAuthor(given)
	if err := s.rememberAuthor(r.Context(), *icon, name, link); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.answer(w, r, map[string]bool{"ok": true}, nil)
}

// flaticonGet — запрос к Flaticon по IPv4, адрес за адресом: на части адресов Flaticon отвечает 403 или 429.
func flaticonGet(ctx context.Context, raw string, header map[string]string) (int, string, []byte) {
	target, err := url.Parse(raw)
	if err != nil {
		return 0, "", nil
	}
	host := target.Hostname()
	var addrs []string
	if ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", host); err == nil {
		for _, ip := range ips {
			addrs = append(addrs, ip.String())
		}
	}
	if len(addrs) == 0 {
		addrs = []string{host}
	}
	var lastStatus int
	var lastType string
	var lastBody []byte
	for _, addr := range addrs {
		dialer := &net.Dialer{Timeout: 8 * time.Second}
		client := &http.Client{Timeout: 8 * time.Second, Transport: &http.Transport{
			TLSClientConfig: &tls.Config{ServerName: host},
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, "tcp4", net.JoinHostPort(addr, "443"))
			},
		}}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
		if err != nil {
			return 0, "", nil
		}
		for k, v := range header {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		resp.Body.Close()
		if err != nil {
			continue
		}
		lastStatus, lastType, lastBody = resp.StatusCode, resp.Header.Get("Content-Type"), body
		if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusTooManyRequests {
			break
		}
	}
	return lastStatus, lastType, lastBody
}

func (s *Server) flaticonSearch(w http.ResponseWriter, r *http.Request) {
	if _, err := s.Who(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	term := strings.Join(strings.Fields(r.URL.Query().Get("q")), " ")
	if runes := []rune(term); len(runes) > 80 {
		term = string(runes[:80])
	}
	if term == "" {
		s.answer(w, r, nil, failure{status: http.StatusBadRequest, detail: "Введите запрос"})
		return
	}
	header := map[string]string{"Accept": "application/json, text/javascript, */*; q=0.01", "X-Requested-With": "XMLHttpRequest",
		"Referer": flaticonSite + "/search?word=" + pyQuote(term)}
	for k, v := range flaticonBrowser {
		header[k] = v
	}
	status, _, body := flaticonGet(r.Context(), flaticonSite+"/ajax/search/1?"+url.Values{"word": {term}}.Encode(), header)
	if status != http.StatusOK {
		s.answer(w, r, nil, failure{status: http.StatusBadGateway, detail: "Flaticon не ответил на поиск"})
		return
	}
	var payload any
	if err := json.Unmarshal(body, &payload); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.answer(w, r, map[string]any{"items": parseFlaticonSearch(payload)}, nil)
}

type iconHit struct {
	ID         int64  `json:"id"`
	PreviewURL string `json:"preview_url"`
	AuthorName string `json:"author_name"`
	AuthorURL  string `json:"author_url"`
}

func parseFlaticonSearch(payload any) []iconHit {
	hits := []iconHit{}
	root, _ := payload.(map[string]any)
	list, ok := root["items"].([]any)
	if !ok {
		list, _ = root["data"].([]any)
	}
	for _, raw := range list {
		item, ok := raw.(map[string]any)
		if !ok || item["id"] == nil {
			continue
		}
		preview := iconPreview(item)
		if preview == "" {
			continue
		}
		id, ok := flatInt(item["id"])
		if !ok {
			continue
		}
		name, link := iconAuthor(item)
		hits = append(hits, iconHit{id, preview, name, link})
		if len(hits) >= 24 {
			break
		}
	}
	return hits
}

func flatInt(v any) (int64, bool) {
	switch x := v.(type) {
	case float64:
		return int64(x), true
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return n, err == nil
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	}
	return 0, false
}

func iconPreview(item map[string]any) string {
	if images, ok := item["images"].(map[string]any); ok {
		for _, size := range []string{"128", "64", "256", "32"} {
			if u, ok := images[size].(string); ok && u != "" {
				return strings.ReplaceAll(u, `\/`, "/")
			}
		}
	}
	for _, key := range []string{"png", "png512"} {
		if u, ok := item[key].(string); ok && u != "" {
			return strings.ReplaceAll(u, `\/`, "/")
		}
	}
	return ""
}

func flatStr(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return ""
	case float64:
		if x == 0 {
			return ""
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	raw, _ := json.Marshal(v)
	return string(raw)
}

func iconAuthor(item map[string]any) (string, string) {
	if author, ok := item["author"].(map[string]any); ok {
		name, link := strings.TrimSpace(flatStr(author["name"])), strings.TrimSpace(flatStr(author["url"]))
		if name != "" {
			if link == "" {
				link = authorPage(name)
			}
			return name, link
		}
	}
	name := flatStr(item["team_name"])
	if name == "" {
		name = flatStr(item["teamName"])
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return "Flaticon", flaticonHome
	}
	return name, authorPage(name)
}

var errNoPicture = failure{status: http.StatusBadGateway, detail: "Не удалось скачать иконку"}

func (s *Server) flaticonIcon(w http.ResponseWriter, r *http.Request) {
	if _, err := s.Who(w, r); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	icon, err := strconv.Atoi(r.PathValue("icon_id"))
	if err != nil {
		s.answer(w, r, nil, failure{status: http.StatusUnprocessableEntity, problems: []problem{{Type: "int_parsing",
			Loc: []any{"path", "icon_id"}, Msg: "Input should be a valid integer, unable to parse string as an integer"}}})
		return
	}
	name, link := creditAuthor(r.URL.Query().Get("author_name"))
	header := map[string]string{"Accept": "image/png,image/*;q=0.8", "Referer": flaticonSite + "/"}
	for k, v := range flaticonBrowser {
		header[k] = v
	}
	status, kind, body := flaticonGet(r.Context(),
		fmt.Sprintf("https://cdn-icons-png.flaticon.com/256/%d/%d.png", icon/1000, icon), header)
	if status != http.StatusOK || len(body) == 0 {
		s.answer(w, r, nil, errNoPicture)
		return
	}
	png, err := iconBytes(kind, body)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if err := s.rememberAuthor(r.Context(), icon, name, link); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`inline; filename="flaticon-%d.png"`, icon))
	_, _ = w.Write(png)
}

// iconBytes — PNG из ответа CDN. Ссылка вместо картинки годится Python только для отказа: так и здесь.
func iconBytes(contentType string, body []byte) ([]byte, error) {
	kind, _, _ := mime.ParseMediaType(contentType)
	if strings.HasPrefix(strings.ToLower(kind), "image/") {
		return body, nil
	}
	var payload any
	if err := json.Unmarshal(body, &payload); err != nil {
		if len(body) >= 8 && string(body[:8]) == "\x89PNG\r\n\x1a\n" {
			return body, nil
		}
		return nil, failure{status: http.StatusBadGateway, detail: "Flaticon вернул ответ без картинки"}
	}
	noPicture := failure{status: http.StatusBadGateway, detail: "Flaticon вернул ответ без картинки"}
	root, ok := payload.(map[string]any)
	if !ok {
		return nil, noPicture
	}
	data := root
	if inner, ok := root["data"].(map[string]any); ok {
		data = inner
	}
	for _, key := range []string{"url", "download_url", "link"} {
		if u, ok := data[key].(string); ok && strings.HasPrefix(u, "https://") {
			return nil, errNoPicture // временную ссылку Python не скачивает
		}
	}
	return nil, noPicture
}
