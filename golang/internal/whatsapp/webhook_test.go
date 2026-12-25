package whatsapp

import (
	"database/sql"
	"database/sql/driver"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"golang-whatsapp-bot/config"
	"golang-whatsapp-bot/internal/database"
)

// The queue test uses an in-memory stand-in by default. Set TEST_DB_HOST (and optionally
// TEST_DB_PORT/USER/PASSWORD/NAME) to run it on a disposable PostgreSQL database instead.
func openTestDB(t *testing.T) (real bool) {
	t.Helper()
	host := os.Getenv("TEST_DB_HOST")
	if host == "" {
		sql.Register("fakequeue", &fakeQueue{urls: map[string]string{}})
		database.DB, _ = sql.Open("fakequeue", "")
		return false
	}
	env := func(k, def string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		return def
	}
	database.InitDB(&config.Config{
		DBHost: host, DBPort: env("TEST_DB_PORT", "5432"), DBUser: env("TEST_DB_USER", "postgres"),
		DBPassword: env("TEST_DB_PASSWORD", "test"), DBName: env("TEST_DB_NAME", "postgres"),
	})
	return true
}

func queueLength(t *testing.T) int {
	t.Helper()
	var n int
	if err := database.DB.QueryRow(`SELECT COUNT(*) FROM webhook_queue`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func waitFor(t *testing.T, what string, limit time.Duration, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestWebhookQueue(t *testing.T) {
	real := openTestDB(t)

	var mu sync.Mutex
	failing := true
	calls, delivered := 0, map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		calls++
		if failing {
			w.WriteHeader(503)
			return
		}
		if r.Header.Get("X-Event-Id") == "" || r.Header.Get("X-Session-Id") != "queue-test" {
			t.Errorf("missing headers: %v", r.Header)
		}
		delivered[string(body)]++
	}))
	defer srv.Close()

	if err := database.SaveSessionData("queue-test", "x", srv.URL, "CONNECTED"); err != nil {
		t.Fatal(err)
	}
	defer database.DeleteSessionData("queue-test")

	// More events than may be sent at once, queued before the worker runs, as after a restart.
	const n = 200
	for i := range n {
		dispatchWebhook("queue-test", "messages.upsert", map[string]any{"n": i, "text": "nul \x00 😀"})
	}
	if got := queueLength(t); got != n {
		t.Fatalf("queued %d events, want %d", got, n)
	}

	StartWebhookWorker()
	waitFor(t, "first attempts", 20*time.Second, func() bool { mu.Lock(); defer mu.Unlock(); return calls >= n })
	if got := queueLength(t); got != n {
		t.Fatalf("%d events left after failures, want all %d", got, n)
	}

	mu.Lock()
	failing = false
	mu.Unlock()
	waitFor(t, "delivery after recovery", 20*time.Second, func() bool { return queueLength(t) == 0 })
	mu.Lock()
	if len(delivered) != n {
		t.Errorf("delivered %d different events, want %d", len(delivered), n)
	}
	for body, times := range delivered {
		if times != 1 {
			t.Errorf("%s delivered %d times", body, times)
		}
	}
	mu.Unlock()

	// Events that the session did not choose are neither queued nor delivered later.
	mu.Lock()
	failing, calls = true, 0
	mu.Unlock()
	dispatchWebhook("queue-test", "call.offer", map[string]any{"n": 1})
	waitFor(t, "a failed attempt", 20*time.Second, func() bool { mu.Lock(); defer mu.Unlock(); return calls >= 1 })
	if err := database.SetWebhookEvents("queue-test", "connection.update,messages.upsert"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "an event that is no longer wanted", 20*time.Second, func() bool { return queueLength(t) == 0 })
	dispatchWebhook("queue-test", "call.offer", map[string]any{"n": 2})
	if got := queueLength(t); got != 0 {
		t.Errorf("queued %d events that were not chosen", got)
	}
	dispatchWebhook("queue-test", "messages.upsert", map[string]any{"n": 3})
	if got := queueLength(t); got != 1 {
		t.Errorf("queued %d chosen events, want 1", got)
	}
	if err := database.SetWebhookEvents("queue-test", ""); err != nil {
		t.Fatal(err)
	}

	// Events left over when the webhook is turned off are discarded.
	mu.Lock()
	failing = true
	mu.Unlock()
	dispatchWebhook("queue-test", "call.offer", map[string]any{"n": 1})
	if _, err := database.UpdateSessionWebhook("queue-test", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "discarded events", 20*time.Second, func() bool { return queueLength(t) == 0 })

	StopWebhookWorker(2 * time.Second)

	if real {
		// An event whose session is gone must fail at once and leave nothing behind.
		if err := database.EnqueueWebhook("no-such-session", "call.offer", []byte("{}")); err == nil {
			t.Error("queued an event for an unknown session")
		}
		// A claimed event is hidden until its lease ends, then it can be claimed again.
		if err := database.EnqueueWebhook("queue-test", "call.offer", []byte("{}")); err != nil {
			t.Fatal(err)
		}
		if ev, err := database.ClaimWebhooks("queue-test", 5, time.Second); err != nil || len(ev) != 1 {
			t.Fatalf("claim: %v %v", ev, err)
		}
		if ev, _ := database.ClaimWebhooks("queue-test", 5, time.Second); len(ev) != 0 {
			t.Error("claimed the same event twice")
		}
		time.Sleep(1200 * time.Millisecond)
		if ev, _ := database.ClaimWebhooks("queue-test", 5, time.Second); len(ev) != 1 || ev[0].Attempts != 2 {
			t.Errorf("claim after lease: %+v", ev)
		}
		testSendQueueSQL(t)
		testBanSurvivesRestart(t)
	}
}

