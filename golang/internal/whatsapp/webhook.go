package whatsapp

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang-whatsapp-bot/internal/database"
)

const (
	webhookPerSession = 8 // concurrent deliveries, so one dead receiver cannot starve other sessions
	webhookPoll       = 2 * time.Second
	webhookLease      = time.Minute // must exceed the HTTP timeout
	webhookMaxAge     = 24 * time.Hour
)

var (
	webhookHTTPClient = &http.Client{Timeout: 15 * time.Second}
	webhookWake       = make(chan struct{}, 1)
	webhookStop       = make(chan struct{})
	webhookStopOnce   sync.Once
	webhookLoopDone   = make(chan struct{})
	webhookWG         sync.WaitGroup

	// Typing notifications are worthless when late, so they skip the queue.
	presenceSem = make(chan struct{}, 32)
)

// webhookBackoff is the wait before the next try after the given number of attempts.
func webhookBackoff(attempts int) time.Duration {
	steps := []time.Duration{5 * time.Second, 15 * time.Second, 45 * time.Second, 2 * time.Minute, 5 * time.Minute}
	if attempts >= 1 && attempts <= len(steps) {
		return steps[attempts-1]
	}
	return 10 * time.Minute
}

// WebhookEvents are the event types a session can choose from.
var WebhookEvents = []string{"messages.upsert", "message-receipt.update", "presence.update", "call.offer", "connection.update"}

// webhookFor returns the URL that eventType must be sent to, or "" if the session has no
// webhook or did not ask for this event.
func webhookFor(sessionID, eventType string) (string, error) {
	url, events, err := database.GetWebhook(sessionID)
	if err != nil || events != "" && !slices.Contains(strings.Split(events, ","), eventType) {
		return "", err
	}
	return url, nil
}

func dispatchWebhook(sessionID, eventType string, payload interface{}) {
	// On a lookup error the event is still queued; delivery looks the URL up again.
	if url, err := webhookFor(sessionID, eventType); err == nil && url == "" {
		return
	}
	body, err := json.Marshal(payload)
	if err != nil {
		log.Printf("Failed to encode %s for session %s: %v", eventType, sessionID, err)
		return
	}

	if eventType == "presence.update" {
		select {
		case presenceSem <- struct{}{}:
			go func() {
				defer func() { <-presenceSem }()
				if url, err := webhookFor(sessionID, eventType); err == nil && url != "" {
					_, _ = postWebhook(url, sessionID, eventType, "", body)
				}
			}()
		default:
		}
		return
	}

	if err := database.EnqueueWebhook(sessionID, eventType, body); err != nil {
		log.Printf("Failed to queue %s for session %s: %v", eventType, sessionID, err)
		return
	}
	wakeWebhookWorker()
}

func wakeWebhookWorker() {
	select {
	case webhookWake <- struct{}{}:
	default:
	}
}

func postWebhook(url, sessionID, eventType, eventID string, body []byte) (int, error) {
	req, err := http.NewRequest("POST", url, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Session-Id", sessionID)
	req.Header.Set("X-Event-Type", eventType)
	if eventID != "" {
		req.Header.Set("X-Event-Id", eventID)
	}
	resp, err := webhookHTTPClient.Do(req)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

// StartWebhookWorker delivers queued events, including those left from before a restart.
func StartWebhookWorker() {
	go func() {
		defer close(webhookLoopDone)
		ticker := time.NewTicker(webhookPoll)
		defer ticker.Stop()

		var mu sync.Mutex
		inFlight := make(map[string]int)

		for {
			select {
			case <-webhookStop:
				return
			case <-webhookWake:
			case <-ticker.C:
			}

			sessions, err := database.DueWebhookSessions()
			if err != nil {
				log.Printf("Failed to read webhook queue: %v", err)
				continue
			}
			for _, id := range sessions {
				mu.Lock()
				free := webhookPerSession - inFlight[id]
				mu.Unlock()
				if free <= 0 {
					continue
				}
				events, err := database.ClaimWebhooks(id, free, webhookLease)
				if err != nil {
					log.Printf("Failed to claim webhooks for session %s: %v", id, err)
					continue
				}
				mu.Lock()
				inFlight[id] += len(events)
				mu.Unlock()
				for _, ev := range events {
					webhookWG.Add(1)
					go func() {
						defer webhookWG.Done()
						deliverWebhook(ev)
						mu.Lock()
						if inFlight[ev.SessionID]--; inFlight[ev.SessionID] == 0 {
							delete(inFlight, ev.SessionID)
						}
						mu.Unlock()
						wakeWebhookWorker()
					}()
				}
			}
		}
	}()
}

// StopWebhookWorker stops taking events and waits for deliveries in progress. Whatever is
// unfinished after the timeout stays queued.
func StopWebhookWorker(timeout time.Duration) {
	webhookStopOnce.Do(func() { close(webhookStop) })
	done := make(chan struct{})
	go func() {
		<-webhookLoopDone
		webhookWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

func deliverWebhook(ev database.QueuedWebhook) {
	url, err := webhookFor(ev.SessionID, ev.EventType)
	if err != nil {
		database.RetryWebhookAfter(ev.ID, webhookBackoff(ev.Attempts))
		return
	}
	if url == "" { // webhook or this event was turned off
		database.DeleteWebhook(ev.ID)
		return
	}

	code, err := postWebhook(url, ev.SessionID, ev.EventType, strconv.FormatInt(ev.ID, 10), ev.Payload)
	var status *int
	if err == nil {
		status = &code
	}
	if err == nil && code >= 200 && code < 300 {
		database.DeleteWebhook(ev.ID)
		database.LogWebhook(ev.SessionID, ev.EventType, ev.Payload, status, ev.Attempts-1, "DELIVERED")
		return
	}
	if ev.Age >= webhookMaxAge {
		log.Printf("Giving up on webhook %d (%s, session %s) after %d attempts", ev.ID, ev.EventType, ev.SessionID, ev.Attempts)
		database.DeleteWebhook(ev.ID)
		database.LogWebhook(ev.SessionID, ev.EventType, ev.Payload, status, ev.Attempts-1, "FAILED")
		return
	}
	if ev.Attempts == 1 {
		// The error text is left out because it contains the URL, which may hold a secret token.
		log.Printf("Webhook %d (%s, session %s) failed with status %d, will retry", ev.ID, ev.EventType, ev.SessionID, code)
	}
	database.RetryWebhookAfter(ev.ID, webhookBackoff(ev.Attempts))
}
