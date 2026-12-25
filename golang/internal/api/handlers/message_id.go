package handlers

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"

	"github.com/gofiber/fiber/v2"
	"go.mau.fi/whatsmeow"

	"golang-whatsapp-bot/internal/database"
)

// Callers may choose the ID of a message so that a request whose response was lost can be
// repeated safely: a known ID is never sent again, only its status is returned.

// The form that WhatsApp Web itself uses, so chosen IDs do not stand out.
var messageIDPattern = regexp.MustCompile(`^3EB0[0-9A-F]{18}$`)

const (
	invalidMessageID  = "messageId must be 3EB0 followed by 18 upper-case hex digits"
	messageIDConflict = "messageId was already used for a different message"
)

// fingerprint identifies the content of a message, to tell a repeated request from an ID
// that is reused by mistake.
func fingerprint(kind, recipient string, content any) string {
	b, _ := json.Marshal([]any{kind, recipient, content})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func conflict(c *fiber.Ctx) error {
	return c.Status(409).JSON(fiber.Map{"success": false, "error": fiber.Map{"code": "MESSAGE_ID_CONFLICT", "message": messageIDConflict}})
}

// replayDirect answers a request whose message ID is known. handled is false if the ID is new.
func replayDirect(c *fiber.Ctx, sessionID, messageID, print string) (handled bool, err error) {
	known, err := database.FindClientMessages(sessionID, []string{messageID})
	if err != nil {
		return true, c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Failed to look up messageId"}})
	}
	m, ok := known[messageID]
	if !ok {
		return false, nil
	}
	if m.Fingerprint != print {
		return true, conflict(c)
	}
	status := 200
	switch m.Status {
	case "FAILED": // the same outcome as the first time, not a success
		return true, c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"code": "SEND_FAILED", "message": "Failed to send message: " + m.Error}})
	case "SENDING":
		status = 202
	}
	return true, c.Status(status).JSON(fiber.Map{
		"success": true,
		"data":    fiber.Map{"messageId": m.MessageID, "status": m.Status, "duplicate": true},
	})
}

// sendReserved calls send at most once per message ID. It returns
// database.ErrDuplicateMessage without sending if the ID is taken.
func sendReserved(sessionID, messageID, recipient, print string, send func() error) error {
	row, err := database.ReserveMessage(sessionID, messageID, recipient, print)
	if err != nil {
		return err
	}
	err = send()

	var before *mediaError
	switch {
	case err == nil:
		err2 := database.SendQueue{}.SetStatus(row, "SENT", "")
		logStoreError(messageID, err2)
	case errors.As(err, &before), errors.Is(err, whatsmeow.ErrNotConnected), errors.Is(err, whatsmeow.ErrNotLoggedIn):
		// Nothing was sent, so the caller may try again with the same ID.
		logStoreError(messageID, database.ReleaseMessage(row))
	default:
		logStoreError(messageID, database.SendQueue{}.SetStatus(row, "FAILED", err.Error()))
	}
	return err
}

func logStoreError(messageID string, err error) {
	if err != nil {
		log.Printf("Failed to record the result of message %s: %v", messageID, err)
	}
}

// replayQueue finds the batch of a repeated queue request. It returns nil if all IDs are
// new and database.ErrDuplicateMessage if they do not match one earlier request.
func replayQueue(sessionID string, messages []database.QueuedMessage) ([]database.ClientMessage, error) {
	var ids []string
	for _, m := range messages {
		if m.Fingerprint != "" {
			ids = append(ids, m.MessageID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	known, err := database.FindClientMessages(sessionID, ids)
	if err != nil || len(known) == 0 {
		return nil, err
	}
	out := make([]database.ClientMessage, len(messages))
	for i, m := range messages {
		k, ok := known[m.MessageID]
		if !ok || k.Fingerprint != m.Fingerprint || k.BatchID != known[messages[0].MessageID].BatchID {
			return nil, database.ErrDuplicateMessage
		}
		out[i] = k
	}
	return out, nil
}

func (e *mediaError) Error() string { return fmt.Sprintf("%s (%d)", e.message, e.status) }
