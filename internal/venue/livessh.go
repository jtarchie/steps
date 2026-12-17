package venue

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
)

// liveSSH is a session's ssh connection, dialled again when it drops: what a session made on the worker (a directory, volumes, a container) outlives the connection that made it.
type liveSSH struct {
	// mu guards client and ended alone: a daemon dialer reads them while its session holds its own lock.
	mu     sync.Mutex
	client *ssh.Client
	ended  <-chan struct{}
	// shut is a shared connection its registry hung up: a dial landing after it is hung up too.
	hungUp bool
	// dialing is one slot, so sessions sharing the connection that find it dead dial it once between them; made on first use, since a zero liveSSH must work.
	dialing chan struct{}
	// suspect is a command that failed without an exit, so the next one checks the connection first.
	suspect atomic.Bool
}

func (l *liveSSH) current() *ssh.Client {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.client
}

// adopt makes client the connection, and notes when it ends so the next command can dial again.
func (l *liveSSH) adopt(client *ssh.Client) {
	ended := keepAlive(client)

	l.mu.Lock()
	previous := l.client
	l.client, l.ended = client, ended
	shut := l.hungUp
	l.mu.Unlock()

	if shut {
		_ = client.Close()
	}

	// Ended or refused a probe, and nothing else holds it: closing it is what stops its keepalive and the drain loop riding it.
	if previous != nil {
		_ = previous.Close()
	}
}

// redial dials again when the connection ended, reporting whether it did; a connection never adopted is left to the session's own first dial.
func (l *liveSSH) redial(ctx context.Context, dial func(context.Context) (*ssh.Client, error)) (bool, error) {
	done, err := l.turn(ctx)
	if err != nil {
		return false, err
	}
	defer done()

	l.mu.Lock()
	ended := l.ended
	l.mu.Unlock()

	if ended == nil || !l.gone(ended) {
		return false, nil
	}

	client, err := dial(ctx)
	if err != nil {
		return false, err
	}

	l.adopt(client)

	return true, nil
}

// gone is whether the connection ended. A suspect one is asked once: the failed command and the connection reporting its end come from one drop, and the retry can arrive between them.
func (l *liveSSH) gone(ended <-chan struct{}) bool {
	select {
	case <-ended:
		return true
	default:
	}

	if !l.suspect.Swap(false) {
		return false
	}

	answered := make(chan error, 1)

	go func() {
		_, _, err := l.current().SendRequest("keepalive@openssh.com", true, nil)
		answered <- err
	}()

	select {
	case err := <-answered:
		return err != nil
	case <-ended:
		return true
	case <-time.After(keepaliveTimeout):
		// Slow is not dead: keepalive closes a connection that misses keepaliveMisses in a row, and ended says so.
		return false
	}
}

// connect dials only when there is no connection yet or the one there ended, so sessions sharing it dial once between them.
func (l *liveSSH) connect(ctx context.Context, dial func(context.Context) (*ssh.Client, error)) error {
	done, err := l.turn(ctx)
	if err != nil {
		return err
	}
	defer done()

	l.mu.Lock()
	ended := l.ended
	l.mu.Unlock()

	if ended != nil && !l.gone(ended) {
		return nil
	}

	client, err := dial(ctx)
	if err != nil {
		return err
	}

	l.adopt(client)

	return nil
}

// replace dials again in place of failed, unless another session already replaced it: a connection that answers keepalives can still carry nothing, and only a caller it failed knows.
func (l *liveSSH) replace(ctx context.Context, failed *ssh.Client, dial func(context.Context) (*ssh.Client, error)) error {
	done, err := l.turn(ctx)
	if err != nil {
		return err
	}
	defer done()

	if l.current() != failed {
		return nil
	}

	client, err := dial(ctx)
	if err != nil {
		return err
	}

	l.adopt(client)

	return nil
}

// turn waits for the dial slot under ctx, never past it: a dial another session holds can wait out an agent's whole budget.
func (l *liveSSH) turn(ctx context.Context) (func(), error) {
	l.mu.Lock()
	if l.dialing == nil {
		l.dialing = make(chan struct{}, 1)
	}

	slot := l.dialing
	l.mu.Unlock()

	select {
	case slot <- struct{}{}:
		return func() { <-slot }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("waiting for another session's dial: %w", ctx.Err())
	}
}

// shut hangs the connection up for good, answering what closes once it has ended; nil when it never connected.
func (l *liveSSH) shut() <-chan struct{} {
	l.mu.Lock()
	l.hungUp = true
	client, ended := l.client, l.ended
	l.mu.Unlock()

	if client != nil {
		_ = client.Close()
	}

	return ended
}
