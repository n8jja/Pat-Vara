package vara

import "strings"

func (m *Modem) setDialCall(call string) {
	m.dialMu.Lock()
	defer m.dialMu.Unlock()
	m.dialCall = call
}

func (m *Modem) isDialCall(call string) bool {
	m.dialMu.Lock()
	defer m.dialMu.Unlock()
	return m.dialCall != "" && strings.EqualFold(call, m.dialCall)
}
