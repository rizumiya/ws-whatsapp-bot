package handlers

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"

	"github.com/gofiber/fiber/v2"
	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"

	"golang-whatsapp-bot/internal/database"
	"golang-whatsapp-bot/internal/whatsapp"
)

const maxRemoteMediaBytes = 20 * 1024 * 1024 // 20 MB

var mediaHTTPClient = &http.Client{
	Timeout: 15 * time.Second,
	Transport: &http.Transport{
		DialContext: (&net.Dialer{
			Timeout: 10 * time.Second,
			// Control runs after DNS resolution, right before connecting, so redirects
			// and DNS rebinding cannot reach private addresses.
			Control: func(network, address string, _ syscall.RawConn) error {
				host, _, err := net.SplitHostPort(address)
				if err != nil {
					return err
				}
				if isPrivateIP(net.ParseIP(host)) {
					return errors.New("connection to private or reserved address blocked")
				}
				return nil
			},
		}).DialContext,
	},
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
			return errors.New("redirect to unsupported scheme blocked")
		}
		return nil
	},
}

// sendAndLog sends a message and records it in message_logs.
func sendAndLog(session *whatsapp.ClientSession, sessionID string, to types.JID, msg *waProto.Message, extra ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
	resp, err := session.Client.SendMessage(context.Background(), to, msg, extra...)
	if err == nil && resp.ID != "" {
		database.LogMessage(sessionID, resp.ID, to.String(), true, "SENT")
	}
	return resp, err
}

// simulateTyping mimics human typing; failures are ignored.
func simulateTyping(client *whatsmeow.Client, to types.JID) {
	_ = client.SendChatPresence(context.Background(), to, types.ChatPresenceComposing, types.ChatPresenceMediaText)
	time.Sleep(700 * time.Millisecond)
	_ = client.SendChatPresence(context.Background(), to, types.ChatPresencePaused, types.ChatPresenceMediaText)
}

func isPrivateIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	if ip4 := ip.To4(); ip4 != nil {
		// CGNAT 100.64.0.0/10
		if ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 {
			return true
		}
	}
	return false
}

func validateExternalMediaURL(rawURL string) (string, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return "", errors.New("only http and https media URLs are allowed")
	}
	host := parsed.Hostname()
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return "", errors.New("fetching media from local or internal hostnames is not allowed")
	}
	if ip := net.ParseIP(host); ip != nil {
		if isPrivateIP(ip) {
			return "", errors.New("fetching media from private or loopback IP addresses is not allowed")
		}
		return parsed.String(), nil
	}
	ips, err := net.LookupIP(host)
	if err != nil || len(ips) == 0 {
		return "", errors.New("failed to resolve media URL hostname")
	}
	for _, ip := range ips {
		if isPrivateIP(ip) {
			return "", errors.New("media URL resolves to a private or disallowed IP address")
		}
	}
	return parsed.String(), nil
}

func parseJID(arg string) (types.JID, bool) {
	if arg == "" {
		return types.EmptyJID, false
	}
	if !strings.Contains(arg, "@") {
		arg += "@s.whatsapp.net"
	}
	recipient, err := types.ParseJID(arg)
	if err != nil {
		return types.EmptyJID, false
	}
	if recipient.User == "" {
		return types.EmptyJID, false
	}
	return recipient, true
}

// messageAuthor finds the author of messageID. field is the request field that
// carried sender, used in error messages.
func messageAuthor(session *whatsapp.ClientSession, sessionID, messageID, sender, field string, chat types.JID) (types.JID, error) {
	var senderJID types.JID
	if sender != "" {
		parsed, ok := parseJID(sender)
		if !ok {
			return types.EmptyJID, fmt.Errorf("Invalid %s JID", field)
		}
		senderJID = parsed
	}
	var own types.JID
	if session.Client.Store.ID != nil {
		own = *session.Client.Store.ID
	}
	sentByUs := sender == "" && database.IsOwnMessage(sessionID, messageID)
	author, ok := whatsapp.ResolveMessageAuthor(chat, senderJID, own, sentByUs)
	if !ok {
		return types.EmptyJID, fmt.Errorf("%s is required for group messages not sent through this API", field)
	}
	return author, nil
}

