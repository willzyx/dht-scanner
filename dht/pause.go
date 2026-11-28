package dht

import "sync"

// pause is the switch that stops the crawler taking new work from its queues.
// Besides the flag it offers two channels to wait on, one closed while the
// crawler runs and one closed while it is paused, so that nothing has to poll.
type pause struct {
	mu      sync.Mutex
	paused  bool
	running chan struct{} // closed while not paused
	stopped chan struct{} // closed while paused
}

func newPause() *pause {
	p := &pause{running: make(chan struct{}), stopped: make(chan struct{})}
	close(p.running)
	return p
}

func (p *pause) set(paused bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.paused == paused {
		return
	}
	p.paused = paused
	if paused {
		p.running = make(chan struct{})
		close(p.stopped)
	} else {
		p.stopped = make(chan struct{})
		close(p.running)
	}
}

func (p *pause) isPaused() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.paused
}

// state returns the flag together with the channels that belong to it: when
// paused, running closes on resume; when not, stopped closes on pause.
func (p *pause) state() (paused bool, running, stopped <-chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.paused, p.running, p.stopped
}
