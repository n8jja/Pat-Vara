package vara

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"dario.cat/mergo"
	"github.com/la5nta/wl2k-go/transport"
)

const network = "vara"

var ErrModemClosed = errors.New("modem closed")

var errNotImplemented = errors.New("not implemented")

// ModemConfig defines configuration options for connecting with the VARA modem program.
type ModemConfig struct {
	// Host on the network which is hosting VARA; defaults to `localhost`
	Host string
	// CmdPort is the TCP port on which to reach VARA; defaults to 8300
	CmdPort int
	// DataPort is the TCP port on which to exchange over-the-air payloads with VARA;
	// defaults to 8301
	DataPort int
}

var defaultConfig = ModemConfig{
	Host:     "localhost",
	CmdPort:  8300,
	DataPort: 8301,
}

type Modem struct {
	scheme         string
	myCall         string
	config         ModemConfig
	bandwidth      string
	cmdConn        *net.TCPConn
	dataConn       *net.TCPConn
	cmdDone        chan struct{}
	busy           bool
	busyFunc       BusyFunc
	cmds           pubSub
	inboundConns   chan *conn
	connectedState connectedState
	rig            transport.PTTController

	bufferCount   *bufferCount
	closeOnce     sync.Once
	cmdWriteMu    sync.Mutex
	disconnecting bool // guarded by cmdWriteMu
	closedMu      sync.RWMutex
	closed        bool
}

type connectedState int32

const (
	connected connectedState = iota
	disconnected
	connecting
)

var bandwidths = []string{"500", "2300", "2750"}

func Bandwidths() []string {
	return bandwidths
}

// NewModem initializes configuration for a new VARA modem client stub.
func NewModem(scheme string, myCall string, config ModemConfig) (*Modem, error) {
	// Back-fill empty config values with defaults
	if err := mergo.Merge(&config, defaultConfig); err != nil {
		return nil, err
	}
	m := &Modem{
		scheme:         scheme,
		myCall:         myCall,
		config:         config,
		busy:           false,
		cmds:           newPubSub(),
		cmdDone:        make(chan struct{}),
		inboundConns:   make(chan *conn),
		connectedState: disconnected,
		bufferCount:    newBufferCount(),
	}
	if err := m.start(); err != nil {
		m.cmds.Close()
		return nil, err
	}
	return m, nil
}

// BusyFunc is a function that is called when the dialed channel is busy.
//
// If the channel is busy, the dialer blocks on this function call until it returns.
// The provided context is cancelled if/when the channel clears.
// The return value determines if the dialer should abort or continue dialing.
type BusyFunc func(context.Context) (abort bool)

// SetBusyFunc sets the function that will be called if the channel is busy when dialing.
func (m *Modem) SetBusyFunc(fn BusyFunc) { m.busyFunc = fn }

// Start establishes TCP connections with the VARA modem program. This must be called before
// sending commands to the modem.
func (m *Modem) start() (err error) {
	defer func() {
		if err != nil {
			if m.dataConn != nil {
				m.dataConn.Close()
			}
			if m.cmdConn != nil {
				m.cmdConn.Close()
			}
		}
	}()

	// Open command port TCP connection
	m.cmdConn, err = m.connectTCP("command", m.config.CmdPort)
	if err != nil {
		return err
	}

	// Open the data port TCP connection
	m.dataConn, err = m.connectTCP("data", m.config.DataPort)
	if err != nil {
		return err
	}

	// Select public
	if err := m.writeCmd("PUBLIC ON"); err != nil {
		return err
	}
	// CWID enable
	if m.scheme == "varahf" {
		if err := m.writeCmd("CWID ON"); err != nil {
			return err
		}
	}
	// Set compression
	if err := m.writeCmd("COMPRESSION TEXT"); err != nil {
		return err
	}
	// Set MYCALL
	if err := m.writeCmd(fmt.Sprintf("MYCALL %s", m.myCall)); err != nil {
		return err
	}
	// Listen off
	if err := m.writeCmd("LISTEN OFF"); err != nil {
		return err
	}

	// Start listening for incoming VARA commands
	go m.cmdListen()
	return nil
}

// SetBandwidth sets the default bandwidth for outbound and inbound connections.
func (m *Modem) SetBandwidth(bandwidth string) error {
	if err := m.setBandwidth(bandwidth); err != nil {
		return err
	}
	// Save this so we can revert on disconnect in case it's changed via connect uri parameter
	m.bandwidth = bandwidth
	return nil
}

