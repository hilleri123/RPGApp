package core

// Чат владельца заготовки. Внешнему клиенту не отдаём ни ключ модели, ни пропуск MCP.
import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/google/uuid"
)

func (s *Server) assistant(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		w.WriteHeader(404)
		return
	}
	sc, err := s.scenario(ctx, s.DB, id)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if sc.UserID == nil || *sc.UserID != u.ID || sc.IsSnapshot || sc.IsTest {
		w.WriteHeader(403)
		return
	}
	var input struct {
		Action, Message, Secret string
		IDs                     []uuid.UUID
	}
	var tasks []map[string]any
	var token string
	if r.Method == "POST" {
		if r.Header.Get("Content-Type") != "application/json" || json.NewDecoder(http.MaxBytesReader(w, r.Body, 32768)).Decode(&input) != nil || len(input.IDs) > 100 || len(input.Message) > 8000 || len(input.Secret) > 512 {
			w.WriteHeader(400)
			return
		}
		switch input.Action {
		case "save", "forget", "stop":
		case "run":
			if len(input.IDs) == 0 && input.Message == "" {
				w.WriteHeader(400)
				return
			}
			for _, tid := range input.IDs {
				t, e := scanTodo(s.DB.QueryRow(ctx, "SELECT "+todoColumns+" FROM scenario_todo WHERE scenario_id=$1 AND id=$2 AND NOT is_done", id, tid))
				if e != nil {
					w.WriteHeader(409)
					return
				}
				tasks = append(tasks, map[string]any{"comment_id": tid, "text": t.Text, "note": t.Note, "element_type": t.ElementType, "element_name": t.ElementName, "element_id": t.ElementID, "answer": t.Answer})
			}
			secret := make([]byte, 32)
			rand.Read(secret)
			token = "rpg_" + base64.RawURLEncoding.EncodeToString(secret)
			_, err = s.DB.Exec(ctx, `INSERT INTO api_token(id,user_id,name,token_hash,hint,scopes,scenario_ids,created_at,expires_at)
 VALUES($1,$2,'DeepSeek · чат', $3,$4,'["read","write","comments"]',$5::json,now(),now()+interval '11 minutes')`, uuid.New(), u.ID, tokenDigest(token), token[:10], jsonText([]string{id.String()}))
			if err != nil {
				s.answer(w, r, nil, err)
				return
			}
		default:
			w.WriteHeader(400)
			return
		}
	}
	data, _ := json.Marshal(map[string]any{"User": u.ID, "Scenario": id, "Action": input.Action, "Message": input.Message, "Secret": input.Secret, "Tasks": tasks, "Token": token})
	req, _ := http.NewRequestWithContext(ctx, "POST", "http://assistant:8096/chat", bytes.NewReader(data))
	res, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		w.WriteHeader(503)
		return
	}
	defer res.Body.Close()
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(res.StatusCode)
	io.Copy(w, io.LimitReader(res.Body, 2<<20))
}