// testSendQueueSQL checks the send queue statements; it needs PostgreSQL and the session
// created by TestWebhookQueue.
func testSendQueueSQL(t *testing.T) {
	const session = "queue-test"
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	batch := func(id string, n int) {
		var ms []database.QueuedMessage
		for i := range n {
			ms = append(ms, database.QueuedMessage{MessageID: fmt.Sprint(id, i), Recipient: "1@g.us", Payload: []byte(`{"text":"a\\u0000,\"{}' 😀"}`)})
		}
		must(database.EnqueueMessages(session, id, ms))
	}
	q := database.SendQueue{}
	batch("b1", 4)
	batch("b2", 2)
	if ids, err := q.PendingSessions(); err != nil || len(ids) != 1 {
		t.Fatalf("pending sessions: %v %v", ids, err)
	}
	for i, status := range []string{"SENT", "FAILED", "SENDING"} {
		m, err := q.Claim(session)
		must(err)
		if m == nil || m.MessageID != fmt.Sprint("b1", i) || !strings.Contains(string(m.Payload), "😀") {
			t.Fatalf("claim %d: %+v", i, m)
		}
		if status != "SENDING" {
			must(q.SetStatus(m.ID, status, "note"))
		}
	}
	must(q.Recover())
	if n, err := database.CancelBatch(session, "b1"); err != nil || n != 1 {
		t.Errorf("cancel: %d %v", n, err)
	}
	if n, err := database.CountPendingMessages(session); err != nil || n != 2 {
		t.Errorf("pending: %d %v", n, err)
	}
	all, err := database.ListSendBatches(session, "")
	must(err)
	if len(all) != 2 || all[0].BatchID != "b2" || all[0].Pending != 2 {
		t.Errorf("batches: %+v", all)
	}
	one, err := database.ListSendBatches(session, "b1")
	must(err)
	if len(one) != 1 || one[0].Total != 4 || one[0].Sent != 1 || one[0].Failed != 2 || one[0].Cancelled != 1 || one[0].Pending != 0 {
		t.Errorf("batch b1: %+v", one)
	}
	msgs, err := database.ListBatchMessages(session, "b1")
	must(err)
	if len(msgs) != 4 || msgs[1].Status != "FAILED" || msgs[1].Error != "note" || !strings.Contains(msgs[2].Error, "may have been delivered") {
		t.Errorf("messages: %+v", msgs)
	}
	if none, err := database.ListSendBatches(session, "nope"); err != nil || len(none) != 0 {
		t.Errorf("unknown batch: %v %v", none, err)
	}
	// Old messages expire instead of being sent late.
	_, err = database.DB.Exec(`UPDATE send_queue SET created_at = NOW() - INTERVAL '3 days' WHERE message_id = 'b20'`)
	must(err)
	if m, err := q.Claim(session); err != nil || m == nil || m.MessageID != "b21" {
		t.Errorf("claim after expiry: %+v %v", m, err)
	}
	if m, err := q.Claim(session); err != nil || m != nil {
		t.Errorf("claim from an empty queue: %+v %v", m, err)
	}
}

func TestWebhookBackoff(t *testing.T) {
	for attempts, want := range map[int]time.Duration{1: 5 * time.Second, 5: 5 * time.Minute, 6: 10 * time.Minute, 90: 10 * time.Minute} {
		if got := webhookBackoff(attempts); got != want {
			t.Errorf("webhookBackoff(%d) = %v, want %v", attempts, got, want)
		}
	}
}

