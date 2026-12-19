package api

// How long an upload may wait in line for its project's scan lane.
//
// An upload's sender waits a limited time for the answer, and time in
// line uses up that wait. An upload that reaches its lane too late to
// finish its check before the sender gives up wastes the check and is
// sent again anyway. So the SDKs (Python 0.14.2, TypeScript 0.16.2)
// send, with each upload, how many seconds they will wait for the
// answer, and while the project's lane is busy the server keeps the
// upload in line only as long as that wait still leaves room for its
// check. Past that it answers 429 with Retry-After, which both SDKs
// treat as temporary: they wait and send the upload again.
//
// An upload that sends no wait, from an older SDK or another client,
// waits in line as long as its sender does, as before. A free lane is
// always taken, however little of the wait is left: the room left for
// the check is generous (checking takes about 3 seconds per MB).

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// senderWaitHeader carries how many seconds the sender will wait for
// the answer to this request, as a decimal number.
const senderWaitHeader = "X-Mesedi-Wait-Seconds"

// senderWaitMax caps a stated wait; a larger value is read as this.
const senderWaitMax = 24 * time.Hour

// checkRoomPerMB is the time kept free for checking each MB of an
// upload, measured as the server reads it (after decompression). It is
// the same 8 seconds per MB the SDKs add to their default wait, so,
// with afterCheckRoom, an upload sent with the default timeout may wait
// 7 seconds in line.
const checkRoomPerMB = 8 * time.Second

// afterCheckRoom is the time kept free, beyond the check itself, for the
// save and the answer's trip back, and for the moments the server spends
// before it has the whole body: the sender's clock starts when it has
// sent the last byte, a little before the server's does.
const afterCheckRoom = 3 * time.Second

// busyRetryAfterSeconds is the Retry-After sent with a busy answer.
const busyRetryAfterSeconds = 10

// errLineWaitTooLong reports that the upload could no longer finish its
// check within the wait its sender stated.
var errLineWaitTooLong = errors.New("the upload's stated wait leaves no room for its check")

// senderWait reads the wait the sender stated. ok is false when none was
// sent or it is not a positive number of seconds.
func senderWait(r *http.Request) (wait time.Duration, ok bool) {
	raw := strings.TrimSpace(r.Header.Get(senderWaitHeader))
	if raw == "" {
		return 0, false
	}
	secs, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(secs) || secs <= 0 {
		return 0, false
	}
	if secs >= senderWaitMax.Seconds() {
		return senderWaitMax, true
	}
	return time.Duration(secs * float64(time.Second)), true
}

// lineDeadline is the latest moment an upload whose body arrived at
// sentAt may still be waiting for a lane: the sender's wait, less the
// room kept for checking bodyBytes and for saving and answering.
func lineDeadline(sentAt time.Time, wait time.Duration, bodyBytes int64) time.Time {
	room := time.Duration(float64(bodyBytes)/(1<<20)*float64(checkRoomPerMB)) + afterCheckRoom
	return sentAt.Add(wait - room)
}

// enterScanLaneWithin enters the project's scan lane, waiting in line no
// longer than the sender's stated wait allows (see the file comment).
// It returns errLineWaitTooLong when that time ran out while the
// request was still open, and the request's own error when it ended.
func (h *Handlers) enterScanLaneWithin(r *http.Request, projectID string, sentAt time.Time, bodyBytes int64) (leave func(), err error) {
	ctx := r.Context()
	lanes := projectScanLanes(ctx, h.Store, h.Logger, projectID)
	wait, ok := senderWait(r)
	if !ok {
		return h.scanLanes.enter(ctx, projectID, lanes)
	}
	lineCtx, cancel := context.WithDeadline(ctx, lineDeadline(sentAt, wait, bodyBytes))
	defer cancel()
	leave, err = h.scanLanes.enter(lineCtx, projectID, lanes)
	if err != nil && ctx.Err() == nil {
		return nil, errLineWaitTooLong
	}
	return leave, err
}

// countingBody counts the bytes a handler reads from a request body.
type countingBody struct {
	io.ReadCloser
	n int64
}

func (c *countingBody) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.n += int64(n)
	return n, err
}
