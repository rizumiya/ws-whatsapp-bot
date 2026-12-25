package handlers_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"

	"golang-whatsapp-bot/config"
	"golang-whatsapp-bot/internal/api/handlers"
	"golang-whatsapp-bot/internal/api/middlewares"
	"golang-whatsapp-bot/internal/api/routes"
	"golang-whatsapp-bot/internal/database"
	"golang-whatsapp-bot/internal/whatsapp"
)

// These tests need PostgreSQL: set TEST_DB_HOST (and TEST_DB_PORT/USER/PASSWORD/NAME) to a
// disposable database. Nothing connects to WhatsApp.

const (
	master      = "master-key-for-tests"
	provisioner = "provisioner-key-for-tests"
)

type api struct {
	t   *testing.T
	app *fiber.App
}

var openDB = sync.OnceFunc(func() {
	env := func(k, def string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		return def
	}
	os.Setenv("MASTER_API_KEY", master)
	os.Setenv("PROVISIONER_KEYS", "rs-:"+middlewares.HashAPIKey(provisioner))
	database.InitDB(&config.Config{
		DBHost: os.Getenv("TEST_DB_HOST"), DBPort: env("TEST_DB_PORT", "5432"), DBUser: env("TEST_DB_USER", "postgres"),
		DBPassword: env("TEST_DB_PASSWORD", "test"), DBName: env("TEST_DB_NAME", "postgres"),
	})
})

func newAPI(t *testing.T) api {
	t.Helper()
	if os.Getenv("TEST_DB_HOST") == "" {
		t.Skip("TEST_DB_HOST is not set")
	}
	openDB()
	if _, err := database.DB.Exec(`DELETE FROM api_sessions`); err != nil {
		t.Fatal(err)
	}
	handlers.StubSessionStart(t, func(id string) { pair(id) })
	app := fiber.New(fiber.Config{UnescapePath: true})
	routes.SetupRoutes(app)
	return api{t, app}
}

// pair loads a client that looks paired but never connects.
func pair(sessionID string) {
	jid := types.NewJID("620000000001", types.DefaultUserServer)
	device := database.WhatsmeowStore.NewDevice()
	device.ID = &jid
	whatsapp.Manager.AddSession(sessionID, whatsmeow.NewClient(device, nil), nil, func() {})
}

func (a api) call(key, method, path, body string) (int, map[string]any) {
	a.t.Helper()
	req := httptest.NewRequest(method, "/api/v1/sessions"+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", key)
	res, err := a.app.Test(req, 20_000)
	if err != nil {
		a.t.Fatal(err)
	}
	raw, _ := io.ReadAll(res.Body)
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		a.t.Fatalf("%s %s: %d %s", method, path, res.StatusCode, raw)
	}
	return res.StatusCode, out
}

func (a api) want(status int, key, method, path, body string) map[string]any {
	a.t.Helper()
	got, out := a.call(key, method, path, body)
	if got != status {
		a.t.Fatalf("%s %s %s: got %d %v, want %d", method, path, body, got, out, status)
	}
	return out
}

func (a api) create(id string) (key string) {
	a.t.Helper()
	return data(a.want(200, master, "POST", "", `{"sessionId":"`+id+`"}`))["apiKey"].(string)
}

func data(out map[string]any) map[string]any { d, _ := out["data"].(map[string]any); return d }

func code(out map[string]any) string {
	e, _ := out["error"].(map[string]any)
	s, _ := e["code"].(string)
	return s
}

func msgID(n int) string { return fmt.Sprintf("3EB0%018X", n) }

