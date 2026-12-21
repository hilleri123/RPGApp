package xmpp

import (
	"strings"
	"testing"
)

func TestRefusalIsReadable(t *testing.T) {
	for xml, want := range map[string]string{
		`<presence type='error'><error type='cancel'><conflict xmlns='urn:ietf:params:xml:ns:xmpp-stanzas'/></error></presence>`:               "бот «Стол»",
		`<presence type="error"><error><not-allowed xmlns="urn:ietf:params:xml:ns:xmpp-stanzas"/></error></presence>`:                          "нужен её хозяин",
		`<presence type='error'><error><forbidden/><text xmlns='urn:ietf:params:xml:ns:xmpp-stanzas'>Room is closed</text></error></presence>`: "Room is closed",
		`<presence type='error'><error><gone/></error></presence>`:                                                                             "не пустила",
	} {
		if got := refusal(xml); !strings.Contains(got, want) {
			t.Errorf("%q: ждали «%s»", got, want)
		}
	}
}