func getContextInfo(session *whatsapp.ClientSession, sessionID, quotedMessageId, quotedSender string, chat types.JID) (*waProto.ContextInfo, error) {
	if quotedMessageId == "" {
		return nil, nil
	}
	author, err := messageAuthor(session, sessionID, quotedMessageId, quotedSender, "quotedSender", chat)
	if err != nil {
		return nil, err
	}
	return &waProto.ContextInfo{
		StanzaID:      proto.String(quotedMessageId),
		Participant:   proto.String(author.String()),
		QuotedMessage: &waProto.Message{Conversation: proto.String("")},
	}, nil
}

type TextMsgReq struct {
	To              string `json:"to"`
	Text            string `json:"text"`
	MessageID       string `json:"messageId"` // chosen by the caller, see message_id.go
	QuotedMessageId string `json:"quotedMessageId"`
	QuotedSender    string `json:"quotedSender"` // author of the quoted message
}

func SendText(c *fiber.Ctx) error {
	sessionID := c.Params("sessionId")
	session, ok := whatsapp.Manager.GetSession(sessionID)
	active := ok && session.Client.IsLoggedIn()

	var req TextMsgReq
	parseErr := c.BodyParser(&req)
	if !active && req.MessageID == "" {
		return c.Status(404).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Session not active or not logged in"}})
	}
	if parseErr != nil || req.To == "" || req.Text == "" {
		return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Invalid request"}})
	}

	jid, ok := parseJID(req.To)
	if !ok {
		return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Invalid JID"}})
	}

	var print string
	if req.MessageID != "" {
		if !messageIDPattern.MatchString(req.MessageID) {
			return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"code": "VALIDATION_ERROR", "message": invalidMessageID}})
		}
		content := req
		content.To, content.MessageID = "", ""
		print = fingerprint("text", jid.String(), content)
		// Before the session check, because the answer may be needed after a logout too.
		if handled, err := replayDirect(c, sessionID, req.MessageID, print); handled {
			return err
		}
		if !active {
			return c.Status(404).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Session not active or not logged in"}})
		}
	}

	ctxInfo, err := getContextInfo(session, sessionID, req.QuotedMessageId, req.QuotedSender, jid)
	if err != nil {
		return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": err.Error()}})
	}

	msg := &waProto.Message{
		ExtendedTextMessage: &waProto.ExtendedTextMessage{
			Text:        proto.String(req.Text),
			ContextInfo: ctxInfo,
		},
	}

	var resp whatsmeow.SendResponse
	send := func(extra ...whatsmeow.SendRequestExtra) error {
		simulateTyping(session.Client, jid)
		resp, err = sendAndLog(session, sessionID, jid, msg, extra...)
		return err
	}
	if req.MessageID == "" {
		err = send()
	} else {
		err = sendReserved(sessionID, req.MessageID, jid.String(), print, func() error {
			return send(whatsmeow.SendRequestExtra{ID: req.MessageID})
		})
		if errors.Is(err, database.ErrDuplicateMessage) { // the same request at the same time
			if handled, err := replayDirect(c, sessionID, req.MessageID, print); handled {
				return err
			}
		}
	}
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": fmt.Sprintf("Failed to send text: %v", err)}})
	}

	return c.JSON(fiber.Map{
		"success": true,
		"data": fiber.Map{
			"messageId": resp.ID,
		},
	})
}

type MediaMsgReq struct {
	To              string `json:"to"`
	Type            string `json:"type"`      // image, video, audio, document, sticker
	MessageID       string `json:"messageId"` // chosen by the caller, see message_id.go
	URL             string `json:"url"`
	Base64          string `json:"base64"`
	Caption         string `json:"caption"`
	FileName        string `json:"fileName"`
	Mimetype        string `json:"mimetype"`
	Ptt             bool   `json:"ptt"`
	QuotedMessageId string `json:"quotedMessageId"`
	QuotedSender    string `json:"quotedSender"` // author of the quoted message
}

var mediaTypes = map[string]whatsmeow.MediaType{
	"image":    whatsmeow.MediaImage,
	"sticker":  whatsmeow.MediaImage,
	"video":    whatsmeow.MediaVideo,
	"audio":    whatsmeow.MediaAudio,
	"document": whatsmeow.MediaDocument,
}