func TestProvisionerKey(t *testing.T) {
	a := newAPI(t)
	otherKey := a.create("aurora")

	if s, out := a.call(provisioner, "POST", "", `{"sessionId":"rs-1-a"}`); s != 200 {
		t.Fatalf("create: %d %v", s, out)
	}
	a.want(400, provisioner, "POST", "", `{"sessionId":"rs-1-a"}`)

	// The answer must not depend on whether a foreign session exists.
	for _, id := range []string{"aurora", "nobody", "RS-1-a", "rs"} {
		if out := a.want(403, provisioner, "POST", "", `{"sessionId":"`+id+`x"}`); code(out) != "FORBIDDEN" {
			t.Errorf("create %s: %v", id, out)
		}
	}
	a.want(403, provisioner, "POST", "", `{"sessionId":"aurora"}`)

	list, _ := a.want(200, provisioner, "GET", "", "")["data"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["id"] != "rs-1-a" {
		t.Errorf("provisioner list: %v", list)
	}
	if all, _ := a.want(200, master, "GET", "", "")["data"].([]any); len(all) != 2 {
		t.Errorf("master list: %v", all)
	}

	endpoints := []struct{ method, path, body string }{
		{"GET", "/status", ""}, {"GET", "/qr", ""}, {"POST", "/restart", "{}"}, {"POST", "/regenerate-key", "{}"},
		{"PATCH", "/webhook", `{"webhookUrl":null}`}, {"GET", "/queue", ""}, {"POST", "/queue", `{"messages":[{"to":"620000000009","text":"x"}]}`},
		{"POST", "/messages/text", `{"to":"620000000009","text":"x"}`}, {"GET", "/groups", ""}, {"DELETE", "/logout", ""},
	}
	for _, r := range endpoints {
		for _, foreign := range []string{"/aurora", "/%61urora", "/aurora%2Frs-1-a"} {
			s1, foreignOut := a.call(provisioner, r.method, foreign+r.path, r.body)
			s2, missingOut := a.call(provisioner, r.method, "/nobody"+r.path, r.body)
			if s1 != 404 || s1 != s2 || fmt.Sprint(foreignOut) != fmt.Sprint(missingOut) {
				t.Errorf("%s %s%s: %d %v, a missing session gives %d %v", r.method, foreign, r.path, s1, foreignOut, s2, missingOut)
			}
		}
	}
	a.want(200, otherKey, "GET", "/aurora/status", "") // untouched, key still valid

	// Its own sessions are fully managed.
	a.want(200, provisioner, "PATCH", "/rs-1-a/webhook", `{"webhookUrl":"http://example.test/hook"}`)
	fresh := data(a.want(200, provisioner, "POST", "/rs-1-a/regenerate-key", "{}"))["apiKey"].(string)
	a.want(200, fresh, "GET", "/rs-1-a/status", "")
	a.want(200, provisioner, "GET", "/rs-1-a/status", "")
	a.want(200, provisioner, "DELETE", "/rs-1-a/logout", "")
	a.want(404, provisioner, "GET", "/rs-1-a/status", "")
}

func TestKeysThatMustNotWork(t *testing.T) {
	a := newAPI(t)
	key := a.create("aurora")
	a.create("rs-1-a")
	a.want(200, key, "GET", "/aurora/status", "")

	hash := middlewares.HashAPIKey(key)
	var stored string
	if err := database.DB.QueryRow(`SELECT api_key FROM api_sessions WHERE session_id = 'aurora'`).Scan(&stored); err != nil || stored != hash {
		t.Fatalf("stored %q %v", stored, err)
	}
	for name, bad := range map[string]string{"stored hash": hash, "empty": "", "provisioner hash": middlewares.HashAPIKey(provisioner), "wrong": "nope"} {
		a.want(401, bad, "GET", "/aurora/status", "")
		a.want(401, bad, "GET", "/rs-1-a/status", "")
		if s, _ := a.call(bad, "GET", "", ""); s != 401 {
			t.Errorf("%s key lists sessions", name)
		}
		a.want(401, bad, "POST", "", `{"sessionId":"rs-2-b"}`)
	}
	// A session key manages neither other sessions nor its own key.
	a.want(401, key, "GET", "/rs-1-a/status", "")
	a.want(401, key, "POST", "/aurora/regenerate-key", "{}")
	a.want(401, key, "PATCH", "/aurora/webhook", `{"webhookUrl":null}`)
	a.want(404, key, "GET", "/nobody/status", "")
}

func TestQueueWithChosenID(t *testing.T) {
	a := newAPI(t)
	key := a.create("rs-1-a")
	body := `{"messages":[{"to":"620000000009","text":"halo","messageId":"` + msgID(1) + `"}]}`

	// The response of the first request is lost; many retries arrive together.
	var wg sync.WaitGroup
	var mu sync.Mutex
	batches := map[string]int{}
	for range 12 {
		wg.Go(func() {
			s, out := a.call(key, "POST", "/rs-1-a/queue", body)
			mu.Lock()
			defer mu.Unlock()
			if s != 202 {
				t.Errorf("got %d %v", s, out)
				return
			}
			batches[data(out)["batchId"].(string)]++
		})
	}
	wg.Wait()
	if n, _ := database.CountPendingMessages("rs-1-a"); n != 1 || len(batches) != 1 {
		t.Fatalf("%d messages queued in batches %v, want one", n, batches)
	}

	// The same recipient written as a JID is the same message.
	out := a.want(202, key, "POST", "/rs-1-a/queue", strings.Replace(body, "620000000009", "620000000009@s.whatsapp.net", 1))
	m := data(out)["messages"].([]any)[0].(map[string]any)
	if data(out)["duplicate"] != true || m["status"] != "PENDING" || m["messageId"] != msgID(1) || m["to"] != "620000000009@s.whatsapp.net" {
		t.Errorf("replay: %v", out)
	}

	// Another content or recipient, and a batch that mixes old and new messages.
	for _, other := range []string{
		strings.Replace(body, "halo", "lain", 1),
		strings.Replace(body, "620000000009", "620000000008", 1),
		`{"messages":[{"to":"620000000009","text":"halo","messageId":"` + msgID(1) + `"},{"to":"620000000009","text":"b","messageId":"` + msgID(2) + `"}]}`,
		`{"messages":[{"to":"620000000009","text":"tanpa id"},{"to":"620000000009","text":"halo","messageId":"` + msgID(1) + `"}]}`,
	} {
		if out := a.want(409, key, "POST", "/rs-1-a/queue", other); code(out) != "MESSAGE_ID_CONFLICT" {
			t.Errorf("%s: %v", other, out)
		}
	}
	for _, bad := range []string{
		`{"messages":[{"to":"620000000009","text":"a","messageId":"abc"}]}`,
		`{"messages":[{"to":"620000000009","text":"a","messageId":"` + strings.ToLower(msgID(0xAB)) + `"}]}`,
		`{"messages":[{"to":"620000000009","text":"a","messageId":"` + msgID(5) + `"},{"to":"620000000008","text":"a","messageId":"` + msgID(5) + `"}]}`,
	} {
		a.want(400, key, "POST", "/rs-1-a/queue", bad)
	}
	if n, _ := database.CountPendingMessages("rs-1-a"); n != 1 {
		t.Errorf("%d messages queued after refused requests, want 1", n)
	}

	// IDs belong to a session, and requests without one behave as before.
	other := a.create("rs-1-b")
	if out := a.want(202, other, "POST", "/rs-1-b/queue", body); data(out)["duplicate"] != nil {
		t.Errorf("ID of another session was recognized: %v", out)
	}
	plain := `{"messages":[{"to":"620000000009","text":"halo"}]}`
	x, y := a.want(202, key, "POST", "/rs-1-a/queue", plain), a.want(202, key, "POST", "/rs-1-a/queue", plain)
	if data(x)["batchId"] == data(y)["batchId"] {
		t.Error("requests without messageId were merged")
	}

	// The final status is returned too, even while the session is not loaded.
	for _, st := range []string{"SENT", "FAILED", "CANCELLED"} {
		if _, err := database.DB.Exec(`UPDATE send_queue SET status = $1, error = 'note' WHERE message_id = $2 AND session_id = 'rs-1-a'`, st, msgID(1)); err != nil {
			t.Fatal(err)
		}
		if st == "CANCELLED" {
			whatsapp.Manager.RemoveSession("rs-1-a")
		}
		m := data(a.want(202, key, "POST", "/rs-1-a/queue", body))["messages"].([]any)[0].(map[string]any)
		if m["status"] != st || m["error"] != "note" {
			t.Errorf("replay after %s: %v", st, m)
		}
	}
	a.want(404, key, "POST", "/rs-1-a/queue", plain)
	a.want(404, key, "POST", "/rs-1-a/queue", strings.Replace(body, msgID(1), msgID(9), 1))
}

func TestDisconnectDuringQueue(t *testing.T) {
	a := newAPI(t)
	key := a.create("rs-1-a")
	request := func(n int) string {
		return fmt.Sprintf(`{"messages":[{"to":"620000000009","text":"pesan %d","messageId":"%s"}]}`, n, msgID(n))
	}
	const total = 6
	for n := range total {
		a.want(202, key, "POST", "/rs-1-a/queue", request(n))
	}

	var mu sync.Mutex
	online, attempts, sent := true, 0, map[string]int{}
	order := []string{}
	w := &whatsapp.SendWorker{
		Store: database.SendQueue{}, MinDelay: time.Millisecond, MaxDelay: 2 * time.Millisecond, Poll: 5 * time.Millisecond,
		Ready: func(string) bool { mu.Lock(); defer mu.Unlock(); return online },
		Send: func(m database.QueuedMessage) error {
			mu.Lock()
			defer mu.Unlock()
			if attempts++; attempts == 3 { // the connection drops while the third is being sent
				online = false
				return whatsapp.ErrNotSent
			}
			sent[m.MessageID]++
			order = append(order, m.MessageID)
			return nil
		},
	}
	w.Start()
	defer w.Stop(time.Second)
	count := func() int { mu.Lock(); defer mu.Unlock(); return len(order) }
	until := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}
	until("the disconnection", func() bool { mu.Lock(); defer mu.Unlock(); return !online })
	for n := range total { // the caller retries everything while offline
		a.want(202, key, "POST", "/rs-1-a/queue", request(n))
	}
	if count() != 2 {
		t.Errorf("%d sent before the disconnection, want 2", count())
	}
	mu.Lock()
	online = true
	mu.Unlock()
	until("the rest", func() bool { return count() == total })
	for n := range total {
		m := data(a.want(202, key, "POST", "/rs-1-a/queue", request(n)))["messages"].([]any)[0].(map[string]any)
		if n < total-1 && m["status"] != "SENT" {
			t.Errorf("message %d: %v", n, m)
		}
	}
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	for n, id := range order {
		if id != msgID(n) || sent[id] != 1 {
			t.Errorf("position %d: %s sent %d times", n, id, sent[id])
		}
	}
	if len(order) != total {
		t.Errorf("sent %v", order)
	}
}

