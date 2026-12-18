package john

import (
	"fmt"
	"html"

	"rpg/internal/rules"
)

func printVoice(data map[string]any) string {
	var v voice
	if c := (&rules.Check{Data: data}); !c.Read(&v) || v.Profession == "" {
		return ""
	}
	return fmt.Sprintf("<p style='font-size:10pt'><strong>Профессия:</strong> %s &nbsp;|&nbsp; <strong>Жетоны:</strong> %d</p>",
		html.EscapeString(v.Profession), v.Tokens)
}