// fakeQueue is a database/sql driver that understands only the statements used above.
type fakeQueue struct {
	mu     sync.Mutex
	nextID int64
	urls   map[string]string
	events string
	rows   []*fakeRow
}

type fakeRow struct {
	id            int64
	session, kind string
	payload       string
	attempts      int64
	due, created  time.Time
}

type fakeStmt struct {
	q     *fakeQueue
	query string
}

type fakeRows struct {
	cols int
	data [][]driver.Value
}

func (q *fakeQueue) Open(string) (driver.Conn, error) { return q, nil }
func (q *fakeQueue) Prepare(query string) (driver.Stmt, error) {
	return &fakeStmt{q, strings.Join(strings.Fields(query), " ")}, nil
}
func (q *fakeQueue) Close() error              { return nil }
func (q *fakeQueue) Begin() (driver.Tx, error) { return nil, fmt.Errorf("no transactions") }

func (s *fakeStmt) Close() error  { return nil }
func (s *fakeStmt) NumInput() int { return -1 }

func (s *fakeStmt) Exec(a []driver.Value) (driver.Result, error) {
	s.q.mu.Lock()
	defer s.q.mu.Unlock()
	seconds := func(v driver.Value) time.Duration { return time.Duration(v.(float64) * float64(time.Second)) }
	switch {
	case strings.HasPrefix(s.query, "INSERT INTO api_sessions"):
		s.q.urls[a[0].(string)] = a[2].(string)
	case strings.HasPrefix(s.query, "UPDATE api_sessions SET webhook_url"):
		s.q.urls[a[1].(string)] = a[0].(string)
	case strings.HasPrefix(s.query, "UPDATE api_sessions SET webhook_events"):
		s.q.events = a[0].(string)
	case strings.HasPrefix(s.query, "INSERT INTO webhook_queue"):
		s.q.nextID++
		s.q.rows = append(s.q.rows, &fakeRow{s.q.nextID, a[0].(string), a[1].(string), a[2].(string), 0, time.Now(), time.Now()})
	case strings.HasPrefix(s.query, "UPDATE webhook_queue SET next_attempt_at"):
		for _, r := range s.q.rows {
			if r.id == a[0].(int64) {
				r.due = time.Now().Add(seconds(a[1]))
			}
		}
	case strings.HasPrefix(s.query, "DELETE FROM webhook_queue"):
		for i, r := range s.q.rows {
			if r.id == a[0].(int64) {
				s.q.rows = append(s.q.rows[:i], s.q.rows[i+1:]...)
				break
			}
		}
	case strings.HasPrefix(s.query, "INSERT INTO webhook_logs"), strings.HasPrefix(s.query, "DELETE FROM api_sessions"):
	default:
		return nil, fmt.Errorf("unexpected statement: %s", s.query)
	}
	return driver.RowsAffected(1), nil
}

func (s *fakeStmt) Query(a []driver.Value) (driver.Rows, error) {
	s.q.mu.Lock()
	defer s.q.mu.Unlock()
	now := time.Now()
	switch {
	case strings.HasPrefix(s.query, "SELECT COALESCE(webhook_url"):
		return &fakeRows{2, [][]driver.Value{{s.q.urls[a[0].(string)], s.q.events}}}, nil
	case strings.HasPrefix(s.query, "SELECT COUNT(*)"):
		return &fakeRows{1, [][]driver.Value{{int64(len(s.q.rows))}}}, nil
	case strings.HasPrefix(s.query, "SELECT DISTINCT session_id"):
		for _, r := range s.q.rows {
			if !r.due.After(now) {
				return &fakeRows{1, [][]driver.Value{{r.session}}}, nil
			}
		}
		return &fakeRows{1, nil}, nil
	case strings.HasPrefix(s.query, "UPDATE webhook_queue SET attempts"):
		out := &fakeRows{cols: 5}
		for _, r := range s.q.rows {
			if int64(len(out.data)) < a[1].(int64) && r.session == a[0].(string) && !r.due.After(now) {
				r.attempts++
				r.due = now.Add(time.Duration(a[2].(float64) * float64(time.Second)))
				out.data = append(out.data, []driver.Value{r.id, r.kind, r.payload, r.attempts, now.Sub(r.created).Seconds()})
			}
		}
		return out, nil
	}
	return nil, fmt.Errorf("unexpected query: %s", s.query)
}

func (r *fakeRows) Columns() []string { return make([]string, r.cols) }
func (r *fakeRows) Close() error      { return nil }
func (r *fakeRows) Next(dest []driver.Value) error {
	if len(r.data) == 0 {
		return io.EOF
	}
	copy(dest, r.data[0])
	r.data = r.data[1:]
	return nil
}
