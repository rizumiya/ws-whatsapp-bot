package whatsapp

import (
	"strings"
	"time"

	"go.mau.fi/whatsmeow/types"
)

// GroupSummary is a joined group without its participant list, which can be very long.
type GroupSummary struct {
	JID              string    `json:"jid"`
	Name             string    `json:"name"`
	ParticipantCount int       `json:"participantCount"`
	IsAdmin          bool      `json:"isAdmin"`     // this session is an admin of the group
	IsAnnounce       bool      `json:"isAnnounce"`  // only admins can send messages
	IsCommunity      bool      `json:"isCommunity"` // parent of other groups, not a chat
	CreatedAt        time.Time `json:"createdAt"`
}

// SummarizeGroup needs both of the session's own JIDs because groups identify members by
// either phone number or LID.
func SummarizeGroup(g *types.GroupInfo, ownPN, ownLID types.JID) GroupSummary {
	s := GroupSummary{
		JID:              g.JID.String(),
		Name:             g.Name,
		ParticipantCount: max(g.ParticipantCount, len(g.Participants)),
		IsAnnounce:       g.IsAnnounce,
		IsCommunity:      g.IsParent,
		CreatedAt:        g.GroupCreated,
	}
	isOwn := func(jid types.JID) bool {
		jid = jid.ToNonAD()
		return !jid.IsEmpty() && (jid == ownPN.ToNonAD() || jid == ownLID.ToNonAD())
	}
	for _, p := range g.Participants {
		if isOwn(p.JID) || isOwn(p.PhoneNumber) || isOwn(p.LID) {
			s.IsAdmin = p.IsAdmin || p.IsSuperAdmin
			break
		}
	}
	return s
}

// NormalizePhone reduces a phone number or user JID to digits with the country code.
// A leading 0 is refused because the country code cannot be guessed.
func NormalizePhone(raw string) (string, bool) {
	raw = strings.TrimSuffix(strings.TrimSpace(raw), "@"+types.DefaultUserServer)
	digits := strings.NewReplacer(" ", "", "-", "", ".", "", "(", "", ")", "").Replace(raw)
	digits = strings.TrimPrefix(digits, "+")
	if len(digits) < 7 || len(digits) > 15 || digits[0] == '0' || strings.Trim(digits, "0123456789") != "" {
		return "", false
	}
	return digits, true
}

type PhoneCheck struct {
	Phone  string  `json:"phone"`
	Exists bool    `json:"exists"`
	JID    *string `json:"jid"` // nil when the number is not on WhatsApp
}

// MatchPhones pairs normalized numbers with WhatsApp's answers, which come in any order
// and leave out numbers it does not know.
func MatchPhones(phones []string, answers []types.IsOnWhatsAppResponse) []PhoneCheck {
	found := make(map[string]string, len(answers))
	for _, a := range answers {
		if !a.IsIn {
			continue
		}
		jid := a.PhoneNumber
		if jid.IsEmpty() {
			jid = a.JID
		}
		found[strings.TrimPrefix(a.Query, "+")] = jid.ToNonAD().String()
	}
	out := make([]PhoneCheck, len(phones))
	for i, p := range phones {
		out[i].Phone = p
		if jid, ok := found[p]; ok {
			out[i].Exists, out[i].JID = true, &jid
		}
	}
	return out
}
