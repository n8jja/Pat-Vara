package vara

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"runtime"
	"runtime/pprof"
	"strings"
	"testing"
	"time"
)

func closedPort(t *testing.T) int {
	t.Helper()
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	return port
}

func publisherCount() int {
	var b bytes.Buffer
	pprof.Lookup("goroutine").WriteTo(&b, 2)
	return strings.Count(b.String(), "github.com/n8jja/Pat-Vara/vara.newPubSub.func1")
}

func TestFailedStartupDoesNotRetainPublishers(t *testing.T) {
	before := publisherCount()
	port := closedPort(t)
	for i := 0; i < 200; i++ {
		modem, err := NewModem("varahf", "N0CALL", ModemConfig{Host: "127.0.0.1", CmdPort: port})
		if err == nil {
			modem.Close()
			t.Fatal("expected command port connection to fail")
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		runtime.GC()
		if got := publisherCount(); got <= before {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("publisher goroutines: before %d, after %d", before, got)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDataPortFailureClosesCommandConnection(t *testing.T) {
	dataPort := closedPort(t)
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	result := make(chan error, 1)
	go func() {
		_, err := NewModem("varahf", "N0CALL", ModemConfig{Host: "127.0.0.1", CmdPort: ln.Addr().(*net.TCPAddr).Port, DataPort: dataPort})
		result <- err
	}()
	peer, err := ln.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	if err := <-result; err == nil {
		t.Fatal("expected data port connection to fail")
	}
	peer.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := peer.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("command peer read: got %v, want EOF", err)
	}
}

func testListener(t *testing.T) *net.TCPListener {
	t.Helper()
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln
}

func acceptPeer(t *testing.T, ln *net.TCPListener) *net.TCPConn {
	t.Helper()
	if err := ln.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	peer, err := ln.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { peer.Close() })
	return peer
}

func TestStartupCommandFailureClosesBothConnections(t *testing.T) {
	cmdLn, dataLn := testListener(t), testListener(t)
	// Force writeCmd to fail after start has opened both connections. This
	// exercises its error cleanup without depending on TCP reset timing.
	m := &Modem{closed: true, config: ModemConfig{
		Host: "127.0.0.1", CmdPort: cmdLn.Addr().(*net.TCPAddr).Port,
		DataPort: dataLn.Addr().(*net.TCPAddr).Port,
	}}
	if err := m.start(); !errors.Is(err, ErrModemClosed) {
		t.Fatalf("start: got %v, want %v", err, ErrModemClosed)
	}
	for _, endpoint := range []struct {
		name string
		ln   *net.TCPListener
	}{{"command", cmdLn}, {"data", dataLn}} {
		t.Run(endpoint.name, func(t *testing.T) {
			peer := acceptPeer(t, endpoint.ln)
			if err := peer.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err := peer.Read(make([]byte, 1)); err != io.EOF {
				t.Fatalf("peer read: got %v, want EOF", err)
			}
		})
	}
}

func TestSuccessfulStartupKeepsConnectionsOpen(t *testing.T) {
	for _, tc := range []struct {
		scheme   string
		commands []string
	}{
		{"varahf", []string{"PUBLIC ON", "CWID ON", "COMPRESSION TEXT", "MYCALL N0CALL", "LISTEN OFF"}},
		{"varafm", []string{"PUBLIC ON", "COMPRESSION TEXT", "MYCALL N0CALL", "LISTEN OFF"}},
	} {
		t.Run(tc.scheme, func(t *testing.T) {
			cmdLn, dataLn := testListener(t), testListener(t)
			m, err := NewModem(tc.scheme, "N0CALL", ModemConfig{
				Host: "127.0.0.1", CmdPort: cmdLn.Addr().(*net.TCPAddr).Port,
				DataPort: dataLn.Addr().(*net.TCPAddr).Port,
			})
			if err != nil {
				t.Fatal(err)
			}
			cmdPeer, dataPeer := acceptPeer(t, cmdLn), acceptPeer(t, dataLn)
			if err := cmdPeer.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			reader := bufio.NewReader(cmdPeer)
			for _, want := range tc.commands {
				got, err := reader.ReadString('\r')
				if err != nil || got != want+"\r" {
					t.Fatalf("startup command: got %q, %v; want %q", got, err, want+"\r")
				}
			}
			if err := m.writeCmd("PUBLIC ON"); err != nil {
				t.Fatal(err)
			}
			if got, err := reader.ReadString('\r'); err != nil || got != "PUBLIC ON\r" {
				t.Fatalf("command after startup: got %q, %v", got, err)
			}
			if _, err := m.dataConn.Write([]byte("test")); err != nil {
				t.Fatal(err)
			}
			if err := dataPeer.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			buf := make([]byte, 4)
			if _, err := io.ReadFull(dataPeer, buf); err != nil || string(buf) != "test" {
				t.Fatalf("data: got %q, %v", buf, err)
			}
			// Closing the command peer lets cmdListen close the modem naturally.
			if err := cmdPeer.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err := dataPeer.Read(buf); err != io.EOF {
				t.Fatalf("data peer after command disconnect: got %v, want EOF", err)
			}
		})
	}
}