// Idle returns true if the modem is not in a connecting or connected state.
func (m *Modem) Idle() bool {
	return m.state() == disconnected
}

// Close closes the RF and then the TCP connections to the VARA modem. Blocks until finished.
func (m *Modem) Close() error {
	return m.closeWithTimeout(time.Minute)
}

func (m *Modem) closeWithTimeout(timeout time.Duration) error {
	m.closeOnce.Do(func() {
		m.markClosed()
		defer func() {
			m.cmdConn.Close()
			m.cmds.Close()
			<-m.cmdDone
			close(m.inboundConns)
			m.dataConn.Close()
			m.sendPTT(false)
		}()

		if m.state() != disconnected {
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			connectChange, unsubscribe, subscribed := m.cmds.subscribeUntil(ctx.Done(), "DISCONNECTED", "CONNECTED")
			defer unsubscribe()
			if !subscribed {
				m.writeCmdDuringClose("ABORT")
				m.handleDisconnected()
				return
			}
			// Subscribe before checking state: a concurrent session close may
			// already have requested or completed the disconnect.
			waiting, err := m.requestDisconnect(true)
			if err != nil {
				// The command connection is unavailable; cleanup closes subscribers.
				m.handleDisconnected()
				return
			}
			if !waiting {
				return
			}
			select {
			case res, ok := <-connectChange:
				if ok && res != "DISCONNECTED" {
					log.Println("Disconnect failed, aborting!")
					m.writeCmdDuringClose("ABORT")
					m.handleDisconnected()
				}
			case <-m.cmdDone:
				// The command connection closed before an acknowledgment.
				m.handleDisconnected()
			case <-ctx.Done():
				m.writeCmdDuringClose("ABORT")
				m.handleDisconnected()
			}
		}
	})
	return nil
}

func (m *Modem) connectTCP(name string, port int) (*net.TCPConn, error) {
	debugPrint("Connecting %s", name)
	cmdAddr, err := net.ResolveTCPAddr("tcp", fmt.Sprintf("%s:%d", m.config.Host, port))
	if err != nil {
		return nil, fmt.Errorf("couldn't resolve VARA %s address: %w", name, err)
	}
	conn, err := net.DialTCP("tcp", nil, cmdAddr)
	if err != nil {
		return nil, fmt.Errorf("couldn't connect to VARA %s port: %w", name, err)
	}
	return conn, nil
}

func disconnectTCP(name string, port *net.TCPConn) *net.TCPConn {
	if port == nil {
		return nil
	}
	_ = port.Close()
	debugPrint("disonnected %s", name)
	return nil
}

// wrapper around m.cmdConn.Write
func (m *Modem) writeCmd(cmd string) error {
	m.cmdWriteMu.Lock()
	defer m.cmdWriteMu.Unlock()
	debugPrint3("writing cmd: %v", cmd)
	if m.isClosed() {
		return ErrModemClosed
	}
	return m.writeCommand(cmd)
}

// requestDisconnect starts at most one disconnect for the current link. Callers
// must subscribe to DISCONNECTED before calling it, then wait when it returns true.
func (m *Modem) requestDisconnect(duringClose bool) (bool, error) {
	m.cmdWriteMu.Lock()
	defer m.cmdWriteMu.Unlock()
	if m.state() == disconnected {
		return false, nil
	}
	if m.disconnecting {
		return true, nil
	}
	if !duringClose && m.isClosed() {
		return false, ErrModemClosed
	}
	if err := m.writeCommand("DISCONNECT"); err != nil {
		return false, err
	}
	m.disconnecting = true
	return true, nil
}

// writeCmdDuringClose sends shutdown commands after the modem is marked closed.
func (m *Modem) writeCmdDuringClose(cmd string) error {
	m.cmdWriteMu.Lock()
	defer m.cmdWriteMu.Unlock()
	return m.writeCommand(cmd)
}

func (m *Modem) writeCommand(cmd string) error {
	m.cmdConn.SetWriteDeadline(time.Now().Add(time.Second * 5))
	_, err := m.cmdConn.Write([]byte(cmd + "\r"))
	if err != nil {
		m.markClosed()
		m.cmdConn.Close()
		debugPrint3("writeCmd err: %v", err)
	}
	return err
}

