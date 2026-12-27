package main

import (
	"os"
	"runtime/debug"
	"sync"
)

// tuneGC makes the garbage collector run less often, unless GOGC is set. ferry
// keeps only a few megabytes, so with the default of 100 a collection starts
// after each few megabytes of garbage. With 400 the heap can grow to five times
// what is in use.
func tuneGC() {
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(400)
	}
}

// bufferPool keeps the buffers that the reverse proxy copies answers with.
// Without it each answer allocates 32 KiB.
type bufferPool struct{ pool sync.Pool }

const bufferSize = 32 << 10

func (p *bufferPool) Get() []byte {
	if b, ok := p.pool.Get().(*[bufferSize]byte); ok {
		return b[:]
	}
	return make([]byte, bufferSize)
}

func (p *bufferPool) Put(b []byte) { p.pool.Put((*[bufferSize]byte)(b)) }

var buffers bufferPool
