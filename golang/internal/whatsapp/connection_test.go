package whatsapp

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"golang-whatsapp-bot/internal/database"
)

func captureConnectionEvents(t *testing.T) func() []string {
	t.Helper()
	var mu sync.Mutex
	var got []string
	oldEmit, oldGrace := emitConnection, disconnectGrace
	disconnectGrace = 40 * time.Millisecond
	emitConnection = func(_ string, ev ConnectionEvent) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, ev.Status+":"+ev.Reason)
	}
	t.Cleanup(func() { emitConnection, disconnectGrace = oldEmit, oldGrace })
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), got...)
	}
}

func expectEvents(t *testing.T, got []string, want ...string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func TestShortOutageIsNotReported(t *testing.T) {
	events := captureConnectionEvents(t)
	cs := &ClientSession{SessionID: "s"}
	cs.notifyConnected()
	cs.connectionLost()
	cs.notifyConnected()
	time.Sleep(100 * time.Millisecond)
	expectEvents(t, events(), "CONNECTED:")
}

func TestLongOutageIsReportedOnce(t *testing.T) {
	events := captureConnectionEvents(t)
	cs := &ClientSession{SessionID: "s"}
	cs.notifyConnected()
	cs.connectionLost()
	cs.connectionLost()
	time.Sleep(100 * time.Millisecond)
	cs.connectionLost()
	time.Sleep(100 * time.Millisecond)
	cs.notifyConnected()
	expectEvents(t, events(), "CONNECTED:", "DISCONNECTED:connection_lost", "CONNECTED:")
}

func TestFailureIsReportedAtOnceAndNotRepeated(t *testing.T) {
	events := captureConnectionEvents(t)
	cs := &ClientSession{SessionID: "s"}
	cs.connectionLost()
	cs.notifyDown("DISCONNECTED", "temporary_ban", true)
	cs.notifyDown("DISCONNECTED", "temporary_ban", true)
	time.Sleep(100 * time.Millisecond)
	expectEvents(t, events(), "DISCONNECTED:temporary_ban")
}

func TestReplacedSessionStaysSilent(t *testing.T) {
	events := captureConnectionEvents(t)
	cs := &ClientSession{SessionID: "s"}
	cs.connectionLost()
	cs.close()
	cs.notifyConnected()
	time.Sleep(100 * time.Millisecond)
	expectEvents(t, events())
}

// testBanSurvivesRestart needs PostgreSQL and is run by TestWebhookQueue. Nothing here
// connects to WhatsApp: a ban that is still running must prevent exactly that.
func testBanSurvivesRestart(t *testing.T) {
	const id = "ban-test"
	var sent []ConnectionEvent
	old := emitConnection
	emitConnection = func(_ string, ev ConnectionEvent) { sent = append(sent, ev) }
	defer func() { emitConnection = old }()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	device := database.WhatsmeowStore.NewDevice()
	jid := types.NewJID("620000000001", types.DefaultUserServer)
	device.ID = &jid
	device.Account = &waAdv.ADVSignedDeviceIdentity{ // dummy values with the lengths the store requires
		Details: []byte{1}, AccountSignatureKey: make([]byte, 32), AccountSignature: make([]byte, 64), DeviceSignature: make([]byte, 64),
	}
	must(device.Save(context.Background()))
	defer device.Delete(context.Background())
	must(database.SaveSessionData(id, "x", "", "CONNECTED"))
	defer database.DeleteSessionData(id)
	must(database.UpdateSessionJID(id, jid.String(), jid.User))

	cs := &ClientSession{SessionID: id, Client: whatsmeow.NewClient(device, nil)}
	handleEvent(cs, &events.TemporaryBan{Expire: 2 * time.Hour})
	handleEvent(cs, &events.Disconnected{}) // must not replace the cause
	want := time.Now().Add(2*time.Hour + time.Minute)
	if len(sent) != 1 || sent[0].Reason != "temporary_ban" || !sent[0].WillReconnect || sent[0].RetryAt == nil || sent[0].RetryAt.Sub(want).Abs() > 5*time.Second {
		t.Fatalf("events: %+v", sent)
	}
	if b, _ := json.Marshal(sent[0]); !strings.Contains(string(b), `"retryAt":"`) {
		t.Errorf("payload: %s", b)
	}
	d, err := database.GetSessionDetail(id)
	must(err)
	if d.Reason != "temporary_ban" || d.RetryAt == nil || !d.RetryAt.Equal(*sent[0].RetryAt) || d.StatusChangedAt == nil {
		t.Errorf("stored: %+v", d)
	}

	// The server restarts while the ban lasts: loaded, so messages can be queued, but offline.
	cs.close()
	RestoreSessions()
	restored, ok := Manager.GetSession(id)
	if !ok || restored.Client.Store.ID == nil || restored.Client.IsConnected() || restored.Client.LastSuccessfulConnect != (time.Time{}) {
		t.Fatalf("restored: %v %+v", ok, restored)
	}
	after, err := database.GetSessionDetail(id)
	must(err)
	if after.Reason != d.Reason || !after.RetryAt.Equal(*d.RetryAt) || !after.StatusChangedAt.Equal(*d.StatusChangedAt) {
		t.Errorf("after the restart: %+v, before %+v", after, d)
	}
	Manager.RemoveSession(id)

	// Once it is over there is nothing left to wait for, and other causes never wait.
	past := time.Now().Add(-time.Minute)
	must(database.SetSessionStatus(id, "DISCONNECTED", "temporary_ban", &past))
	if w := banWait(id); w != 0 {
		t.Errorf("wait after the ban: %v", w)
	}
	future := time.Now().Add(time.Hour)
	must(database.SetSessionStatus(id, "DISCONNECTED", "connect_failure", &future))
	if w := banWait(id); w != 0 {
		t.Errorf("wait after a connection failure: %v", w)
	}
}

func TestEventWithoutFixedRetryTime(t *testing.T) {
	if b, _ := json.Marshal(ConnectionEvent{Status: "DISCONNECTED"}); strings.Contains(string(b), "retryAt") {
		t.Errorf("payload changed for other events: %s", b)
	}
}
