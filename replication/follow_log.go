// follow_log.go keeps the log of an overload short. A follower whose write
// budget is full ends a stream, waits for room and follows again, and each
// namespace does that many times in a minute. One line for each on both sides
// would hide the lines that say something. So such a follow is a DEBUG line,
// and one INFO line counts them.
package replication

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"google.golang.org/grpc/metadata"
)

// followLogInterval is the shortest time between two lines with a count.
const followLogInterval = 30 * time.Second

// waitedKey marks a Subscribe that comes from a wait for room, for the
// leader's log. A leader that does not know it writes its INFO line.
const waitedKey = "statefs-follow-after-wait"

// sayWaited puts the mark on an outgoing Subscribe.
func sayWaited(ctx context.Context) context.Context {
	return metadata.AppendToOutgoingContext(ctx, waitedKey, "1")
}

// heardWaited says if an incoming Subscribe has the mark.
func heardWaited(ctx context.Context) bool {
	return len(metadata.ValueFromIncomingContext(ctx, waitedKey)) > 0
}

// followLog writes the lines of new follows. It is safe for use by many
// goroutines.
type followLog struct {
	log     *slog.Logger
	summary string // the message of the line with the count
	now     func() time.Time

	mu    sync.Mutex
	count int       // follows after a wait that no line has counted yet
	last  time.Time // when the last line with a count was written
}

func newFollowLog(log *slog.Logger, summary string) *followLog {
	return &followLog{log: log, summary: summary, now: time.Now}
}

// add logs one follow. waited says that it comes from a wait for room. The
// first of those gets its line with a count at once, so a short overload shows
// too. The next line comes with the first one after followLogInterval.
func (l *followLog) add(msg string, waited bool, attrs ...any) {
	if !waited {
		l.log.Info(msg, attrs...)
		return
	}

	l.log.Debug(msg, attrs...)
	if n := l.due(); n > 0 {
		l.log.Info(l.summary, "count", n)
	}
}

// due counts one follow and answers how many a line must report now, or zero.
func (l *followLog) due() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.count++
	now := l.now()
	if now.Sub(l.last) < followLogInterval {
		return 0
	}

	n := l.count
	l.count, l.last = 0, now
	return n
}
