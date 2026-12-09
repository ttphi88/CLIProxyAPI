package logging

import (
	"github.com/router-for-me/CLIProxyAPI/v8/internal/reqlogdb"
	log "github.com/sirupsen/logrus"
)

// LogCall queues one upstream call for the calls table, on the calls' own
// queue, which the request rows' writer drains. Like a request row, a call is
// dropped with a warning when its queue is full; it never waits for the
// writer.
func (l *SQLiteRequestLogger) LogCall(c *reqlogdb.Call) {
	select {
	case l.calls <- c:
	default:
		log.Warnf("request log: calls queue full, dropped a call of %s request_id=%s", c.Model, c.RequestID)
	}
}
