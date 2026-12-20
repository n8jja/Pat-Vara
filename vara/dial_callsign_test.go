package vara

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/la5nta/wl2k-go/transport"
)

func TestDialURLSourceCall(t *testing.T) {
	for _, tc := range []struct {
		name, scheme, user, want string
	}{
		{"hf default", "varahf", "", "N0CALL"},
		{"hf radio only", "varahf", "N0CALL-T", "N0CALL-T"},
		{"hf lowercase override", "varahf", "n0call-t", "n0call-t"},
		{"fm override", "varafm", "N2TEST", "N2TEST"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmdLn, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer cmdLn.Close()
			dataLn, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer dataLn.Close()
			commands := make(chan string, 16)
			serverDone := make(chan struct{})
			go func() {
				defer close(serverDone)
				ctrl, err := cmdLn.AcceptTCP()
				if err != nil {
					return
				}
				defer ctrl.Close()
				data, err := dataLn.AcceptTCP()
				if err != nil {
					return
				}
				defer data.Close()
				reader := bufio.NewReader(ctrl)
				for {
					line, err := reader.ReadString('\r')
					if err != nil {
						return
					}
					line = strings.TrimSuffix(line, "\r")
					commands <- line
					switch {
					case strings.HasPrefix(line, "CONNECT "):
						parts := strings.Fields(line)
						fmt.Fprintf(ctrl, "CONNECTED %s %s\r", strings.ToUpper(parts[1]), parts[2])
					case line == "DISCONNECT":
						fmt.Fprint(ctrl, "DISCONNECTED\r")
						data.Close()
						return
					}
				}
			}()
			m, err := NewModem(tc.scheme, "N0CALL", ModemConfig{
				Host: "127.0.0.1", CmdPort: cmdLn.Addr().(*net.TCPAddr).Port,
				DataPort: dataLn.Addr().(*net.TCPAddr).Port,
			})
			if err != nil {
				t.Fatal(err)
			}
			u := &transport.URL{Scheme: tc.scheme, Target: "N1TEST"}
			if tc.user != "" {
				u.User = url.User(tc.user)
			}
			c, err := m.DialURL(u)
			if err != nil {
				t.Fatal(err)
			}
			if got := c.LocalAddr().String(); got != tc.want {
				t.Errorf("LocalAddr = %q, want %q", got, tc.want)
			}
			found := false
			for len(commands) > 0 {
				if <-commands == "CONNECT "+tc.want+" N1TEST" {
					found = true
				}
			}
			if !found {
				t.Errorf("CONNECT command did not contain %q", tc.want)
			}
			if err := c.Close(); err != nil && err != io.EOF {
				t.Error(err)
			}
			select {
			case <-serverDone:
			case <-time.After(3 * time.Second):
				t.Error("server did not stop")
			}
		})
	}
}

func TestDialURLRejectsControlCharactersInSourceCall(t *testing.T) {
	m := &Modem{scheme: "varahf", myCall: "N0CALL", connectedState: disconnected}
	u := &transport.URL{Scheme: "varahf", Target: "N1TEST", User: url.User("N0CALL\rDISCONNECT")}
	if _, err := m.DialURL(u); err == nil {
		t.Fatal("expected invalid callsign error")
	}
}
