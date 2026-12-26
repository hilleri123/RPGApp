package core

import (
	"context"
	"net/http"

	"github.com/gorilla/websocket"
)

// Сокет сессии — /session/ws/{id}. Оболочку, пакеты, действия и RPC ведёт sessionalone.go,
// журнал стола (object_changes) — sessionchanges.go.

// Маршрут сокета разбирает visibleRoutes: его путь пересекается с /session/{id}/visible.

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
		// Рукопожатие принимается, потом сокет закрывается: без входа — 1008, как было у Python.
		client.close(websocket.ClosePolicyViolation)
		return
	}
	ctx := context.WithoutCancel(r.Context())
	pipe := &sessionPipe{session: r.PathValue("session_id"), user: user, client: client}
	watch := s.watchChanges(ctx, pipe)
	if watch != nil {
		defer s.changes.remove(watch)
	}
	s.sessionAlone(ctx, pipe, ws, watch)
}