// goroutine listening for incoming commands
func (m *Modem) cmdListen() {
	defer m.Close()
	defer close(m.cmdDone)
	buf := make([]byte, 1<<16)
	for {
		// VARA spec says it sends IAMALIVE every 60 seconds, so if we have not heard anything
		// for 2 minutes, assume we have lost connection and close the modem.
		m.cmdConn.SetReadDeadline(time.Now().Add(2 * time.Minute))
		l, err := m.cmdConn.Read(buf)
		if err != nil {
			if m.state() != disconnected {
				log.Println("VARA modem disconnected unexpectedly!")
			}
			debugPrint("cmdListen err: %v", err)
			m.cmdConn.Close() // Make sure any attempts to write to the connection fails hard.
			return
		}
		cmds := strings.Split(string(buf[:l]), "\r")
		for _, c := range cmds {
			if c == "" {
				continue
			}
			m.handleCmd(c)
			m.cmds.Publish(c)
		}
	}
}

// handleCmd handles one command coming from the VARA modem. It returns true if listening should
// continue or false if listening should stop.
func (m *Modem) handleCmd(c string) {
	debugPrint("got cmd: %v", c)
	switch c {
	case "PTT ON":
		// VARA wants to start TX; send that to the PTTController
		m.sendPTT(true)
	case "PTT OFF":
		// VARA wants to stop TX; send that to the PTTController
		m.sendPTT(false)
	case "BUSY ON":
		m.busy = true
	case "BUSY OFF":
		m.busy = false
	case "OK", "WRONG":
		// nothing to do
	case "IAMALIVE":
		// nothing to do
	case "PENDING":
		// nothing to do
	case "CANCELPENDING":
		// nothing to do
	case "LINK UNREGISTERED", "LINK REGISTERED":
		// nothing to do
	case "ENCRYPTION DISABLED", "ENCRYPTION READY":
		// nothing to do
	case "UNENCRYPTED LINK", "ENCRYPTED LINK":
		// nothing to do
	case "DISCONNECTED":
		m.handleDisconnected()
	default:
		if strings.HasPrefix(c, "BUFFER ") {
			m.bufferCount.set(parseBuffer(c))
			break
		}
		if strings.HasPrefix(c, "CONNECTED ") {
			m.handleConnected(c)
			break
		}
		if strings.HasPrefix(c, "REGISTERED") {
			parts := strings.Split(c, " ")
			if len(parts) > 1 {
				log.Printf("VARA full speed available, registered to %s", parts[1])
			}
			break
		}
		if strings.HasPrefix(c, "VERSION") {
			break
		}
		debugPrint("got a vara command I wasn't expecting: %q", c)
	}
}

func (m *Modem) sendPTT(on bool) {
	if m.rig != nil {
		_ = m.rig.SetPTT(on)
	}
}

func (m *Modem) handleDisconnected() {
	m.cmdWriteMu.Lock()
	m.setState(disconnected)
	m.disconnecting = false
	m.cmdWriteMu.Unlock()
	m.bufferCount.reset()       // reset buffer count in case we had outstanding frames
	m.setBandwidth(m.bandwidth) // reset bandwidth to default in case it was changed
}

func (m *Modem) handleConnected(cmd string) {
	m.setState(connected)
	parts := strings.Split(cmd, " ")
	if len(parts) < 3 {
		panic(fmt.Sprintf("unexpected CONNECTED command: %q", cmd))
	}
	switch src, dst := parts[1], parts[2]; {
	case src == m.myCall:
		// Handled by DialURL through pubsub.
	case dst == m.myCall:
		select {
		case m.inboundConns <- m.newConn(src):
		default:
			debugPrint("no one is calling Accept() at this time. dropping connection from %s", src)
			m.writeCmd("DISCONNECT")
		}
	default:
		panic(fmt.Sprintf("unhandled CONNECTED cmd: %q", cmd))
	}
}

func (m *Modem) Ping() bool {
	return !m.isClosed()
}

func (m *Modem) isClosed() bool {
	m.closedMu.RLock()
	defer m.closedMu.RUnlock()
	return m.closed
}

func (m *Modem) markClosed() {
	m.closedMu.Lock()
	defer m.closedMu.Unlock()
	m.closed = true
}

func (m *Modem) state() connectedState {
	return connectedState(atomic.LoadInt32((*int32)(&m.connectedState)))
}

func (m *Modem) setState(state connectedState) {
	atomic.StoreInt32((*int32)(&m.connectedState), int32(state))
}

func (m *Modem) Version() (string, error) {
	resp, cancel := m.cmds.Subscribe("VERSION", "WRONG")
	defer cancel()
	if err := m.writeCmd("VERSION"); err != nil {
		return "", err
	}
	str := <-resp
	if str == "WRONG" {
		return "", errors.New("VERSION not implemented")
	}
	return strings.TrimPrefix(str, "VERSION "), nil
}
