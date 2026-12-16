package venue

import (
	"context"
	"sync"
	"time"
)

// sshShare is the one ssh connection each docker+ssh:// worker's sessions ride, by the worker's URL: a poll a minute otherwise pays a handshake, and an agent's signature, every time (#409). Only docker+ssh://: a cloud session's drain watch ends with its client, and a bare ssh:// session's channels count against sshd's MaxSessions.
type sshShare struct {
	mu     sync.Mutex
	conns  map[string]*liveSSH
	closed bool
}

type sshShareKey struct{}

// ShareSSH has every docker+ssh:// session under ctx ride one ssh connection per worker URL, kept until Close; the daemon's mappings are fixed for its life, so a URL it stops naming means a restart, which closes them all.
func (r *Registry) ShareSSH(ctx context.Context) context.Context {
	return context.WithValue(ctx, sshShareKey{}, &r.ssh)
}

// sharedSSH is the connection a session on worker shares under ctx, nil for one it dials for itself.
func sharedSSH(ctx context.Context, worker Worker) *liveSSH {
	share, _ := ctx.Value(sshShareKey{}).(*sshShare)
	if share == nil || worker.Scheme != SchemeDockerSSH {
		return nil
	}

	return share.conn(worker)
}

func (p *sshShare) conn(worker Worker) *liveSSH {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.closed {
		return nil
	}

	if p.conns == nil {
		p.conns = map[string]*liveSSH{}
	}

	shared := p.conns[worker.URL]
	if shared == nil {
		shared = &liveSSH{}
		p.conns[worker.URL] = shared
	}

	return shared
}

// shareCloseWait bounds waiting for each hung-up connection's keepalive to stop.
const shareCloseWait = 5 * time.Second

// No context: hanging up asks nothing of the far end, so a shutdown whose context already ended still lets every connection go.
func (p *sshShare) close() {
	p.mu.Lock()
	p.closed = true
	conns := p.conns
	p.conns = nil
	p.mu.Unlock()

	for _, shared := range conns {
		ended := shared.shut()
		if ended == nil {
			continue
		}

		select {
		case <-ended:
		case <-time.After(shareCloseWait):
		}
	}
}
