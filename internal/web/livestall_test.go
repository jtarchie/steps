package web

import (
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/store"
)

// pipeListener serves connections that are the server ends of net.Pipe: a pipe buffers nothing, so a client that never reads blocks the server's very first write — a stalled reader with no kernel buffer to hide it.
type pipeListener struct {
	conns chan net.Conn
	once  sync.Once
	done  chan struct{}
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
}

func (l *pipeListener) dial() net.Conn {
	server, client := net.Pipe()
	l.conns <- server

	return client
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.done) })

	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

// TestAStreamToAReaderWhoStoppedReadingEnds: the idle and recheck timers wait between flushes, so a write blocked on a reader who stopped reading (a stalled proxy, a frozen tab) reached neither, and held the handler, its poller and its fold for as long as the connection stayed up.
func TestAStreamToAReaderWhoStoppedReadingEnds(t *testing.T) {
	t.Parallel()

	server, pipeline := testPipeline(t)
	server.writeTimeout = 50 * time.Millisecond

	err := pipeline.Store.StartRun(t.Context(), store.NewRun{ID: "run-stall", JobName: "build", Workspace: "/tmp/ws"})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	appendEvents(t, pipeline.Store, "run-stall", []store.RunEventRow{
		{Type: events.TypeStepStarted, StepIndex: 0, StepName: "compile", StepKind: "task", StepID: 1},
	})

	returned := make(chan struct{})
	listener := newPipeListener()
	srv := &http.Server{
		ReadHeaderTimeout: time.Minute,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			server.Handler().ServeHTTP(w, r)
			close(returned)
		}),
	}

	served := make(chan struct{})

	go func() {
		defer close(served)

		_ = srv.Serve(listener)
	}()

	client := listener.dial()

	t.Cleanup(func() {
		_ = client.Close()
		_ = srv.Close()
		<-served
	})

	// Written and then never read from: the request goes in, and nothing of the response is ever taken out.
	go func() {
		_, _ = io.WriteString(client, "GET /p/demo/runs/run-stall/events HTTP/1.1\r\nHost: steps\r\n\r\n")
	}()

	select {
	case <-returned:
	case <-time.After(streamHangBound):
		t.Fatal("the stream to a reader who never read was held open")
	}
}
