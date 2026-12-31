package vara

import (
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/la5nta/wl2k-go/transport"
)

func TestConcurrentSessionAndModemClose(t *testing.T) {
	modem, session, cmdPeer, reader, ptt := connectedTestSession(t)
	start := make(chan struct{})
	sessionDone := make(chan error, 1)
	modemDone := make(chan error, 1)
	go func() { <-start; sessionDone <- session.Close() }()
	go func() { <-start; modemDone <- modem.Close() }()
	close(start)

	expectShutdownCommand(t, reader, "DISCONNECT")
	if _, err := fmt.Fprint(cmdPeer, "DISCONNECTED\r"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-sessionDone:
		if err != nil && !errors.Is(err, ErrModemClosed) {
			t.Fatalf("session close: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("session close did not finish")
	}
	select {
	case err := <-modemDone:
		if err != nil {
			t.Fatalf("modem close: %v", err)
		}
	case <-time.After(2 * time.Second):
		cmdPeer.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		extra, _ := reader.ReadString('\r')
		t.Fatalf("modem close did not finish; additional command %q", extra)
	}
	if !ptt.stopped() {
		t.Fatal("modem close did not request PTT off")
	}
	extra, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read after shutdown: %v", err)
	}
	if len(extra) != 0 {
		t.Fatalf("unexpected commands after DISCONNECT: %q", extra)
	}
}

// A disconnect already in progress must be shared by both close paths. Do not
// acknowledge it until all three callers have had an opportunity to run.
func TestDisconnectOverlapsSessionAndModemClose(t *testing.T) {
	modem, session, cmdPeer, reader, ptt := connectedTestSession(t)
	disconnectDone := make(chan error, 1)
	go func() { disconnectDone <- modem.Disconnect() }()
	expectShutdownCommand(t, reader, "DISCONNECT")

	sessionDone := make(chan error, 1)
	modemDone := make(chan error, 1)
	go func() { sessionDone <- session.Close() }()
	go func() { modemDone <- modem.Close() }()
	if err := cmdPeer.SetReadDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if extra, err := reader.ReadString('\r'); err == nil {
		t.Fatalf("duplicate shutdown command before acknowledgment: %q", extra)
	} else if netErr, ok := err.(interface{ Timeout() bool }); !ok || !netErr.Timeout() {
		t.Fatalf("reading before acknowledgment: %v", err)
	}
	if err := cmdPeer.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-disconnectDone:
		t.Fatalf("disconnect returned before acknowledgment: %v", err)
	case err := <-modemDone:
		t.Fatalf("modem close returned before acknowledgment: %v", err)
	default:
	}
	if _, err := fmt.Fprint(cmdPeer, "DISCONNECTED\r"); err != nil {
		t.Fatal(err)
	}
	for name, done := range map[string]<-chan error{
		"disconnect": disconnectDone, "session close": sessionDone, "modem close": modemDone,
	} {
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, ErrModemClosed) {
				t.Fatalf("%s: %v", name, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s did not finish", name)
		}
	}
	if !ptt.stopped() {
		t.Fatal("modem close did not request PTT off")
	}
	if extra, err := io.ReadAll(reader); err != nil || len(extra) != 0 {
		t.Fatalf("unexpected commands after acknowledgment: %q, %v", extra, err)
	}
}

func TestDisconnectCanBeRequestedForNextSession(t *testing.T) {
	modem, _, cmdPeer, reader, _ := connectedTestSession(t)
	disconnect := func() {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- modem.Disconnect() }()
		expectShutdownCommand(t, reader, "DISCONNECT")
		if _, err := fmt.Fprint(cmdPeer, "DISCONNECTED\r"); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("disconnect did not finish")
		}
	}
	disconnect()
	dialDone := make(chan error, 1)
	go func() {
		_, err := modem.DialURL(&transport.URL{Scheme: "varafm", Target: "N1TEST"})
		dialDone <- err
	}()
	expectShutdownCommand(t, reader, "CONNECT N0CALL N1TEST")
	if _, err := fmt.Fprint(cmdPeer, "CONNECTED N0CALL N1TEST 2300\r"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-dialDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second dial did not complete")
	}
	disconnect()
}
