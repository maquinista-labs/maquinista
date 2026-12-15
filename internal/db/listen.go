package db

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// DefaultListenPoll is the fallback wake interval for NOTIFY loops. Every
// long-lived listener drains on connect and after each poll, so a missed
// notification (reconnect window, dropped backend) is healed within one tick.
const DefaultListenPoll = 10 * time.Second

// NotifyLoop owns a dedicated raw Postgres connection for LISTEN — never a
// pgxpool slot. Long-lived listeners that held a pool connection permanently
// consumed the pool budget and, when PostgreSQL terminated the backend, the
// listener goroutine exited without reconnecting. This loop reconnects with
// bounded backoff until ctx is cancelled, and drains work after every
// reconnect so notifications lost while disconnected are caught by the
// poll/claim path.
type NotifyLoop struct {
	// ConnConfig is the base connection config (normally
	// pool.Config().ConnConfig). The connection is opened outside the pool.
	ConnConfig *pgx.ConnConfig
	// Channels are LISTENed in order on every connection.
	Channels []string
	// Poll bounds WaitForNotification and doubles as the work-drain cadence.
	// <= 0 means DefaultListenPoll.
	Poll time.Duration
	// Drain claims/processes work until no more is immediately available. It
	// is called once on connect and after every notification or poll
	// timeout. Errors should be logged by Drain; the loop stays alive.
	Drain func(context.Context)
}

// Run blocks until ctx is cancelled. Connection failures are logged and
// retried; a terminated backend reconnects instead of silently disabling
// the listener.
func (l NotifyLoop) Run(ctx context.Context) error {
	if l.ConnConfig == nil {
		return errors.New("db: NotifyLoop requires ConnConfig")
	}
	if len(l.Channels) == 0 {
		return errors.New("db: NotifyLoop requires at least one channel")
	}
	poll := l.Poll
	if poll <= 0 {
		poll = DefaultListenPoll
	}

	attempt := 0
	for {
		connected, err := l.listenOnce(ctx, poll)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if connected {
			attempt = 0
		}
		attempt++
		delay := listenBackoff(attempt)
		log.Printf("db listener %s: connection lost (%v), reconnecting in %v (attempt %d)",
			strings.Join(l.Channels, ","), err, delay, attempt)

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

// listenOnce establishes one dedicated connection and services notifications
// until it fails or ctx is cancelled. connected reports whether the LISTEN
// statements succeeded on this attempt (so backoff resets after a healthy
// connection, even if it dies later).
func (l NotifyLoop) listenOnce(ctx context.Context, poll time.Duration) (bool, error) {
	conn, err := pgx.ConnectConfig(ctx, l.ConnConfig)
	if err != nil {
		return false, fmt.Errorf("connect: %w", err)
	}
	defer conn.Close(context.Background())

	for _, channel := range l.Channels {
		stmt, err := listenStatement(channel)
		if err != nil {
			return false, err
		}
		if _, err := conn.Exec(ctx, stmt); err != nil {
			return true, fmt.Errorf("%s: %w", stmt, err)
		}
	}

	for {
		if l.Drain != nil {
			l.Drain(ctx)
		}

		waitCtx, cancel := context.WithTimeout(ctx, poll)
		_, waitErr := conn.WaitForNotification(waitCtx)
		cancel()
		if ctx.Err() != nil {
			return true, ctx.Err()
		}
		if waitErr != nil && !errors.Is(waitErr, context.DeadlineExceeded) {
			return true, fmt.Errorf("wait notify: %w", waitErr)
		}
	}
}

// listenStatement renders LISTEN without quoting — channels are compile-time
// constants and the unquoted form is what operators see in pg_stat_activity
// (`LISTEN agent_inbox_new`, the MAQ-372 leak signature). Validate chars so a
// future dynamic channel cannot inject SQL.
func listenStatement(channel string) (string, error) {
	if channel == "" {
		return "", errors.New("db: empty LISTEN channel")
	}
	for i, r := range channel {
		alpha := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '_'
		digit := r >= '0' && r <= '9'
		if !alpha && !(i > 0 && digit) {
			return "", fmt.Errorf("db: invalid LISTEN channel %q", channel)
		}
	}
	return "LISTEN " + channel, nil
}

func listenBackoff(attempt int) time.Duration {
	// 1s, 2s, 4s, 8s, 16s, then 30s — fast enough to recover a restarted
	// Postgres promptly, slow enough that a down database does not log-storm.
	if attempt < 1 {
		attempt = 1
	}
	delay := time.Second << minInt(attempt-1, 4)
	if delay > 30*time.Second {
		delay = 30 * time.Second
	}
	return delay
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
