package api

// What happens to the connection of a request that the memory budget
// cuts off: the connection ends with the request's answer. The answer
// says "Connection: close" and states its length; it is put on the wire
// whole; the server says it will send no more; what the client is still
// sending is read and thrown away for a short, bounded time, so that
// the close cannot destroy the answer on its way; and the connection is
// closed. The sender's next request opens a new connection and is
// handled like any other request.
//
// Why the connection cannot be kept. A cut has to end a read of the
// request's body that is waiting on the client, and the only way to end
// one is to set the connection's read deadline to now. Go's server
// treats a read of the connection that fails, for any reason, as the
// connection failing, and ends the context every request on that
// connection is given from then on. Once a body has been read to its
// end the server is itself reading the connection (to notice a client
// that leaves), so the deadline fails that read too: were the connection
// kept, the cut-off request would be answered 429 and every later
// request would begin with its context already ended, and be answered
// 500 or 499 for it. So a connection whose read deadline a cut has set
// is never used for another request.
//
// A cut touches a connection only while its request is inside the
// handler chain (cutLine.over), so it can never reach the request that
// follows on the same connection. A request that had begun its answer
// before the cut came keeps its connection: only its writes are given a
// deadline, which the server clears when the request ends, and its
// reads are left alone.

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// cutCloseWait bounds the end of a cut-off request's connection. Its
// answer has this long to be written, counted from when the answer
// begins; and once the answer is on the wire the client has this long
// to finish sending and close its side, after which the connection is
// closed whatever the client does. A variable so tests can shorten it.
var cutCloseWait = 2 * time.Second

// cutWriteWait is how long a request that had begun its answer before
// it was cut off has to finish writing it.
const cutWriteWait = time.Second

// cutLine is what a request's memory account knows about the request's
// connection: enough to end the connection with the request's answer
// when the request is cut off, and to leave it alone otherwise.
type cutLine struct {
	mu sync.Mutex
	rc *http.ResponseController
	// header is the answer's header, for as long as the answer has not
	// begun.
	header http.Header
	// answered is set when the answer's status and headers are handed
	// to the connection.
	answered bool
	// closing is set when the connection ends with this answer. It is
	// set only while the answer has not begun, so the answer always
	// says so.
	closing bool
	// over is set when the request leaves the handler chain. From then
	// on the connection belongs to the server and to the next request,
	// and a cut does not touch it.
	over bool
}

// newCutLine is the line of a request about to enter the chain.
func newCutLine(w http.ResponseWriter) *cutLine {
	return &cutLine{rc: http.NewResponseController(w), header: w.Header()}
}

// stop is the connection's part of a cut. A request that has not begun
// its answer has its reads ended now, which ends a read of its body
// that is waiting on the client, and its connection ends with its
// answer. A request that has begun its answer has its writes bounded
// instead, so an answer a client has stopped reading ends too; its
// reads are not touched, so its connection stays good when the answer
// is finished in time. A request that has left the chain is not
// touched at all.
func (l *cutLine) stop() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.over {
		return
	}
	now := time.Now()
	if l.answered {
		_ = l.rc.SetWriteDeadline(now.Add(cutWriteWait))
		return
	}
	l.closing = true
	_ = l.rc.SetReadDeadline(now)
}

// answering is called once, just before the answer's status and headers
// are handed to the connection. cut says the request is marked as cut
// off, which it can be a moment before stop has run. When the
// connection ends with this answer the answer says so, and gets
// cutCloseWait to be written however long the request took to stop.
func (l *cutLine) answering(cut bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.answered = true
	if cut {
		l.closing = true
	}
	if !l.closing {
		return
	}
	l.header.Set("Connection", "close")
	_ = l.rc.SetWriteDeadline(time.Now().Add(cutCloseWait))
}

// end is called when the request leaves the chain, after its memory is
// given back. whole says the answer stated its length and all of it
// has been written.
//
// On a connection that ends with a whole answer, the answer is put on
// the wire and the connection is taken from the server and ended here
// (endConnection), because the server's own close can lose the answer:
// it closes at once, or half a second after its last byte, and a close
// that finds part of the request still unread tells the client the
// connection was reset, which can destroy an answer the client has not
// read yet. Where the connection cannot be taken (it is not HTTP/1), or
// the answer is not whole (a handler's own answer that states no
// length, which needs the server to finish it), the server ends the
// connection its own way after the answer, as the answer says.
func (l *cutLine) end(whole bool) {
	l.mu.Lock()
	l.over = true
	closing, answered := l.closing, l.answered
	if closing && !answered {
		// The handler wrote nothing. Whatever answer follows, the
		// server's own or the panic handler's, carries the close and
		// has the same time to be written.
		l.header.Set("Connection", "close")
		_ = l.rc.SetWriteDeadline(time.Now().Add(cutCloseWait))
	}
	l.mu.Unlock()
	if !closing || !answered || !whole || l.rc.Flush() != nil {
		return
	}
	if conn, _, err := l.rc.Hijack(); err == nil {
		endConnection(conn, cutCloseWait)
	}
}

// endConnection ends a connection whose last answer is on the wire. It
// tells the client that nothing more will be sent, so a client reading
// the answer sees its end at once. It then reads and throws away what
// the client still sends, until the client closes its side or wait has
// passed, and closes the connection. A client that sends its whole
// request before it reads anything gets to finish and read the answer.
// One that neither reads nor closes holds the connection for wait and
// no longer.
func endConnection(conn net.Conn, wait time.Duration) {
	_ = conn.SetDeadline(time.Now().Add(wait))
	if half, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = half.CloseWrite()
	}
	_, _ = io.Copy(io.Discard, conn)
	_ = conn.Close()
}

// errorAnswer is the body writeError sends, field for field.
type errorAnswer struct {
	Error string `json:"error"`
	OK    bool   `json:"ok"`
}

// writeErrorWhole is writeError for an answer that states its own
// length, so that it is whole on the wire the moment it is flushed.
// The busy answer is sent this way: on a cut-off request it is the last
// thing the connection carries.
func writeErrorWhole(w http.ResponseWriter, status int, message string) {
	body, err := json.Marshal(errorAnswer{Error: cleanLogText(message)})
	if err == nil {
		body = append(body, '\n')
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(status)
		_, _ = w.Write(body)
		return
	}
	// A text and a flag always encode; were that ever to change, the
	// answer still goes out, without its length.
	writeError(w, status, message)
}
