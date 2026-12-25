package handlers

import (
	"testing"

	"go.mau.fi/whatsmeow/types"

	"golang-whatsapp-bot/internal/whatsapp"
)

// StubSessionStart replaces the connection to WhatsApp for the duration of a test.
func StubSessionStart(t *testing.T, start func(sessionID string)) {
	old := initSession
	initSession = func(id string) (*whatsapp.ClientSession, error) { start(id); return nil, nil }
	t.Cleanup(func() { initSession = old })
}

// SendReservedText goes through sendReserved like SendText does, with a fake send.
func SendReservedText(sessionID, messageID, phone, text string, send func() error) error {
	to := types.NewJID(phone, types.DefaultUserServer).String()
	return sendReserved(sessionID, messageID, to, fingerprint("text", to, TextMsgReq{Text: text}), send)
}