func SendMedia(c *fiber.Ctx) error {
	sessionID := c.Params("sessionId")
	session, ok := whatsapp.Manager.GetSession(sessionID)
	active := ok && session.Client.IsLoggedIn()

	var req MediaMsgReq
	parseErr := c.BodyParser(&req)
	if !active && req.MessageID == "" {
		return c.Status(404).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Session not active or not logged in"}})
	}
	if parseErr != nil || req.To == "" || req.Type == "" {
		return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Invalid request"}})
	}
	if _, ok := mediaTypes[req.Type]; !ok {
		return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"code": "VALIDATION_ERROR", "message": "type must be image, video, audio, document or sticker"}})
	}

	jid, ok := parseJID(req.To)
	if !ok {
		return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Invalid JID"}})
	}

	var print string
	if req.MessageID != "" {
		if !messageIDPattern.MatchString(req.MessageID) {
			return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"code": "VALIDATION_ERROR", "message": invalidMessageID}})
		}
		content := req
		content.To, content.MessageID = "", ""
		print = fingerprint("media", jid.String(), content)
		// Before the session check, because the answer may be needed after a logout too.
		if handled, err := replayDirect(c, sessionID, req.MessageID, print); handled {
			return err
		}
		if !active {
			return c.Status(404).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Session not active or not logged in"}})
		}
	}

	ctxInfo, err := getContextInfo(session, sessionID, req.QuotedMessageId, req.QuotedSender, jid)
	if err != nil {
		return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": err.Error()}})
	}

	var resp whatsmeow.SendResponse
	send := func(extra ...whatsmeow.SendRequestExtra) error {
		msg, mediaErr := buildMediaMessage(session.Client, &req, ctxInfo)
		if mediaErr != nil {
			return mediaErr
		}
		resp, err = sendAndLog(session, sessionID, jid, msg, extra...)
		return err
	}
	if req.MessageID == "" {
		err = send()
	} else {
		err = sendReserved(sessionID, req.MessageID, jid.String(), print, func() error {
			return send(whatsmeow.SendRequestExtra{ID: req.MessageID})
		})
		if errors.Is(err, database.ErrDuplicateMessage) { // the same request at the same time
			if handled, err := replayDirect(c, sessionID, req.MessageID, print); handled {
				return err
			}
		}
	}
	var mediaErr *mediaError
	if errors.As(err, &mediaErr) {
		return c.Status(mediaErr.status).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": mediaErr.message}})
	}
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": fmt.Sprintf("Failed to send media: %v", err)}})
	}

	return c.JSON(fiber.Map{
		"success": true,
		"data": fiber.Map{
			"messageId": resp.ID,
		},
	})
}

type mediaError struct {
	status  int
	message string
}