func TestDirectReplay(t *testing.T) {
	a := newAPI(t)
	key := a.create("rs-1-a")
	body := `{"to":"620000000009","text":"halo","messageId":"` + msgID(1) + `"}`

	// Not logged in: refused like before, and the ID stays free.
	a.want(404, key, "POST", "/rs-1-a/messages/text", body)
	a.want(404, key, "POST", "/rs-1-a/messages/text", `{`)
	a.want(400, key, "POST", "/rs-1-a/messages/text", strings.Replace(body, "3EB0", "3EB1", 1))

	calls := 0
	send := func(result error) error {
		return handlers.SendReservedText("rs-1-a", msgID(1), "620000000009", "halo", func() error { calls++; return result })
	}
	if err := send(whatsmeow.ErrNotConnected); err != whatsmeow.ErrNotConnected {
		t.Fatal(err)
	}
	if known, _ := database.FindClientMessages("rs-1-a", []string{msgID(1)}); len(known) != 0 {
		t.Fatalf("an unsent message kept its ID: %v", known)
	}
	if err := send(nil); err != nil || calls != 2 {
		t.Fatalf("%v after %d calls", err, calls)
	}
	if err := send(nil); err != database.ErrDuplicateMessage || calls != 2 {
		t.Fatalf("sent again: %v, %d calls", err, calls)
	}
	out := data(a.want(200, key, "POST", "/rs-1-a/messages/text", body))
	if out["messageId"] != msgID(1) || out["status"] != "SENT" || out["duplicate"] != true {
		t.Errorf("replay: %v", out)
	}
	a.want(409, key, "POST", "/rs-1-a/messages/text", strings.Replace(body, "halo", "lain", 1))
	a.want(409, key, "POST", "/rs-1-a/messages/media", `{"to":"620000000009","type":"image","url":"http://example.test/a.png","messageId":"`+msgID(1)+`"}`)
	a.want(409, key, "POST", "/rs-1-a/queue", `{"messages":[`+body+`]}`)

	// Direct messages stay out of the batch list, which callers search for lost requests.
	if list, _ := a.want(200, key, "GET", "/rs-1-a/queue", "")["data"].([]any); len(list) != 0 {
		t.Errorf("queue lists direct messages: %v", list)
	}

	// The server dies while sending: the message may have been delivered, so it is not repeated.
	if _, err := database.DB.Exec(`UPDATE send_queue SET status = 'SENDING'`); err != nil {
		t.Fatal(err)
	}
	if out := data(a.want(202, key, "POST", "/rs-1-a/messages/text", body)); out["status"] != "SENDING" {
		t.Errorf("in progress: %v", out)
	}
	if err := (database.SendQueue{}).Recover(); err != nil {
		t.Fatal(err)
	}
	failed := a.want(500, key, "POST", "/rs-1-a/messages/text", body)
	if code(failed) != "SEND_FAILED" || !strings.Contains(fmt.Sprint(failed), "may have been delivered") {
		t.Errorf("after a crash: %v", failed)
	}
}

