package whatsapp

import (
	"sync"
	"testing"
	"time"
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
