package whatsapp

import (
	"testing"

	"go.mau.fi/whatsmeow/types"
)

func TestNormalizePhone(t *testing.T) {
	for in, want := range map[string]string{
		"6281234567890":                "6281234567890",
		"+62 812-3456-7890":            "6281234567890",
		"6281234567890@s.whatsapp.net": "6281234567890",
		"081234567890":                 "",
		"123@g.us":                     "",
		"62812abc7890":                 "",
		"":                             "",
		"+":                            "",
		"1234567890123456":             "",
	} {
		if got, ok := NormalizePhone(in); got != want || ok != (want != "") {
			t.Errorf("NormalizePhone(%q) = %q, %v", in, got, ok)
		}
	}
}

func TestMatchPhones(t *testing.T) {
	pn := types.NewJID("62811", types.DefaultUserServer)
	got := MatchPhones([]string{"62899", "62811", "62822", "62811"}, []types.IsOnWhatsAppResponse{
		{Query: "+62822", JID: types.NewJID("62822", types.DefaultUserServer)},
		{Query: "+62811", JID: types.NewJID("555", types.HiddenUserServer), PhoneNumber: pn, IsIn: true},
	})
	for i, exists := range []bool{false, true, false, true} {
		if got[i].Exists != exists || (got[i].JID != nil) != exists {
			t.Errorf("result %d: %+v", i, got[i])
		}
	}
	if *got[1].JID != pn.String() {
		t.Errorf("jid = %s, want the phone number JID", *got[1].JID)
	}
}

func TestSummarizeGroupFindsOwnAdminRole(t *testing.T) {
	ownPN := types.JID{User: "62811", Device: 12, Server: types.DefaultUserServer}
	ownLID := types.NewJID("555", types.HiddenUserServer)
	other := types.GroupParticipant{JID: types.NewJID("999", types.HiddenUserServer), IsAdmin: true}
	for name, tc := range map[string]struct {
		self types.GroupParticipant
		want bool
	}{
		"by LID":          {types.GroupParticipant{JID: ownLID, IsAdmin: true}, true},
		"by phone number": {types.GroupParticipant{JID: ownPN.ToNonAD(), IsSuperAdmin: true}, true},
		"member only":     {types.GroupParticipant{JID: ownLID}, false},
	} {
		g := &types.GroupInfo{Participants: []types.GroupParticipant{other, tc.self}}
		if s := SummarizeGroup(g, ownPN, ownLID); s.IsAdmin != tc.want || s.ParticipantCount != 2 {
			t.Errorf("%s: %+v", name, s)
		}
	}
	g := &types.GroupInfo{Participants: []types.GroupParticipant{{IsAdmin: true}}}
	if SummarizeGroup(g, ownPN, types.EmptyJID).IsAdmin {
		t.Error("an empty JID must not match")
	}
}