// buildMediaMessage fetches or decodes the file, uploads it to WhatsApp and wraps it in a
// message. req.Type must be a key of mediaTypes.
func buildMediaMessage(client *whatsmeow.Client, req *MediaMsgReq, ctxInfo *waProto.ContextInfo) (*waProto.Message, *mediaError) {
	var mediaData []byte
	var err error
	if req.Base64 != "" {
		b64 := req.Base64
		// strip data:image/png;base64, prefix if present
		if strings.Contains(b64, "base64,") {
			parts := strings.SplitN(b64, "base64,", 2)
			b64 = parts[1]
		}
		mediaData, err = base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return nil, &mediaError{400, "Invalid base64 string"}
		}
	} else if req.URL != "" {
		safeURL, urlErr := validateExternalMediaURL(req.URL)
		if urlErr != nil {
			return nil, &mediaError{400, urlErr.Error()}
		}
		resp, err := mediaHTTPClient.Get(safeURL)
		if err != nil || resp.StatusCode != 200 {
			if resp != nil {
				_ = resp.Body.Close()
			}
			return nil, &mediaError{400, "Failed to fetch media from URL"}
		}
		defer resp.Body.Close()

		if resp.ContentLength > maxRemoteMediaBytes {
			return nil, &mediaError{413, "Remote media exceeds 20 MB limit"}
		}

		limitedReader := io.LimitReader(resp.Body, maxRemoteMediaBytes+1)
		mediaData, err = io.ReadAll(limitedReader)
		if err != nil {
			return nil, &mediaError{500, "Failed to read media body"}
		}
		if len(mediaData) > maxRemoteMediaBytes {
			return nil, &mediaError{413, "Remote media exceeds 20 MB limit"}
		}
		if req.Mimetype == "" {
			req.Mimetype = resp.Header.Get("Content-Type")
		}
	} else {
		return nil, &mediaError{400, "Must provide url or base64"}
	}

	if req.Mimetype == "" {
		req.Mimetype = http.DetectContentType(mediaData)
	}

	uploaded, err := client.Upload(context.Background(), mediaData, mediaTypes[req.Type])
	if err != nil {
		return nil, &mediaError{500, fmt.Sprintf("Failed to upload media: %v", err)}
	}

	msg := &waProto.Message{}

	switch req.Type {
	case "image":
		msg.ImageMessage = &waProto.ImageMessage{
			Caption:       proto.String(req.Caption),
			Mimetype:      proto.String(req.Mimetype),
			URL:           &uploaded.URL,
			DirectPath:    &uploaded.DirectPath,
			MediaKey:      uploaded.MediaKey,
			FileEncSHA256: uploaded.FileEncSHA256,
			FileSHA256:    uploaded.FileSHA256,
			FileLength:    proto.Uint64(uint64(len(mediaData))),
			ContextInfo:   ctxInfo,
		}
	case "video":
		msg.VideoMessage = &waProto.VideoMessage{
			Caption:       proto.String(req.Caption),
			Mimetype:      proto.String(req.Mimetype),
			URL:           &uploaded.URL,
			DirectPath:    &uploaded.DirectPath,
			MediaKey:      uploaded.MediaKey,
			FileEncSHA256: uploaded.FileEncSHA256,
			FileSHA256:    uploaded.FileSHA256,
			FileLength:    proto.Uint64(uint64(len(mediaData))),
			ContextInfo:   ctxInfo,
		}
	case "audio":
		msg.AudioMessage = &waProto.AudioMessage{
			PTT:           proto.Bool(req.Ptt),
			Mimetype:      proto.String(req.Mimetype),
			URL:           &uploaded.URL,
			DirectPath:    &uploaded.DirectPath,
			MediaKey:      uploaded.MediaKey,
			FileEncSHA256: uploaded.FileEncSHA256,
			FileSHA256:    uploaded.FileSHA256,
			FileLength:    proto.Uint64(uint64(len(mediaData))),
			ContextInfo:   ctxInfo,
		}
	case "document":
		msg.DocumentMessage = &waProto.DocumentMessage{
			Title:         proto.String(req.FileName),
			FileName:      proto.String(req.FileName),
			Mimetype:      proto.String(req.Mimetype),
			URL:           &uploaded.URL,
			DirectPath:    &uploaded.DirectPath,
			MediaKey:      uploaded.MediaKey,
			FileEncSHA256: uploaded.FileEncSHA256,
			FileSHA256:    uploaded.FileSHA256,
			FileLength:    proto.Uint64(uint64(len(mediaData))),
			ContextInfo:   ctxInfo,
		}
	case "sticker":
		msg.StickerMessage = &waProto.StickerMessage{
			Mimetype:      proto.String(req.Mimetype),
			URL:           &uploaded.URL,
			DirectPath:    &uploaded.DirectPath,
			MediaKey:      uploaded.MediaKey,
			FileEncSHA256: uploaded.FileEncSHA256,
			FileSHA256:    uploaded.FileSHA256,
			FileLength:    proto.Uint64(uint64(len(mediaData))),
			ContextInfo:   ctxInfo,
		}
	}
	return msg, nil
}

type LocationMsgReq struct {
	To        string  `json:"to"`
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
	Name      string  `json:"name"`
	Address   string  `json:"address"`
}

