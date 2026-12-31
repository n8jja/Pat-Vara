package vara

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/la5nta/wl2k-go/transport"
)

type shutdownPTT struct {
	mu     sync.Mutex
	states []bool
}

func (p *shutdownPTT) SetPTT(on bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.states = append(p.states, on)
	return nil
}

func (p *shutdownPTT) stopped() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.states) > 0 && !p.states[len(p.states)-1]
}

func connectedTestSession(t *testing.T) (*Modem, net.Conn, *net.TCPConn, *bufio.Reader, *shutdownPTT) {
	t.Helper()
	cmdListener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmdListener.Close() })
	dataListener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dataListener.Close() })
	modem, err := NewModem("varafm", "N0CALL", ModemConfig{
		Host: "127.0.0.1", CmdPort: cmdListener.Addr().(*net.TCPAddr).Port,
		DataPort: dataListener.Addr().(*net.TCPAddr).Port,
	})
	if err != nil {
		t.Fatal(err)
	}
	cmdPeer, err := cmdListener.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	dataPeer, err := dataListener.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmdPeer.Close(); dataPeer.Close(); modem.Close() })
	if err := cmdPeer.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(cmdPeer)
	for _, want := range []string{"PUBLIC ON", "COMPRESSION TEXT", "MYCALL N0CALL", "LISTEN OFF"} {
		line, err := reader.ReadString('\r')
		if err != nil || line != want+"\r" {
			t.Fatalf("startup command %q: got %q, %v", want, line, err)
		}
	}
	ptt := &shutdownPTT{}
	modem.SetPTT(ptt)
	type dialResult struct {
		conn net.Conn
		err  error
	}
	dialDone := make(chan dialResult, 1)
	go func() {
		conn, err := modem.DialURL(&transport.URL{Scheme: "varafm", Target: "N1TEST"})
		dialDone <- dialResult{conn: conn, err: err}
	}()
	line, err := reader.ReadString('\r')
	if err != nil || !strings.HasPrefix(line, "CONNECT N0CALL N1TEST") {
		t.Fatalf("dial command: %q, %v", line, err)
	}
	if _, err := fmt.Fprint(cmdPeer, "CONNECTED N0CALL N1TEST 2300\r"); err != nil {
		t.Fatal(err)
	}
	var session net.Conn
	select {
	case result := <-dialDone:
		if result.err != nil {
			t.Fatal(result.err)
		}
		session = result.conn
	case <-time.After(2 * time.Second):
		t.Fatal("dial did not complete")
	}
	return modem, session, cmdPeer, reader, ptt
}

func connectedTestModem(t *testing.T) (*Modem, *net.TCPConn, *bufio.Reader, *shutdownPTT) {
	t.Helper()
	modem, _, cmdPeer, reader, ptt := connectedTestSession(t)
	return modem, cmdPeer, reader, ptt
}

func expectShutdownCommand(t *testing.T, reader *bufio.Reader, want string) {
	t.Helper()
	line, err := reader.ReadString('\r')
	if err != nil || line != want+"\r" {
		t.Fatalf("shutdown command: got %q, %v; want %q", line, err, want)
	}
}

func waitForModemClose(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("modem close did not finish")
	}
}

func TestModemCloseDisconnectsActiveSession(t *testing.T) {
	modem, cmdPeer, reader, ptt := connectedTestModem(t)
	closeDone := make(chan error, 1)
	go func() { closeDone <- modem.Close() }()
	expectShutdownCommand(t, reader, "DISCONNECT")
	if modem.Ping() {
		t.Fatal("modem reports open during shutdown")
	}
	if _, err := fmt.Fprint(cmdPeer, "IAMALIVE\r"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-closeDone:
		t.Fatalf("close returned before disconnect acknowledgment: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	if _, err := fmt.Fprint(cmdPeer, "DISCONNECTED\r"); err != nil {
		t.Fatal(err)
	}
	waitForModemClose(t, closeDone)
	if !ptt.stopped() {
		t.Fatal("shutdown did not request PTT off")
	}
}

func TestModemCloseHandlesLostCommandConnection(t *testing.T) {
	modem, cmdPeer, reader, ptt := connectedTestModem(t)
	closeDone := make(chan error, 1)
	go func() { closeDone <- modem.Close() }()
	expectShutdownCommand(t, reader, "DISCONNECT")
	if err := cmdPeer.Close(); err != nil {
		t.Fatal(err)
	}
	waitForModemClose(t, closeDone)
	if !ptt.stopped() {
		t.Fatal("shutdown did not request PTT off")
	}
}

func TestModemCloseTimeoutAbortsAndStopsPTT(t *testing.T) {
	modem, _, reader, ptt := connectedTestModem(t)
	closeDone := make(chan error, 1)
	go func() { closeDone <- modem.closeWithTimeout(50 * time.Millisecond) }()
	expectShutdownCommand(t, reader, "DISCONNECT")
	expectShutdownCommand(t, reader, "ABORT")
	waitForModemClose(t, closeDone)
	if !ptt.stopped() {
		t.Fatal("shutdown did not request PTT off")
	}
	if !modem.Idle() {
		t.Fatal("modem remains connected after abort")
	}
}

func TestModemCloseHandlesCommandWriteFailure(t *testing.T) {
	modem, _, _, ptt := connectedTestModem(t)
	if err := modem.cmdConn.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	closeDone := make(chan error, 1)
	go func() { closeDone <- modem.Close() }()
	waitForModemClose(t, closeDone)
	if !ptt.stopped() {
		t.Fatal("shutdown did not request PTT off after a write failure")
	}
}

func TestModemCloseWithBlockedSubscriber(t *testing.T) {
	modem, _, reader, ptt := connectedTestModem(t)
	_, cancel := modem.cmds.Subscribe("STUCK")
	defer cancel()
	modem.cmds.Publish("STUCK 1")
	blocked := make(chan struct{})
	go func() { modem.cmds.Publish("STUCK 2"); close(blocked) }()
	select {
	case <-blocked:
		t.Fatal("publisher did not block on the full subscriber")
	case <-time.After(30 * time.Millisecond):
	}
	closeDone := make(chan error, 1)
	go func() { closeDone <- modem.closeWithTimeout(50 * time.Millisecond) }()
	expectShutdownCommand(t, reader, "ABORT")
	waitForModemClose(t, closeDone)
	select {
	case <-blocked:
	case <-time.After(time.Second):
		t.Fatal("publisher remained blocked after shutdown")
	}
	if !ptt.stopped() {
		t.Fatal("shutdown did not request PTT off with a blocked subscriber")
	}
}

func TestPubSubCloseUnblocksPublish(t *testing.T) {
	pub := newPubSub()
	messages, cancel := pub.Subscribe()
	defer cancel()
	pub.Publish("first")
	published := make(chan struct{})
	go func() { pub.Publish("second"); close(published) }()
	pub.Close()
	select {
	case <-published:
	case <-time.After(time.Second):
		t.Fatal("publisher blocked after close")
	}
	for range messages {
	}
	after, cancelAfter := pub.Subscribe()
	defer cancelAfter()
	select {
	case _, ok := <-after:
		if ok {
			t.Fatal("subscription should be closed")
		}
	case <-time.After(time.Second):
		t.Fatal("subscription blocked after close")
	}
}
