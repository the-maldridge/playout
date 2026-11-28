package hub

import (
	"io"
	"log/slog"
	"time"
)

// Default timings.
const (
	DefaultHelloTimeout  = 10 * time.Second
	DefaultReadyTimeout  = 5 * time.Second
	DefaultKeepalive     = 10 * time.Second
	DefaultWriteTimeout  = 10 * time.Second
	DefaultSeenInterval  = time.Minute
	DefaultQueueLimit    = 64
	DefaultReadLimitByte = 64 << 10
)

type options struct {
	log          *slog.Logger
	clock        func() time.Time
	seenFn       SeenFunc
	helloTimeout time.Duration
	readyTimeout time.Duration
	keepalive    time.Duration
	writeTimeout time.Duration
	seenInterval time.Duration
	queueLimit   int
}

func defaults() options {
	return options{
		log:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		clock:        time.Now,
		helloTimeout: DefaultHelloTimeout,
		readyTimeout: DefaultReadyTimeout,
		keepalive:    DefaultKeepalive,
		writeTimeout: DefaultWriteTimeout,
		seenInterval: DefaultSeenInterval,
		queueLimit:   DefaultQueueLimit,
	}
}

// Option configures a Hub.
type Option func(*options)

// WithLogger sets the logger. The default discards.
func WithLogger(l *slog.Logger) Option {
	return func(o *options) {
		if l != nil {
			o.log = l
		}
	}
}

// WithClock sets the server clock used for pong replies and commit times.
func WithClock(now func() time.Time) Option {
	return func(o *options) {
		if now != nil {
			o.clock = now
		}
	}
}

// WithSeen sets the function told when displays were last heard from,
// typically one that persists Display.LastSeen.
func WithSeen(fn SeenFunc) Option { return func(o *options) { o.seenFn = fn } }

// WithReadyTimeout sets how long Switch waits for ready (default 5 s).
func WithReadyTimeout(d time.Duration) Option {
	return positive(d, func(o *options) { o.readyTimeout = d })
}

// WithHelloTimeout sets how long a new connection has to send hello.
func WithHelloTimeout(d time.Duration) Option {
	return positive(d, func(o *options) { o.helloTimeout = d })
}

// WithKeepalive sets the WebSocket ping interval; a ping unanswered within
// the same interval closes the connection.
func WithKeepalive(d time.Duration) Option { return positive(d, func(o *options) { o.keepalive = d }) }

// WithWriteTimeout bounds each message write.
func WithWriteTimeout(d time.Duration) Option {
	return positive(d, func(o *options) { o.writeTimeout = d })
}

// WithSeenInterval sets how often, at most, SeenFunc runs for a connected
// display.
func WithSeenInterval(d time.Duration) Option {
	return positive(d, func(o *options) { o.seenInterval = d })
}

// WithQueueLimit sets how many messages may wait for a slow display before
// it is disconnected.
func WithQueueLimit(n int) Option {
	return func(o *options) {
		if n > 0 {
			o.queueLimit = n
		}
	}
}

func positive(d time.Duration, set Option) Option {
	return func(o *options) {
		if d > 0 {
			set(o)
		}
	}
}
