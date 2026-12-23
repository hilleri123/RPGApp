package core

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"
)

// Знак игрока (scene_cue): рука, палец вверх или вниз. Состояния не меняет и в журнал не пишется:
// всем за столом — мастеру и игрокам — приходит тост с именем и значком персонажа и цветом игрока.

func parseCueAction(b *Body) (wsAction, bool) {
	role, kind, ok := actionBase(b)
	if !ok || role != "player" || kind != "scene_cue" {
		return wsAction{}, false
	}
	cue, okK := reqStr(b, "kind")
	if !okK || b.Err() != nil || cue != "hand" && cue != "up" && cue != "down" {
		return wsAction{}, false
	}
	var message []byte
	var recipients []uuid.UUID
	session := ""
	return wsAction{role: "player", kind: kind, fields: []string{},
		run: func(ctx context.Context, s *Server, w *liveWorld, u User) (bool, error) {
			speaker, users, err := s.cueSpeaker(ctx, w, u.ID)
			if err != nil || speaker == nil {
				return false, err
			}
			message, err = json.Marshal(struct {
				MsgType string  `json:"msg_type"`
				Kind    string  `json:"kind"`
				Name    string  `json:"name"`
				IconURL *string `json:"icon_url"`
				Color   string  `json:"color"`
			}{"scene_cue", cue, speaker.name, speaker.icon, speaker.color})
			recipients, session = users, w.session.String()
			return err == nil, err
		},
		after: func(s *Server) {
			for _, u := range recipients {
				s.sessions.send(session, u, message)
			}
		}}, true
}

type cueFrom struct {
	name  string
	icon  *string
	color string
}

// cueSpeaker — scene_cue_speaker и get_recipients: кто подал знак и кому его показать.
// Персонаж — из сценария, а если его там нет — снимок в списке игроков.
func (s *Server) cueSpeaker(ctx context.Context, w *liveWorld, user uuid.UUID) (*cueFrom, []uuid.UUID, error) {
	if !w.isPlayer(user) {
		return nil, nil, nil
	}
	text, err := s.Redis.Do(ctx, "JSON.GET", sessionKey(w.session, w.launched), ".players").Text()
	if err != nil {
		return nil, nil, err
	}
	type card struct {
		Name    *string `json:"name"`
		IconURL *string `json:"icon_url"`
		ImgURL  *string `json:"img_url"`
	}
	var players []struct {
		CharacterID any     `json:"character_id"`
		Color       *string `json:"color"`
		User        *struct {
			ID any `json:"id"`
		} `json:"user"`
		Character *card `json:"character"`
	}
	if err := json.Unmarshal([]byte(text), &players); err != nil {
		return nil, nil, err
	}
	recipients := []uuid.UUID{w.master}
	var from *cueFrom
	found := false
	for _, p := range players {
		var id *uuid.UUID
		if p.User != nil {
			id = uidOf(p.User.ID)
		}
		if id != nil {
			recipients = append(recipients, *id)
		}
		if found || id == nil || *id != user {
			continue
		}
		found = true
		character := uidOf(p.CharacterID)
		if character == nil {
			continue
		}
		var source *card
		if w.has("player_character", *character) {
			c, err := s.characterIn(ctx, s.DB, inScenarioHero, w.scenario, *character, missing)
			if err != nil {
				return nil, nil, err
			}
			source = &card{Name: &c.Name, IconURL: c.IconURL, ImgURL: c.ImgURL}
		} else if p.Character != nil {
			source = p.Character
			source.IconURL, source.ImgURL = httpURL(source.IconURL), httpURL(source.ImgURL)
		}
		if source == nil || source.Name == nil || *source.Name == "" {
			continue
		}
		f := &cueFrom{name: *source.Name, icon: source.IconURL, color: "#ffffff"}
		if f.icon == nil || *f.icon == "" {
			f.icon = source.ImgURL
		}
		if f.icon != nil && *f.icon == "" {
			f.icon = nil
		}
		if p.Color != nil && *p.Color != "" {
			f.color = *p.Color
		}
		from = f
	}
	return from, recipients, nil
}
