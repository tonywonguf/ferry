package balance

import "time"

// Lease is the use of a backend by one attempt. The attempt is open until
// Release. It is busy, and holds one of the MaxInflight slots, while the backend
// works on the request: until the response header, and not while the client is
// slow with its upload. So a long download, a stream or a slow client takes no
// slot from other requests.
type Lease struct {
	Backend *Backend
	Timed   bool // the strategy needs the time of the answer
	Limited bool // the pool has a MaxInflight

	pool     *Pool
	busy     bool // holds a slot
	uploaded bool
	answered bool
	released bool
}

// setBusy takes or gives back the slot of the lease.
func (l *Lease) setBusy(busy bool) {
	if l.busy == busy {
		return
	}
	l.busy = busy
	if busy {
		l.Backend.busy++ // after an upload this can go over the limit
		return
	}
	l.Backend.busy--
	l.pool.serveLine()
}

// SlowUpload gives the slot back while the client still sends the body.
func (l *Lease) SlowUpload() {
	l.pool.mu.Lock()
	if !l.uploaded {
		l.setBusy(false)
	}
	l.pool.mu.Unlock()
}

// Uploaded notes the end of the body: the backend can work on the request.
func (l *Lease) Uploaded() {
	l.pool.mu.Lock()
	l.uploaded = true
	if !l.answered && !l.released {
		l.setBusy(true)
	}
	l.pool.mu.Unlock()
}

// Answered notes that the backend sent a response, with any status code. took
// is the time from the end of the request to the response header, or negative
// if it is not known. bad means a 5xx.
func (l *Lease) Answered(took time.Duration, bad bool) {
	p, b := l.pool, l.Backend
	p.mu.Lock()
	b.failures = 0
	p.learn(b, took, bad)
	l.answered = true
	l.setBusy(false)
	p.mu.Unlock()
}

// Failed notes that the attempt got no response because of the backend.
func (l *Lease) Failed(took time.Duration, err error) {
	p, b := l.pool, l.Backend
	p.mu.Lock()
	b.failures++
	p.learn(b, took, true)
	down := b.up && b.failures >= failuresToDown
	if down {
		b.up, b.goodChecks = false, 0
		p.serveLine()
	}
	l.answered = true
	l.setBusy(false)
	p.mu.Unlock()
	if down && p.OnChange != nil {
		p.OnChange(b, false, err)
	}
}

// Release ends the use of the backend. It is safe to call it two times.
func (l *Lease) Release() {
	l.pool.mu.Lock()
	defer l.pool.mu.Unlock()
	if l.released {
		return
	}
	l.released = true
	l.Backend.open--
	l.setBusy(false)
}
