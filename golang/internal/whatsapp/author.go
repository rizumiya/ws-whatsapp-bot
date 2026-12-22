package whatsapp

import "go.mau.fi/whatsmeow/types"

// ResolveMessageAuthor works out who wrote the message being reacted to or quoted.
// Order: explicit sender, a message this session sent, then the other party of a
// private chat. It returns false for groups when the author cannot be known.
func ResolveMessageAuthor(chat, sender, own types.JID, sentByUs bool) (types.JID, bool) {
	switch {
	case !sender.IsEmpty():
		return sender.ToNonAD(), true
	case sentByUs:
		return own.ToNonAD(), true
	case chat.Server == types.DefaultUserServer || chat.Server == types.HiddenUserServer:
		return chat.ToNonAD(), true
	}
	return types.EmptyJID, false
}
