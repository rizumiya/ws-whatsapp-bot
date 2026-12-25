package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/gofiber/fiber/v2"
	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"

	"golang-whatsapp-bot/internal/database"
	"golang-whatsapp-bot/internal/whatsapp"
)

const (
	maxBatchMessages = 1000
	// At the default pace this takes about 14 hours, well before queued messages expire.
	maxPendingMessages = 5000
)

var sendDelayMin, sendDelayMax time.Duration // set by NewSendWorker

// QueueItem is either a text message (text) or a media message (type and url). Base64 is
// not supported because the files would have to be stored in the database.
type QueueItem struct {
	To       string `json:"to"`
	Text     string `json:"text,omitempty"`
	Type     string `json:"type,omitempty"`
	URL      string `json:"url,omitempty"`
	Caption  string `json:"caption,omitempty"`
	FileName string `json:"fileName,omitempty"`
	Mimetype string `json:"mimetype,omitempty"`
	Ptt      bool   `json:"ptt,omitempty"`

	MessageID string `json:"messageId,omitempty"` // chosen by the caller, see message_id.go
}

type QueueReq struct {
	Messages []QueueItem `json:"messages"`
}

func (it QueueItem) validate() error {
	if _, ok := parseJID(it.To); !ok {
		return errors.New("invalid or missing to")
	}
	if it.MessageID != "" && !messageIDPattern.MatchString(it.MessageID) {
		return errors.New(invalidMessageID)
	}
	if it.Type == "" {
		if it.Text == "" {
			return errors.New("needs text, or type and url")
		}
		if it.URL != "" {
			return errors.New("url needs type")
		}
		return nil
	}
	if _, ok := mediaTypes[it.Type]; !ok {
		return errors.New("type must be image, video, audio, document or sticker")
	}
	if it.Text != "" {
		return errors.New("use caption instead of text for media")
	}
	if !validWebhookURL(it.URL) {
		return errors.New("media needs a valid http or https url")
	}
	return nil
}

// NewSendWorker builds the worker that sends what QueueMessages stores, with a random
// pause of minSeconds to maxSeconds between messages.
func NewSendWorker(minSeconds, maxSeconds int) *whatsapp.SendWorker {
	sendDelayMin = time.Duration(minSeconds) * time.Second
	sendDelayMax = time.Duration(max(minSeconds, maxSeconds)) * time.Second
	return &whatsapp.SendWorker{
		Store: database.SendQueue{},
		Ready: func(sessionID string) bool {
			session, ok := whatsapp.Manager.GetSession(sessionID)
			return ok && session.Client.IsConnected() && session.Client.IsLoggedIn()
		},
		Send:     sendQueued,
		MinDelay: sendDelayMin,
		MaxDelay: sendDelayMax,
		Poll:     time.Second,
	}
}

func sendQueued(m database.QueuedMessage) error {
	session, ok := whatsapp.Manager.GetSession(m.SessionID)
	if !ok {
		return whatsapp.ErrNotSent
	}
	var item QueueItem
	if err := json.Unmarshal(m.Payload, &item); err != nil {
		return err
	}
	jid, ok := parseJID(item.To)
	if !ok {
		return errors.New("invalid recipient")
	}

	var msg *waProto.Message
	if item.Type != "" {
		var apiErr *mediaError
		msg, apiErr = buildMediaMessage(session.Client, &MediaMsgReq{
			Type: item.Type, URL: item.URL, Caption: item.Caption,
			FileName: item.FileName, Mimetype: item.Mimetype, Ptt: item.Ptt,
		}, nil)
		if apiErr != nil {
			if !session.Client.IsLoggedIn() {
				return whatsapp.ErrNotSent
			}
			return errors.New(apiErr.message)
		}
	} else {
		msg = &waProto.Message{ExtendedTextMessage: &waProto.ExtendedTextMessage{Text: proto.String(item.Text)}}
		simulateTyping(session.Client, jid)
	}

	_, err := sendAndLog(session, m.SessionID, jid, msg, whatsmeow.SendRequestExtra{ID: m.MessageID})
	if errors.Is(err, whatsmeow.ErrNotConnected) || errors.Is(err, whatsmeow.ErrNotLoggedIn) {
		return whatsapp.ErrNotSent
	}
	return err
}

