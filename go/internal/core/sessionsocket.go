package core

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

// Сокет сессии — /session/ws/{id}. Его держит Go, а за каждым клиентом стоит такой же сокет к
// ядру на Python: игру пока ведёт оно. Go пропускает сообщения в обе стороны как есть, а
// действия, которые уже умеет сам, выполняет здесь же, не отдавая их Python. Журнал стола
// (object_changes) своим сокетам шлёт он же: sessionchanges.go.

// Маршрут сокета разбирает visibleRoutes: его путь пересекается с /session/{id}/visible.

var pythonDialer = &websocket.Dialer{
	HandshakeTimeout: 10 * time.Second,
	ReadBufferSize:   4096, WriteBufferSize: 4096,
}

func (s *Server) sessionSocket(w http.ResponseWriter, r *http.Request) {
	user, authErr := s.Who(w, r)
	header := http.Header{}
	for _, c := range w.Header().Values("Set-Cookie") {
		header.Add("Set-Cookie", c)
	}
	ws, err := lobbyUpgrader.Upgrade(w, r, header)
	if err != nil {
		return
	}
	client := &lobbyConn{ws: ws}
	if authErr != nil {
		// Python тоже сперва принимал рукопожатие, а потом закрывал: без входа — 1008.
		client.close(websocket.ClosePolicyViolation)
		return
	}
	ctx := context.WithoutCancel(r.Context())
	pipe := &sessionPipe{session: r.PathValue("session_id"), user: user, client: client, trail: &shadowTrail{}}
	// Журнал стола этому сокету шлёт Go, если разобрал стол; иначе — Python, как раньше.
	watch := s.watchChanges(ctx, pipe)
	if watch != nil {
		defer s.changes.remove(watch)
	}
	if s.NoPython {
		s.sessionAlone(ctx, pipe, ws, watch)
		return
	}
	up, code := s.dialPython(r, "/session/ws/"+url.PathEscape(r.PathValue("session_id")), header, watch != nil)
	if up == nil {
		client.close(code)
		return
	}
	upstream := &lobbyConn{ws: up}
	pipe.upstream = upstream
	s.sessions.add(pipe)
	defer s.sessions.remove(pipe)

	stop := make(chan struct{})
	defer close(stop)
	go keepAlive(client, stop)
	_ = ws.SetReadDeadline(time.Now().Add(3 * lobbyPing))
	ws.SetPongHandler(func(string) error { return ws.SetReadDeadline(time.Now().Add(3 * lobbyPing)) })

	// От Python к клиенту. Закрыл Python — закрываем клиента тем же кодом.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			kind, raw, err := up.ReadMessage()
			if err != nil {
				client.closeWith(closeOf(err))
				return
			}
			init := kind == websocket.TextMessage && isSessionInit(raw)
			if init || kind == websocket.TextMessage && isSessionUpdate(raw) {
				// Оболочку и пакеты клиенту собирает Go; не собрал — уходит сообщение Python.
				raw = s.shellFor(ctx, pipe, slices.Clone(raw), init)
			} else if watch != nil && kind == websocket.TextMessage && isObjectChanges(raw) {
				// Тот же человек сидит за столом и мимо Go: Python шлёт журнал всем его сокетам.
				s.Log.Info("Python прислал журнал сокету Go, отброшен", "session", pipe.session, "user", user.ID)
				continue
			}
			if client.writeKind(kind, raw) != nil {
				_ = up.Close()
				return
			}
			if init && watch != nil {
				s.changes.markReady(watch)
			}
		}
	}()

	// От клиента к Python.
	for {
		kind, raw, err := ws.ReadMessage()
		if err != nil {
			upstream.closeWith(closeOf(err))
			break
		}
		_ = ws.SetReadDeadline(time.Now().Add(3 * lobbyPing))
		if kind == websocket.TextMessage && s.sessionAction(ctx, pipe, raw) {
			continue
		}
		if upstream.writeKind(kind, raw) != nil {
			break
		}
	}
	<-done
	_ = ws.Close()
	_ = up.Close()
}

// dialPython открывает тот же сокет у ядра на Python. Вход идёт свежими куками: если Go
// только что продлил его, старая кука у Python уже не сработает.
func (s *Server) dialPython(r *http.Request, path string, renewed http.Header, changes bool) (*websocket.Conn, int) {
	target := *s.Python
	switch target.Scheme {
	case "https":
		target.Scheme = "wss"
	default:
		target.Scheme = "ws"
	}
	target.Path = strings.TrimSuffix(target.Path, "/") + path
	target.RawQuery = r.URL.RawQuery

	cookies := map[string]string{}
	var order []string
	for _, c := range r.Cookies() {
		if _, ok := cookies[c.Name]; !ok {
			order = append(order, c.Name)
		}
		cookies[c.Name] = c.Value
	}
	for _, c := range (&http.Response{Header: renewed}).Cookies() {
		if c.MaxAge < 0 || c.Value == "" {
			continue
		}
		if _, ok := cookies[c.Name]; !ok {
			order = append(order, c.Name)
		}
		cookies[c.Name] = c.Value
	}
	parts := make([]string, 0, len(order))
	for _, name := range order {
		parts = append(parts, (&http.Cookie{Name: name, Value: cookies[name]}).String())
	}

	h := http.Header{}
	if len(parts) > 0 {
		h.Set("Cookie", strings.Join(parts, "; "))
	}
	for _, name := range []string{"Authorization", "User-Agent", "Origin", "X-Forwarded-For", "X-Real-Ip"} {
		if v := r.Header.Get(name); v != "" {
			h.Set(name, v)
		}
	}
	if h.Get("X-Forwarded-For") == "" {
		if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
			h.Set("X-Forwarded-For", host)
		}
	}
	h.Set("Host", r.Host)
	if changes {
		h.Set(changesHeader, "go")
	}

	up, resp, err := pythonDialer.DialContext(r.Context(), target.String(), h)
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
			_ = resp.Body.Close()
		}
		s.Log.Warn("сокет сессии: ядро на Python не ответило", "session", r.PathValue("session_id"),
			"status", status, "err", err)
		return nil, websocket.CloseTryAgainLater
	}
	return up, 0
}

// closeOf — с каким кодом закрылась сторона. Оборванное без кадра закрытия соединение
// передаём дальше как 1006 нельзя (его не шлют), поэтому — 1001: собеседник ушёл.
func closeOf(err error) (int, string) {
	var ce *websocket.CloseError
	if e, ok := err.(*websocket.CloseError); ok {
		ce = e
	}
	if ce == nil {
		return websocket.CloseGoingAway, ""
	}
	switch ce.Code {
	case websocket.CloseNoStatusReceived:
		return websocket.CloseNormalClosure, ""
	case websocket.CloseAbnormalClosure, websocket.CloseTLSHandshake:
		return websocket.CloseGoingAway, ""
	}
	return ce.Code, ce.Text
}

func (c *lobbyConn) writeKind(kind int, raw []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = c.ws.SetWriteDeadline(time.Now().Add(lobbyWriteWait))
	return c.ws.WriteMessage(kind, raw)
}

func (c *lobbyConn) closeWith(code int, text string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = c.ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, text),
		time.Now().Add(time.Second))
	_ = c.ws.Close()
}

// isSessionInit — оболочка стола от Python: её msg_type идёт первым ключом.
func isSessionInit(raw []byte) bool {
	head := raw[:min(len(raw), 64)]
	return bytes.Contains(head, []byte(`"msg_type":"session_init"`)) || bytes.Contains(head, []byte(`"msg_type": "session_init"`))
}
