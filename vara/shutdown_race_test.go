package vara

import (
	"io"
	"net"
	"testing"
	"time"
)

func TestConcurrentPingAndModemShutdown(t *testing.T) {
	cmdListener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer cmdListener.Close()
	dataListener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer dataListener.Close()

	modem, err := NewModem("varafm", "N0CALL", ModemConfig{
		Host: "127.0.0.1", CmdPort: cmdListener.Addr().(*net.TCPAddr).Port,
		DataPort: dataListener.Addr().(*net.TCPAddr).Port,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer modem.Close()
	cmdPeer, err := cmdListener.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	defer cmdPeer.Close()
	dataPeer, err := dataListener.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	defer dataPeer.Close()

	started, stop, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		close(started)
		defer close(finished)
		for {
			select {
			case <-stop:
				return
			default:
				modem.Ping()
			}
		}
	}()
	<-started
	err = modem.Close()
	close(stop)
	<-finished
	if err != nil {
		t.Fatal(err)
	}
	if modem.Ping() {
		t.Fatal("modem reports open after Close")
	}
	for _, peer := range []*net.TCPConn{cmdPeer, dataPeer} {
		if err := peer.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, peer); err != nil {
			t.Fatalf("waiting for closed modem connection: %v", err)
		}
	}
}
