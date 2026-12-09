package logging

import (
	"github.com/router-for-me/CLIProxyAPI/v8/internal/reqlogdb"
	log "github.com/sirupsen/logrus"
)

// LogCall queues one upstream call for the calls table. Like request rows, a
// call is dropped with a warning when the writer queue is full; it never
// waits for the writer.
func (l *SQLiteRequestLogger) LogCall(c *reqlogdb.Call) {
	select {
	case l.queue <- writeBatch{calls: []*reqlogdb.Call{c}}:
	default:
		log.Warnf("request log: writer queue full, dropped a call of %s request_id=%s", c.Model, c.RequestID)
	}
}