// QueueMessages stores messages to be sent one by one with a pause in between.
func QueueMessages(c *fiber.Ctx) error {
	sessionID := c.Params("sessionId")
	session, ok := whatsapp.Manager.GetSession(sessionID)
	// A short disconnection is fine: the queue waits for the session to come back.
	active := ok && session.Client.Store.ID != nil

	var req QueueReq
	parseErr := c.BodyParser(&req)
	// A repeated request is answered even after a logout.
	if !active && !slices.ContainsFunc(req.Messages, func(it QueueItem) bool { return it.MessageID != "" }) {
		return c.Status(404).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Session not active or not logged in"}})
	}
	if parseErr != nil || len(req.Messages) == 0 {
		return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Invalid request"}})
	}
	if len(req.Messages) > maxBatchMessages {
		return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"code": "VALIDATION_ERROR", "message": fmt.Sprintf("At most %d messages per request", maxBatchMessages)}})
	}

	messages := make([]database.QueuedMessage, len(req.Messages))
	result := make([]fiber.Map, len(req.Messages))
	chosen := make(map[string]bool)
	for i, item := range req.Messages {
		if err := item.validate(); err != nil {
			return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"code": "VALIDATION_ERROR", "message": fmt.Sprintf("Message at index %d: %v", i, err)}})
		}
		jid, _ := parseJID(item.To)
		id, print := item.MessageID, ""
		if id != "" {
			if chosen[id] {
				return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"code": "VALIDATION_ERROR", "message": fmt.Sprintf("Message at index %d: messageId is used twice in this request", i)}})
			}
			chosen[id] = true
			content := item
			content.To, content.MessageID = "", ""
			print = fingerprint("queue", jid.String(), content)
		} else if active {
			id = session.Client.GenerateMessageID()
		}
		payload, err := json.Marshal(item)
		if err != nil {
			return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Invalid request"}})
		}
		messages[i] = database.QueuedMessage{MessageID: id, Recipient: jid.String(), Payload: payload, Fingerprint: print}
		result[i] = fiber.Map{"to": jid.String(), "messageId": id}
	}

	if handled, err := answerReplay(c, sessionID, messages); handled {
		return err
	}
	if !active {
		return c.Status(404).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Session not active or not logged in"}})
	}

	waiting, err := database.CountPendingMessages(sessionID)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Failed to queue messages"}})
	}
	if waiting+len(messages) > maxPendingMessages {
		return c.Status(429).JSON(fiber.Map{"success": false, "error": fiber.Map{"code": "QUEUE_FULL", "message": fmt.Sprintf("Queue is full, %d of %d messages are still waiting", waiting, maxPendingMessages)}})
	}

	batchID := GenerateAPIKey()[:16]
	if err := database.EnqueueMessages(sessionID, batchID, messages); errors.Is(err, database.ErrDuplicateMessage) {
		// The same request arrived twice at the same time and the other one was first.
		if handled, err := answerReplay(c, sessionID, messages); handled {
			return err
		}
		return conflict(c)
	} else if err != nil {
		return c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Failed to queue messages"}})
	}
	pause := (sendDelayMin + sendDelayMax) / 2
	return c.Status(202).JSON(fiber.Map{
		"success": true,
		"data": fiber.Map{
			"batchId":          batchID,
			"total":            len(messages),
			"estimatedSeconds": int((time.Duration(waiting+len(messages)) * pause).Seconds()),
			"messages":         result,
		},
	})
}

// answerReplay answers a repeated queue request with the batch it created the first time.
// handled is false if the request is new.
func answerReplay(c *fiber.Ctx, sessionID string, messages []database.QueuedMessage) (handled bool, err error) {
	known, err := replayQueue(sessionID, messages)
	if errors.Is(err, database.ErrDuplicateMessage) {
		return true, conflict(c)
	} else if err != nil {
		return true, c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Failed to queue messages"}})
	} else if known == nil {
		return false, nil
	}
	result := make([]fiber.Map, len(known))
	for i, m := range known {
		result[i] = fiber.Map{"to": m.Recipient, "messageId": m.MessageID, "status": m.Status}
		if m.Error != "" {
			result[i]["error"] = m.Error
		}
	}
	return true, c.Status(202).JSON(fiber.Map{
		"success": true,
		"data": fiber.Map{
			"batchId":          known[0].BatchID,
			"total":            len(known),
			"estimatedSeconds": 0,
			"messages":         result,
			"duplicate":        true,
		},
	})
}

func ListQueue(c *fiber.Ctx) error {
	batches, err := database.ListSendBatches(c.Params("sessionId"), "")
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Failed to read queue"}})
	}
	return c.JSON(fiber.Map{"success": true, "data": batches})
}

func GetQueueBatch(c *fiber.Ctx) error {
	sessionID, batchID := c.Params("sessionId"), c.Params("batchId")
	batches, err := database.ListSendBatches(sessionID, batchID)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Failed to read queue"}})
	}
	if len(batches) == 0 {
		return c.Status(404).JSON(fiber.Map{"success": false, "error": fiber.Map{"code": "NOT_FOUND", "message": "Batch not found"}})
	}
	messages, err := database.ListBatchMessages(sessionID, batchID)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Failed to read queue"}})
	}
	return c.JSON(fiber.Map{"success": true, "data": struct {
		database.SendBatch
		Messages []database.SendBatchMessage `json:"messages"`
	}{batches[0], messages}})
}

func CancelQueueBatch(c *fiber.Ctx) error {
	sessionID, batchID := c.Params("sessionId"), c.Params("batchId")
	batches, err := database.ListSendBatches(sessionID, batchID)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Failed to cancel batch"}})
	}
	if len(batches) == 0 {
		return c.Status(404).JSON(fiber.Map{"success": false, "error": fiber.Map{"code": "NOT_FOUND", "message": "Batch not found"}})
	}
	cancelled, err := database.CancelBatch(sessionID, batchID)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Failed to cancel batch"}})
	}
	return c.JSON(fiber.Map{"success": true, "data": fiber.Map{"batchId": batchID, "cancelled": cancelled}})
}
