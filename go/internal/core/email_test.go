package core

import "testing"

// Ответы EmailStr у pydantic 2.12 и email_validator 2.1 на те же адреса.
func TestEmailLikePydantic(t *testing.T) {
	good := map[string]string{
		"a@Example.COM":        "a@example.com",
		"Ab@b.co":              "Ab@b.co",
		"John <j@x.com>":       "j@x.com",
		" a@b.com ":            "a@b.com",
		"Ä@b.com":              "Ä@b.com",
		"a@пример.рф":          "a@пример.рф",
		"a@xn--80ak6aa92e.com": "a@аррӏе.com",
		"a@b.c":                "a@b.c",
	}
	for in, want := range good {
		got, why := emailAddress(in)
		if why != "" || got != want {
			t.Errorf("%q: %q %q, ждали %q", in, got, why, want)
		}
	}
	for _, in := range []string{"nope", "a@b", "a@@b.com", "@b.com", "a@b.test", "a@localhost", "a b@c.com",
		"a@b..com", "a@-b.com", "", "a.@b.com", ".a@b.com", "a..b@c.com"} {
		if got, why := emailAddress(in); why == "" {
			t.Errorf("%q пропущен как %q", in, got)
		}
	}
}
