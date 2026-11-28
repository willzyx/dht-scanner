package main

import (
	"bufio"
	"encoding/json"
	"io"
	"sync"
)

// output writes events as JSON Lines. It is safe for concurrent use.
type output struct {
	mu      sync.Mutex
	w       *bufio.Writer
	enc     *json.Encoder
	failed  bool
	onError func(error) // called once, on the first write error
}

func newOutput(w io.Writer, onError func(error)) *output {
	bw := bufio.NewWriterSize(w, 64<<10)
	enc := json.NewEncoder(bw)
	enc.SetEscapeHTML(false) // file names keep their &, < and > as written
	return &output{w: bw, enc: enc, onError: onError}
}

// Emit buffers one event. Use it for high-volume events; they reach the
// consumer on the next Flush.
func (o *output) Emit(v any) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.check(o.enc.Encode(v))
}

// EmitNow writes one event and flushes, so the consumer sees it immediately.
func (o *output) EmitNow(v any) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.check(o.enc.Encode(v))
	o.check(o.w.Flush())
}

func (o *output) Flush() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.check(o.w.Flush())
}

func (o *output) check(err error) {
	if err == nil || o.failed {
		return
	}
	o.failed = true
	o.onError(err)
}
