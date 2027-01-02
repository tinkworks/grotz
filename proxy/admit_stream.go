package main

// The streams behind the slots (#106). Buildfarm 2.18.1 has no way to stop an action: when the caller of an
// Execute goes, it forgets the caller, and the action runs to its end, or first waits in the queue and then runs.
// So the proxy reads each answer to Execute and WaitExecution itself and passes it on. When the caller goes, it reads
// on and throws away what comes, and the slot is taken until the answer ends. A stream costs some tens of
// kilobytes, and of each operation at most one without a caller is kept, so there are no more than slots.
//
// Somebody who comes back is matched to that slot: one with Execute by the action's digest, one with
// WaitExecution by the operation's name, which is the first thing in Buildfarm's answer.
//
// A server or worker that ends takes the whole container with it (start.sh), and one that loses an operation
// ends the stream. strandedPatience is for everything else.

import (
	"context"
	"encoding/binary"
	"io"
	"net/http"
)

type ticketKey struct{}

// withTicket tells transport which call a request to Buildfarm is for.
func withTicket(r *http.Request, t *ticket) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), ticketKey{}, t))
}

// operationWork is the work of a WaitExecution for an operation that no forwarded call has the name of.
func operationWork(name string) string { return "operation " + name }

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// transport makes the calls of handler outlive their callers. Everything else goes straight to next.
func (a *admission) transport(next http.RoundTripper) http.RoundTripper {
	if a == nil {
		return next
	}
	return roundTripper(func(r *http.Request) (*http.Response, error) {
		t, ok := r.Context().Value(ticketKey{}).(*ticket)
		if !ok || r.Context().Err() != nil { // gone before Buildfarm heard of it
			return next.RoundTrip(r)
		}
		ctx, hangUp := context.WithCancel(context.WithoutCancel(r.Context()))
		a.connect(t, hangUp)
		read, write := io.Pipe()
		// The server ends this context when the caller goes, and also when the call is over.
		context.AfterFunc(r.Context(), func() { read.CloseWithError(context.Canceled) })
		type answer struct {
			response *http.Response
			err      error
		}
		answered := make(chan answer, 1)
		go func() {
			defer hangUp()
			response, err := next.RoundTrip(r.WithContext(ctx))
			if err != nil {
				a.disconnect(t)
				answered <- answer{nil, err}
				return
			}
			body := response.Body
			defer body.Close()
			response.Body = read
			answered <- answer{response, nil}
			a.follow(t, body, write)
		}()
		select {
		case got := <-answered:
			return got.response, got.err
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	})
}

// follow reads an answer to its end, whether or not somebody still reads from write.
func (a *admission) follow(t *ticket, body io.Reader, write *io.PipeWriter) {
	chunk := make([]byte, 8<<10)
	var start []byte
	named := false
	for {
		n, err := body.Read(chunk)
		if n > 0 && !named {
			start = append(start, chunk[:n]...)
			var name string
			if name, named = operationName(start); name != "" {
				a.named(t, name) // before the caller can come back with it
			}
			if named {
				start = nil
			}
		}
		if n > 0 {
			_, _ = write.Write(chunk[:n]) // an error says that the caller has gone
		}
		if err != nil {
			a.disconnect(t) // first, so that a caller who leaves now isn't taken for one who cancels
			write.CloseWithError(err)
			return
		}
	}
}

// operationName reads Operation.name (1) from the start of an answer. It is the first field of the first
// message. known is false while more has to come; a name that can't be read is "".
func operationName(start []byte) (name string, known bool) {
	if len(start) < 5 {
		return "", false
	}
	message := start[5:]
	size := int(binary.BigEndian.Uint32(start[1:]))
	whole := len(message) >= size
	message = message[:min(len(message), size)]
	if start[0] != 0 || len(message) > 0 && message[0] != 1<<3|2 {
		return "", true
	}
	if len(message) > 0 {
		if length, n := binary.Uvarint(message[1:]); n > 0 {
			if length > maxPeek {
				return "", true
			}
			if rest := message[1+n:]; uint64(len(rest)) >= length {
				return string(rest[:length]), true
			}
		}
	}
	return "", whole
}

// connect notes that Buildfarm is being asked for the call.
func (a *admission) connect(t *ticket, hangUp context.CancelFunc) {
	a.mu.Lock()
	defer a.mu.Unlock()
	t.hangUp = hangUp
}

// disconnect notes that the call's stream has ended.
func (a *admission) disconnect(t *ticket) {
	a.mu.Lock()
	defer a.mu.Unlock()
	t.hangUp = nil
	if t.stranded {
		a.remove(t)
	}
}

// named notes which operation Buildfarm has for the call. Of the calls that have it, one without a caller isn't
// needed any more once there is another.
func (a *admission) named(t *ticket, name string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if t.hangUp == nil {
		return // removed meanwhile
	}
	t.operation = name
	a.names[operationWork(name)] = t.work
	for o := a.twin(t); o != nil; o = a.twin(t) {
		if t.stranded {
			a.remove(t)
			return
		}
		if !o.stranded {
			return
		}
		a.remove(o)
	}
}

// busy says whether an action without a caller has a slot. The machine must not sleep meanwhile.
func (a *admission) busy() bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.stranded > 0
}
