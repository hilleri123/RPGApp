package core

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"golang.org/x/net/idna"
	"golang.org/x/text/unicode/norm"
)

// Email — адрес почты или null, как EmailStr у pydantic: «Имя <адрес>» сводится к адресу,
// домен пишется строчными. Проверка — главные правила email_validator, без проверки домена в сети.
func (b *Body) Email(name string) *string {
	s := b.Str(name, true)
	if s == nil {
		return nil
	}
	out, why := emailAddress(*s)
	if why != "" {
		b.bad(name, "value_error", "value is not a valid email address: "+why)
		return nil
	}
	return &out
}

var prettyEmail = func() *regexp.Regexp {
	nameChars := "[\\p{L}\\p{N}_!#$%&'*+\\-/=?^`{|}~]"
	unquoted := `((?:` + nameChars + `+\s+)*` + nameChars + `+)`
	return regexp.MustCompile(`^\s*(?:` + unquoted + `|"((?:[^"]|\")+)")?\s*<(.+)>\s*$`)
}()

// Домены, которые email_validator не пускает: служебные имена.
var specialDomains = []string{"arpa", "invalid", "local", "localhost", "onion", "test"}

const localSpecials = "!#$%&'*+-/=?^_`{|}~."

func emailAddress(raw string) (string, string) {
	if len([]rune(raw)) > 2048 {
		return "", "Length must not exceed 2048 characters"
	}
	if m := prettyEmail.FindStringSubmatch(raw); m != nil {
		raw = m[3]
	}
	email := strings.TrimSpace(raw)
	if strings.Count(email, "@") != 1 {
		return "", "The email address is not valid. It must have exactly one @-sign."
	}
	local, domain, _ := strings.Cut(email, "@")
	switch {
	case local == "":
		return "", "There must be something before the @-sign."
	case domain == "":
		return "", "There must be something after the @-sign."
	}
	local = norm.NFC.String(local)
	for _, r := range local {
		if r < 128 && !(unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune(localSpecials, r)) {
			return "", fmt.Sprintf("The email address contains invalid characters before the @-sign: %s.", charName(r))
		}
		if r >= 128 && (unicode.IsSpace(r) || unicode.IsControl(r)) {
			return "", fmt.Sprintf("The email address contains invalid characters before the @-sign: %s.", charName(r))
		}
	}
	switch {
	case strings.HasPrefix(local, "."):
		return "", "An email address cannot start with a period."
	case strings.HasSuffix(local, "."):
		return "", "An email address cannot have a period immediately before the @-sign."
	case strings.Contains(local, ".."):
		return "", "An email address cannot have two periods in a row."
	case len([]rune(local)) > 64:
		return "", fmt.Sprintf("The email address is too long before the @-sign (%d characters too many).", len([]rune(local))-64)
	}
	if strings.HasPrefix(domain, "[") {
		return "", "A bracketed IP address after the @-sign is not allowed here."
	}
	switch {
	case strings.HasPrefix(domain, "."):
		return "", "An email address cannot have a period immediately after the @-sign."
	case strings.HasSuffix(domain, "."):
		return "", "An email address cannot end with a period."
	case strings.Contains(domain, ".."):
		return "", "An email address cannot have two periods in a row."
	case strings.HasPrefix(domain, "-"):
		return "", "An email address cannot have a hyphen immediately after the @-sign."
	case strings.HasSuffix(domain, "-"):
		return "", "An email address cannot end with a hyphen."
	case strings.Contains(domain, ".-") || strings.Contains(domain, "-."):
		return "", "An email address cannot have a period and a hyphen next to each other."
	}
	for _, r := range domain {
		if r < 128 && !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '.') {
			return "", fmt.Sprintf("The part after the @-sign contains invalid characters: %s.", charName(r))
		}
	}
	ascii, err := idna.Lookup.ToASCII(domain)
	if err != nil {
		return "", "The part after the @-sign contains invalid characters (" + err.Error() + ")."
	}
	if !strings.Contains(ascii, ".") {
		return "", "The part after the @-sign is not valid. It should have a period."
	}
	for _, special := range specialDomains {
		if ascii == special || strings.HasSuffix(ascii, "."+special) {
			return "", "The part after the @-sign is a special-use or reserved name that cannot be used with email."
		}
	}
	tld := ascii[strings.LastIndex(ascii, ".")+1:]
	if strings.Trim(tld, "0123456789") == "" {
		return "", "The part after the @-sign is not valid. It is not within a valid top-level domain."
	}
	pretty, err := idna.Lookup.ToUnicode(ascii)
	if err != nil {
		pretty = ascii
	}
	return local + "@" + pretty, ""
}

func charName(r rune) string {
	switch r {
	case ' ':
		return "SPACE"
	case '\t':
		return "TAB"
	}
	return fmt.Sprintf("%q", string(r))
}
