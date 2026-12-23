package agent

import (
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/sidumandr/cisid/pkg/models"
)

const (
	// logChunk is how much output is gathered into one job_log message.
	// Output that comes slower is sent after logDelay, so a live log stays
	// live.
	logChunk = 8 << 10
	logDelay = 200 * time.Millisecond

	// A step's first maxStepLog bytes are kept, and beyond them its newest
	// maxStepTail: the end of a log is where a failure shows.
	maxStepLog  = 10 << 20
	maxStepTail = 1 << 20
)

// stepLog gathers one step's output, both streams in the order they came,
// into chunks and hands them to send. send may block while the server is
// slow or away. That does not slow the step: Docker keeps its output on
// disk until it is read.
//
// Output past maxStepLog is held back except for its end, which close
// sends with a note of how much was left out.
type stepLog struct {
	send func(stream models.LogStream, data string)
	// max and maxTail are maxStepLog and maxStepTail, smaller in tests.
	max, maxTail int

	mu     sync.Mutex
	stream models.LogStream
	buf    []byte
	timer  *time.Timer // sends buf when it has waited logDelay
	sent   int

	// tail is the newest output of a step past max, oldest piece first.
	tail     []logPiece
	tailSize int
	omitted  int
}

type logPiece struct {
	stream models.LogStream
	data   []byte
}

func newStepLog(send func(models.LogStream, string)) *stepLog {
	return &stepLog{send: send, max: maxStepLog, maxTail: maxStepTail}
}

// writer returns a writer for one of the step's streams.
func (l *stepLog) writer(stream models.LogStream) io.Writer {
	return streamWriter{log: l, stream: stream}
}

type streamWriter struct {
	log    *stepLog
	stream models.LogStream
}

func (w streamWriter) Write(p []byte) (int, error) {
	w.log.write(w.stream, p)
	return len(p), nil
}

func (l *stepLog) write(stream models.LogStream, p []byte) {
	if len(p) == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.sent >= l.max {
		l.keepTail(stream, p)
		return
	}
	if stream != l.stream {
		l.flush()
		l.stream = stream
	}
	l.buf = append(l.buf, p...)
	switch {
	case len(l.buf) >= logChunk:
		l.flush()
	case l.timer == nil:
		l.timer = time.AfterFunc(logDelay, func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			l.flush()
		})
	}
}

// flush sends what is gathered. The caller holds mu.
func (l *stepLog) flush() {
	if l.timer != nil {
		l.timer.Stop()
		l.timer = nil
	}
	if len(l.buf) == 0 {
		return
	}
	l.send(l.stream, string(l.buf))
	l.sent += len(l.buf)
	l.buf = l.buf[:0]
}

// keepTail adds p to the tail and drops the oldest pieces beyond maxTail.
// The caller holds mu.
func (l *stepLog) keepTail(stream models.LogStream, p []byte) {
	if len(l.tail) == 0 {
		l.send(models.StreamStderr, fmt.Sprintf(
			"\ncisid: this step has printed %s; of what follows, the last %s are shown when it ends\n",
			byteSize(int64(l.max)), byteSize(int64(l.maxTail))))
	}
	if n := len(l.tail); n > 0 && l.tail[n-1].stream == stream && len(l.tail[n-1].data) < logChunk {
		l.tail[n-1].data = append(l.tail[n-1].data, p...)
	} else {
		l.tail = append(l.tail, logPiece{stream: stream, data: append([]byte(nil), p...)})
	}
	l.tailSize += len(p)
	for len(l.tail) > 1 && l.tailSize-len(l.tail[0].data) >= l.maxTail {
		dropped := len(l.tail[0].data)
		l.tail[0] = logPiece{} // let go of its memory
		l.tail = l.tail[1:]
		l.tailSize -= dropped
		l.omitted += dropped
	}
}

// close sends what is left once the step has ended.
func (l *stepLog) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.flush()
	if l.omitted > 0 {
		l.send(models.StreamStderr, fmt.Sprintf("\ncisid: %s of output left out here\n", byteSize(int64(l.omitted))))
	}
	for _, p := range l.tail {
		l.send(p.stream, string(p.data))
	}
	l.tail, l.tailSize, l.omitted = nil, 0, 0
}
