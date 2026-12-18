package rules

import (
	"cmp"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Formula — «d8+2+2к4»: отдельно кубики, отдельно прибавка. Игроки пишут и «к», и «d».
type Formula struct {
	Dice string // как просить у ядра: 1d8+2d4. Пусто — бросать нечего
	Flat int
}

var (
	formulaShape = regexp.MustCompile(`^[+-]?(\d*d\d+|\d+)([+-](\d*d\d+|\d+))*$`)
	formulaTerm  = regexp.MustCompile(`([+-]?)(?:(\d*)d(\d+)|(\d+))`)
)

// ParseFormula разбирает формулу броска. false — так кубики не записывают.
func ParseFormula(text string) (f Formula, ok bool) {
	plain := strings.NewReplacer("к", "d", "К", "d", "D", "d", "−", "-", "–", "-").Replace(strings.Join(strings.Fields(text), ""))
	if !formulaShape.MatchString(plain) {
		return f, false
	}
	dice := []string{}
	for _, term := range formulaTerm.FindAllStringSubmatch(plain, -1) {
		minus, sides, flat := term[1] == "-", term[3], term[4]
		if sides == "" {
			n, err := strconv.Atoi(flat)
			if err != nil || n > 1000 {
				return Formula{}, false
			}
			if minus {
				n = -n
			}
			f.Flat += n
			continue
		}
		count, _ := strconv.Atoi(cmp.Or(term[2], "1"))
		faces, _ := strconv.Atoi(sides)
		if minus || count < 1 || count > 50 || faces < 2 || faces > 1000 {
			return Formula{}, false
		}
		dice = append(dice, fmt.Sprintf("%dd%d", count, faces))
	}
	f.Dice = strings.Join(dice, "+")
	return f, true
}
