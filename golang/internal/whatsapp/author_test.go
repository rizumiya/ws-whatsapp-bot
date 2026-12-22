package whatsapp

import (
	"testing"

	"go.mau.fi/whatsmeow/types"
)

func TestResolveMessageAuthor(t *testing.T) {
	jid := func(s string) types.JID {
		if s == "" {
			return types.EmptyJID
		}
		j, err := types.ParseJID(s)
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	const own, user, lid, group = "62811:5@s.whatsapp.net", "62822@s.whatsapp.net", "999:3@lid", "120363@g.us"
	cases := []struct {
		name, chat, sender string
		sentByUs           bool
		want               string
		ok                 bool
	}{
		{"private incoming", user, "", false, user, true},
		{"private own", user, "", true, "62811@s.whatsapp.net", true},
		{"group explicit sender", group, lid, false, "999@lid", true},
		{"explicit sender wins", group, lid, true, "999@lid", true},
		{"group own", group, "", true, "62811@s.whatsapp.net", true},
		{"group unknown", group, "", false, "", false},
	}
	for _, c := range cases {
		got, ok := ResolveMessageAuthor(jid(c.chat), jid(c.sender), jid(own), c.sentByUs)
		if ok != c.ok || got.String() != c.want {
			t.Errorf("%s: got %q %v, want %q %v", c.name, got, ok, c.want, c.ok)
		}
	}
}