func TestSessionRecreatedWithSameName(t *testing.T) {
	a := newAPI(t)
	oldKey := data(a.want(200, provisioner, "POST", "", `{"sessionId":"rs-1-a","webhookUrl":"http://example.test/h","events":["messages.upsert"]}`))["apiKey"].(string)
	body := `{"messages":[{"to":"620000000009","text":"halo","messageId":"` + msgID(1) + `"}]}`
	first := data(a.want(202, oldKey, "POST", "/rs-1-a/queue", body))["batchId"]
	if err := database.SetSessionStatus("rs-1-a", "DISCONNECTED", "temporary_ban", ptr(time.Now().Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	a.want(200, oldKey, "DELETE", "/rs-1-a/logout", "")
	a.want(404, oldKey, "POST", "/rs-1-a/queue", body)

	newKey := data(a.want(200, provisioner, "POST", "", `{"sessionId":"rs-1-a"}`))["apiKey"].(string)
	a.want(401, oldKey, "GET", "/rs-1-a/status", "")
	st := data(a.want(200, newKey, "GET", "/rs-1-a/status", ""))
	if st["status"] != "STARTING" || st["reason"] != nil || st["retryAt"] != nil || st["events"] != nil || st["webhook_url"] != "" {
		t.Errorf("the new session inherited something: %v", st)
	}
	if n, _ := database.CountPendingMessages("rs-1-a"); n != 0 {
		t.Errorf("%d messages of the old session would be sent by the new one", n)
	}
	// The queue of the old session is gone, so its unsent message may be handed over again.
	out := data(a.want(202, newKey, "POST", "/rs-1-a/queue", body))
	if out["duplicate"] != nil || out["batchId"] == first {
		t.Errorf("queue after recreating: %v", out)
	}
}

func ptr[T any](v T) *T { return &v }

func TestEventsAndStatus(t *testing.T) {
	a := newAPI(t)
	key := data(a.want(200, provisioner, "POST", "", `{"sessionId":"rs-1-a","webhookUrl":"http://example.test/h","events":["messages.upsert","message-receipt.update","connection.update","messages.upsert"]}`))["apiKey"].(string)
	events := func() string { return fmt.Sprint(data(a.want(200, key, "GET", "/rs-1-a/status", ""))["events"]) }
	chosen := "[connection.update message-receipt.update messages.upsert]"
	if got := events(); got != chosen {
		t.Errorf("events: %s", got)
	}
	a.want(200, provisioner, "PATCH", "/rs-1-a/webhook", `{"webhookUrl":null}`)
	a.want(200, provisioner, "PATCH", "/rs-1-a/webhook", `{"webhookUrl":"http://example.test/h"}`)
	if got := events(); got != chosen {
		t.Errorf("changing only the URL changed the events to %s", got)
	}
	for _, bad := range []string{`[]`, `["nope"]`, `"messages.upsert"`, `[1]`} {
		a.want(400, provisioner, "PATCH", "/rs-1-a/webhook", `{"webhookUrl":null,"events":`+bad+`}`)
		a.want(400, provisioner, "POST", "", `{"sessionId":"rs-1-b","events":`+bad+`}`)
	}
	if st := data(a.want(200, key, "GET", "/rs-1-a/status", "")); st["webhook_url"] != "http://example.test/h" {
		t.Errorf("a refused change was applied: %v", st)
	}
	a.want(200, provisioner, "PATCH", "/rs-1-a/webhook", `{"webhookUrl":"http://example.test/h","events":null}`)
	if got := events(); got != "<nil>" {
		t.Errorf("events after reset: %s", got)
	}

	status := func() map[string]any { return data(a.want(200, key, "GET", "/rs-1-a/status", "")) }
	set := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	if st := status(); st["statusChangedAt"] != nil || st["reason"] != nil || st["retryAt"] != nil {
		t.Errorf("new session: %v", st)
	}
	retry := time.Now().Add(time.Hour).Truncate(time.Second)
	set(database.UpdateSessionStatus("rs-1-a", "CONNECTED"))
	set(database.SetSessionStatus("rs-1-a", "DISCONNECTED", "temporary_ban", &retry))
	banned := status()
	if banned["reason"] != "temporary_ban" || banned["retryAt"] != retry.UTC().Format(time.RFC3339) || banned["statusChangedAt"] == nil {
		t.Errorf("banned: %v", banned)
	}
	// Neither a plain outage, a new key nor a new webhook hides the cause or its time.
	set(database.MarkDisconnected("rs-1-a", "connection_lost"))
	set(database.MarkDisconnected("rs-1-a", ""))
	key = data(a.want(200, provisioner, "POST", "/rs-1-a/regenerate-key", "{}"))["apiKey"].(string)
	a.want(200, provisioner, "PATCH", "/rs-1-a/webhook", `{"webhookUrl":null}`)
	if st := status(); st["reason"] != "temporary_ban" || st["statusChangedAt"] != banned["statusChangedAt"] || st["retryAt"] != banned["retryAt"] {
		t.Errorf("after a plain outage: %v, before %v", st, banned)
	}
	set(database.UpdateSessionStatus("rs-1-a", "CONNECTED"))
	if st := status(); st["reason"] != nil || st["retryAt"] != nil || st["statusChangedAt"] == banned["statusChangedAt"] {
		t.Errorf("connected again: %v", st)
	}
	set(database.MarkDisconnected("rs-1-a", "connection_lost"))
	if st := status(); st["status"] != "DISCONNECTED" || st["reason"] != "connection_lost" {
		t.Errorf("lost: %v", st)
	}
}

func TestMain(m *testing.M) {
	// Nothing here may use the network, apart from the database.
	http.DefaultTransport = &http.Transport{DialContext: func(_ context.Context, _, addr string) (net.Conn, error) {
		return nil, fmt.Errorf("unexpected connection to %s", addr)
	}}
	os.Exit(m.Run())
}
