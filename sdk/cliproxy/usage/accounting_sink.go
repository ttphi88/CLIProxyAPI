package usage

// Phi's fork: the key spend meter (internal/keyspend) sees each published
// record inline, before the plugin queue, so a finished call counts before
// the next admission.

import "context"

type accountingHolder struct{ sink func(context.Context, Record) }

// SetAccountingSink installs the single inline sink and returns its detach.
// Publish calls it synchronously for every record except state-only ones, so
// it must not block.
func (m *Manager) SetAccountingSink(sink func(context.Context, Record)) (detach func()) {
	holder := &accountingHolder{sink: sink}
	m.accounting.Store(holder)
	return func() { m.accounting.CompareAndSwap(holder, nil) }
}

func (m *Manager) accountUsage(ctx context.Context, record Record) {
	if h := m.accounting.Load(); h != nil && !record.Fail.StateOnly {
		h.sink(ctx, record)
	}
}
