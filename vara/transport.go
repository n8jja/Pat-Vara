package vara

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
	"unicode"

	"github.com/la5nta/wl2k-go/transport"
)

// Implementations for various wl2k-go/transport interfaces.

func (m *Modem) DialURL(url *transport.URL) (net.Conn, error) {
	return m.DialURLContext(context.Background(), url)
}

// DialURLContext dials varafm/varahf URLs with cancellation support.
//
// If the context is cancelled while dialing, the connection may be closed gracefully before returning an error.
// Use Abort() for immediate cancellation of a dial operation.
func (m *Modem) DialURLContext(ctx context.Context, url *transport.URL) (net.Conn, error) {
	if url.Scheme != m.scheme {
		return nil, transport.ErrUnsupportedScheme
	}
	if m.closed {
		return nil, ErrModemClosed
	}

	// TODO: Handle race condition here. Should prevent concurrent dialing.
	if m.connectedState != disconnected {
		return nil, errors.New("modem busy")
	}
	myCall := m.myCall
	if url.User != nil && url.User.Username() != "" {
		myCall = url.User.Username()
	}
	if strings.IndexFunc(myCall, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return nil, errors.New("invalid source callsign")
	}

	// Set temporary bandwidth from the URL
	// This is reset on disconnect by handleCmd.
	if err := m.setBandwidth(url.Params.Get("bw")); err != nil {
		return nil, err
	}

	// TODO: Why? What does this do?
	if m.scheme == "varahf" {
		// VaraHF only - Winlink or P2P?
		p2p := url.Params.Get("p2p") == "true"
		if p2p {
			if err := m.writeCmd("P2P SESSION"); err != nil {
				return nil, err
			}
		} else {
			if err := m.writeCmd("WINLINK SESSION"); err != nil {
				return nil, err
			}
		}
	}

	// Handle busy channel with BusyFunc if provided.
	if m.busyFunc != nil {
		if abort := m.waitIfBusy(ctx, m.busyFunc); abort {
			return nil, fmt.Errorf("aborted while waiting for clear channel")
		}
	}

	// Start connecting
	m.connectedState = connecting
	cmds, cancel := m.cmds.Subscribe("CONNECTED", "DISCONNECTED")
	defer cancel()
	m.setDialCall(myCall)
	defer m.setDialCall("")
	if err := m.writeCmd(fmt.Sprintf("CONNECT %s %s", myCall, url.Target)); err != nil {
		return nil, err
	}

	// Handle context cancellation
	// VARA does not always accept DISCONNECT while dialing, so we might end up returning
	// a connection even after DISCONNECT is sent.
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			debugPrint("context cancellation - sending disconnect command...")
			m.writeCmd("DISCONNECT")
		case <-done:
			debugPrint("dial completed - context cancellation no longer possible")
		}
	}()

	// Block until connected state is updated
	switch cmd, ok := <-cmds; {
	case !ok:
		return nil, ErrModemClosed
	case strings.HasPrefix(cmd, "CONNECTED"):
		// TODO: What if this coincidentally was an inbound connection, or a connection dialed concurrently by another goroutine?
		//         Should the newState include remote address?
		//         Or maybe the complete command string instead of this enum?
		// Hand the VARA data TCP port to the client code
		conn := m.newConn(url.Target)
		conn.localCall = myCall
		return conn, nil
	case ctx.Err() != nil:
		// DISCONNECTED after context cancellation.
		return nil, ctx.Err()
	default:
		// DISCONNECTED for some other reason. Most likely a timeout.
		return nil, errors.New("connect timeout")
	}
}

// Disconnect gracefully closes any active connection, blocking until the link is disconnected.
//
// If the modem is not connected, this is a no-op.
func (m *Modem) Disconnect() error {
	ack, cancel := m.cmds.Subscribe("DISCONNECTED")
	defer cancel()
	if m.connectedState == disconnected {
		return nil
	}
	if err := m.writeCmd("DISCONNECT"); err != nil {
		return err
	}
	<-ack
	return nil
}

// Abort disconnects the link immediately.
func (m *Modem) Abort() error {
	err := m.writeCmd("ABORT")
	// VARA does not send a DISCONNECTED state change after ABORT if it's
	// already in the process of disconnecting, so we have to fake it.
	m.cmds.Publish("DISCONNECTED")
	m.handleDisconnected()
	return err
}

func (m *Modem) setBandwidth(bw string) error {
	if bw == "" {
		return nil
	}
	if !contains(bandwidths, bw) {
		return fmt.Errorf("bandwidth %s not supported", bw)
	}
	return m.writeCmd("BW" + bw)
}

func contains(c []string, s string) bool {
	for _, e := range c {
		if e == s {
			return true
		}
	}
	return false
}

// Busy returns true if the channel is not clear.
func (m *Modem) Busy() bool {
	return m.busy
}

// SetPTT injects the PTTController (probably hooked to a transceiver) that should be controlled by
// the modem.
//
// If nil, the PTT request from the TNC is ignored. VOX may still work.
func (m *Modem) SetPTT(ptt transport.PTTController) {
	m.rig = ptt
}

// waitIfBusy waits for signal from the BusyFunc if the channel is busy.
func (m *Modem) waitIfBusy(ctx context.Context, busyFunc BusyFunc) (abort bool) {
	if !m.Busy() {
		return false
	}

	// Start a goroutine to cancel the context if/when the channel clears
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		defer cancel()
		for m.Busy() && ctx.Err() == nil {
			time.Sleep(300 * time.Millisecond)
		}
	}()

	// Block until busyFunc returns
	return busyFunc(ctx)
}