func SendLocation(c *fiber.Ctx) error {
	sessionID := c.Params("sessionId")
	session, ok := whatsapp.Manager.GetSession(sessionID)
	if !ok || !session.Client.IsLoggedIn() {
		return c.Status(404).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Session not active or not logged in"}})
	}

	var req LocationMsgReq
	if err := c.BodyParser(&req); err != nil || req.To == "" || req.Latitude == 0 || req.Longitude == 0 {
		return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Invalid request"}})
	}

	jid, ok := parseJID(req.To)
	if !ok {
		return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Invalid JID"}})
	}

	msg := &waProto.Message{
		LocationMessage: &waProto.LocationMessage{
			DegreesLatitude:  proto.Float64(req.Latitude),
			DegreesLongitude: proto.Float64(req.Longitude),
			Name:             proto.String(req.Name),
			Address:          proto.String(req.Address),
		},
	}

	resp, err := sendAndLog(session, sessionID, jid, msg)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": fmt.Sprintf("Failed to send location: %v", err)}})
	}

	return c.JSON(fiber.Map{
		"success": true,
		"data": fiber.Map{
			"messageId": resp.ID,
		},
	})
}

type ReactMsgReq struct {
	To        string `json:"to"`
	MessageId string `json:"messageId"`
	Emoji     string `json:"emoji"`
	Sender    string `json:"sender"` // author of the message being reacted to
}

func SendReaction(c *fiber.Ctx) error {
	sessionID := c.Params("sessionId")
	session, ok := whatsapp.Manager.GetSession(sessionID)
	if !ok || !session.Client.IsLoggedIn() {
		return c.Status(404).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Session not active or not logged in"}})
	}

	var req ReactMsgReq
	if err := c.BodyParser(&req); err != nil || req.To == "" || req.MessageId == "" {
		return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Invalid request"}})
	}

	jid, ok := parseJID(req.To)
	if !ok {
		return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Invalid JID"}})
	}

	author, err := messageAuthor(session, sessionID, req.MessageId, req.Sender, "sender", jid)
	if err != nil {
		return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": err.Error()}})
	}

	_, err = session.Client.SendMessage(context.Background(), jid, session.Client.BuildReaction(jid, author, req.MessageId, req.Emoji))
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": fmt.Sprintf("Failed to react: %v", err)}})
	}

	return c.JSON(fiber.Map{
		"success": true,
	})
}

type RevokeMsgReq struct {
	To        string `json:"to"`
	MessageId string `json:"messageId"`
}

func RevokeMessage(c *fiber.Ctx) error {
	sessionID := c.Params("sessionId")
	session, ok := whatsapp.Manager.GetSession(sessionID)
	if !ok || !session.Client.IsLoggedIn() {
		return c.Status(404).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Session not active or not logged in"}})
	}

	var req RevokeMsgReq
	if err := c.BodyParser(&req); err != nil || req.To == "" || req.MessageId == "" {
		return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Invalid request"}})
	}

	jid, ok := parseJID(req.To)
	if !ok {
		return c.Status(400).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Invalid JID"}})
	}

	_, err := session.Client.SendMessage(context.Background(), jid, session.Client.BuildRevoke(jid, types.EmptyJID, req.MessageId))
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": fmt.Sprintf("Failed to revoke: %v", err)}})
	}

	return c.JSON(fiber.Map{
		"success": true,
	})
}

func DownloadMedia(c *fiber.Ctx) error {
	sessionID := c.Params("sessionId")
	messageID := c.Params("messageId")

	session, ok := whatsapp.Manager.GetSession(sessionID)
	if !ok || !session.Client.IsLoggedIn() {
		return c.Status(404).JSON(fiber.Map{"success": false, "error": fiber.Map{"message": "Session not active or not logged in"}})
	}

	cached, found := whatsapp.Manager.GetCachedMedia(sessionID, messageID)
	if !found || cached.Message == nil {
		return c.Status(404).JSON(fiber.Map{
			"success": false,
			"error": fiber.Map{
				"code":    "NOT_FOUND",
				"message": "Message media not found in cache. Media messages are only cached for 24 hours.",
			},
		})
	}

	data, err := session.Client.DownloadAny(context.Background(), cached.Message)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{
			"success": false,
			"error":   fiber.Map{"message": fmt.Sprintf("Failed to download media: %v", err)},
		})
	}

	mimetype := cached.Mimetype
	if mimetype == "" {
		mimetype = "application/octet-stream"
	}

	c.Set("Content-Type", mimetype)
	return c.Send(data)
}
