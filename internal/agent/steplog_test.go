package agent

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/sidumandr/cisid/internal/runner"
	"github.com/sidumandr/cisid/pkg/models"
)

// sentLog collects what a stepLog sends.
type sentLog struct {
	mu     sync.Mutex
	pieces []logPiece
}

func (s *sentLog) send(stream models.LogStream, data string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pieces = append(s.pieces, logPiece{stream: stream, data: []byte(data)})
}

func (s *sentLog) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	for _, p := range s.pieces {
		b.Write(p.data)
	}
	return b.String()
}

func (s *sentLog) len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pieces)
}

func TestStepLogGathersLines(t *testing.T) {
	var got sentLog
	l := newStepLog(got.send)
	var want strings.Builder
	for i := range 10_000 {
		line := fmt.Sprintf("line %d\n", i)
		want.WriteString(line)
		_, err := l.writer(models.StreamStdout).Write([]byte(line))
		require.NoError(t, err)
	}
	l.close()
	assert.Equal(t, want.String(), got.text())
	assert.Less(t, got.len(), 60, "many lines go in one message")
}

func TestStepLogKeepsTheOrderOfTheStreams(t *testing.T) {
	var got sentLog
	l := newStepLog(got.send)
	out, errs := l.writer(models.StreamStdout), l.writer(models.StreamStderr)
	_, _ = errs.Write([]byte("+ make\n"))
	_, _ = out.Write([]byte("one\n"))
	_, _ = out.Write([]byte("two\n"))
	_, _ = errs.Write([]byte("oops\n"))
	l.close()
	assert.Equal(t, []logPiece{
		{models.StreamStderr, []byte("+ make\n")},
		{models.StreamStdout, []byte("one\ntwo\n")},
		{models.StreamStderr, []byte("oops\n")},
	}, got.pieces)
}

func TestStepLogSendsSlowOutputSoon(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var got sentLog
		l := newStepLog(got.send)
		_, _ = l.writer(models.StreamStdout).Write([]byte("waiting for the database\n"))
		assert.Zero(t, got.len())
		time.Sleep(logDelay + time.Millisecond)
		synctest.Wait()
		assert.Equal(t, "waiting for the database\n", got.text(), "sent while the step still runs")
		l.close()
		assert.Equal(t, 1, got.len())
	})
}

// A step that prints without end keeps its beginning and its end, where a
// failure shows, and says how much is missing between them.
func TestStepLogKeepsBothEndsOfARunawayStep(t *testing.T) {
	var got sentLog
	l := newStepLog(got.send)
	l.max, l.maxTail = 20<<10, 10<<10
	w := l.writer(models.StreamStdout)
	total := 0
	for i := range 20_000 {
		n, _ := fmt.Fprintf(w, "line %d\n", i)
		total += n
	}
	n, _ := l.writer(models.StreamStderr).Write([]byte("FINAL ERROR: tests failed\n"))
	total += n
	held := l.omitted
	l.close()

	text := got.text()
	assert.True(t, strings.HasPrefix(text, "line 0\nline 1\n"))
	assert.True(t, strings.HasSuffix(text, "line 19999\nFINAL ERROR: tests failed\n"))
	assert.Contains(t, text, "cisid: this step has printed 20.0 KiB; of what follows, the last 10.0 KiB are shown when it ends\n")
	assert.Contains(t, text, "cisid: "+byteSize(int64(held))+" of output left out here\n")

	kept := 0
	for _, line := range strings.SplitAfter(text, "\n") {
		if !strings.HasPrefix(line, "cisid: ") && line != "\n" {
			kept += len(line)
		}
	}
	assert.Equal(t, total, kept+held, "every byte is either kept or counted")
	assert.InDelta(t, l.max+l.maxTail, kept, 2*logChunk)
}

// A burst far bigger than the old outbox arrives whole and in order, also
// when the server takes a while to acknowledge anything.
func TestAgentSendsEveryLineOfABurst(t *testing.T) {
	const lines = 200_000
	fs := newFakeServer(t)
	r := &mockRunner{}
	var burst strings.Builder
	for i := range lines {
		fmt.Fprintf(&burst, "line %d of a very chatty build tool\n", i)
	}
	r.On("Run", mock.Anything, image("a"), mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) {
			// Line by line, as Docker hands a container's output over.
			for line := range strings.SplitAfterSeq(burst.String(), "\n") {
				writeTo(line, "")(args)
			}
			writeTo("", "FINAL ERROR: tests failed\n")(args)
		}).Return(1, nil).Once()
	r.On("RemoveVolume", mock.Anything, mock.Anything).Return(nil).Once()

	fs.noAck.Store(true)
	startAgent(t, fs, r)
	sc := fs.accept(t)
	sc.send(t, models.MsgJobAssigned, models.JobAssignment{JobID: 9, Steps: []models.StepSpec{
		{Name: "noisy", Image: "a", Commands: []string{"make"}},
	}})
	// The step prints on until the outbox is full, and then waits.
	require.Eventually(t, func() bool {
		if lastStarted.out.logs.TryAcquire(logChunk + logOverhead) {
			lastStarted.out.logs.Release(logChunk + logOverhead)
			return false
		}
		return true
	}, testTimeout, time.Millisecond)
	fs.noAck.Store(false)
	sc.send(t, models.MsgAck, models.Ack{ID: 1})
	logs, res := sc.collectJob(t, 9)

	assert.Equal(t, models.JobStatusFailed, res.Status)
	var got strings.Builder
	for i, l := range logs {
		require.EqualValues(t, i+1, l.Seq, "no gaps")
		got.WriteString(l.Data)
	}
	assert.True(t, got.String() == burst.String()+"FINAL ERROR: tests failed\n", "got %d of %d bytes", got.Len(), burst.Len())
}

func TestAgentSweepsBeforeItStarts(t *testing.T) {
	fs := newFakeServer(t)
	r := &mockRunner{}
	fleet := fleetID(Config{ServerURL: fs.url()})
	r.On("Sweep", mock.Anything, map[string]string{runner.LabelFleet: fleet, runner.LabelAgent: "test-agent"}).
		Run(func(mock.Arguments) {
			assert.Zero(t, fs.dials.Load(), "before the server hands the old job out again")
		}).Return(runner.Swept{Containers: 1}, nil).Once()
	r.On("Sweep", mock.Anything, map[string]string{runner.LabelFleet: fleet, runner.LabelJob: "5"}).
		Return(runner.Swept{}, assert.AnError).Once()
	r.On("Run", mock.Anything, image("a"), mock.Anything, mock.Anything).Return(0, nil).Once()
	r.On("RemoveVolume", mock.Anything, mock.Anything).Return(nil).Once()

	startAgent(t, fs, r)
	sc := fs.accept(t)
	sc.send(t, models.MsgJobAssigned, models.JobAssignment{JobID: 5, Steps: []models.StepSpec{
		{Name: "deploy", Image: "a", Commands: []string{"./deploy.sh"}},
	}})
	_, res := sc.collectJob(t, 5)
	assert.Equal(t, models.JobStatusSuccess, res.Status, "a sweep that fails does not stop the job")
	r.AssertExpectations(t)
}

func TestFleetIDTellsServersApart(t *testing.T) {
	base := Config{ServerURL: "ws://server:8080/agent/ws", Token: "one-token"}
	other := base
	other.Token = "another-token"
	assert.NotEqual(t, fleetID(base), fleetID(other), "two stacks on one host may use the same address")
	assert.NotContains(t, fleetID(base), base.Token)
}
