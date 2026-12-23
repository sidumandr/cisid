// Package agent connects a worker to the cisid server over WebSocket, runs
// the jobs it is assigned and streams their logs and results back.
package agent

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"golang.org/x/sync/errgroup"

	"github.com/sidumandr/cisid/internal/runner"
	"github.com/sidumandr/cisid/pkg/models"
)

const (
	agentHeader     = "X-Cisid-Agent"
	maxMessageBytes = 1 << 20

	defaultMinBackoff   = time.Second
	defaultMaxBackoff   = time.Minute
	defaultFlushTimeout = 10 * time.Second

	dialTimeout         = 30 * time.Second
	tlsHandshakeTimeout = 10 * time.Second

	tracerName = "github.com/sidumandr/cisid/internal/agent"
)

// ErrInvalidConfig is returned by New for an unusable Config.
var ErrInvalidConfig = errors.New("invalid agent config")

// errServerClosing ends a session the server asked to close.
var errServerClosing = errors.New("server is shutting down")

// errCanceledByServer is the cause of a job stopped through the API.
var errCanceledByServer = errors.New("canceled by request")

// StepRunner runs step and service containers. *runner.DockerRunner
// satisfies it.
type StepRunner interface {
	Run(ctx context.Context, step runner.Step, stdout, stderr io.Writer) (int, error)
	RemoveVolume(ctx context.Context, name string) error
	Sweep(ctx context.Context, labels map[string]string) (runner.Swept, error)
	CreateNetwork(ctx context.Context, name string, labels map[string]string) error
	RemoveNetwork(ctx context.Context, name string) error
	StartService(ctx context.Context, svc runner.Service) (string, error)
	StopService(ctx context.Context, id string) error
}

var _ StepRunner = (*runner.DockerRunner)(nil)

// Config configures an Agent.
type Config struct {
	// ServerURL is the server's agent endpoint, e.g. ws://ci.example.com/agent/ws.
	ServerURL string
	// Name identifies the agent to the server.
	Name string
	// MinBackoff and MaxBackoff bound the reconnect delay (default 1s and 1m).
	MinBackoff time.Duration
	MaxBackoff time.Duration
	// FlushTimeout bounds how long shutdown waits to deliver pending
	// messages, such as the result of a canceled job (default 10s).
	FlushTimeout time.Duration
	// Token is sent as "Authorization: Bearer <token>" when set.
	Token string
	// TLS configures wss:// connections, e.g. to trust a private CA; the
	// system roots are used when nil.
	TLS *tls.Config
	// TracerProvider traces jobs, services and steps, continuing the trace
	// the server sends with each job. Nothing is traced when nil.
	TracerProvider trace.TracerProvider
	// Labels say what the agent offers, e.g. arm64 or gpu; the server
	// sends it only jobs whose labels it all has.
	Labels []string
}

// Agent is a worker that runs one job at a time.
type Agent struct {
	cfg    Config
	runner StepRunner
	log    *slog.Logger
	client *http.Client
	// artifacts is where artifacts are uploaded under.
	artifacts *url.URL
	tracer    trace.Tracer
	// fleet tells containers of this server's agents from those of another
	// server's agents on the same Docker host.
	fleet string
	out   *outbox
	busy  atomic.Bool
	// runningJob is the job accepted last whose result the server has not
	// yet acknowledged; 0 when there is none. Reported in the hello.
	runningJob atomic.Int64

	// jobMu guards the job being executed and cancel requests for jobs
	// accepted but not started yet.
	jobMu       sync.Mutex
	jobID       int64
	cancelJob   context.CancelCauseFunc
	cancelLater map[int64]bool
}

// New validates cfg and returns an Agent. A nil log uses slog.Default().
func New(cfg Config, r StepRunner, log *slog.Logger) (*Agent, error) {
	u, err := url.Parse(cfg.ServerURL)
	if err != nil {
		return nil, fmt.Errorf("%w: server URL: %w", ErrInvalidConfig, err)
	}
	if u.Scheme != "ws" && u.Scheme != "wss" {
		return nil, fmt.Errorf("%w: server URL %q must use ws:// or wss://", ErrInvalidConfig, cfg.ServerURL)
	}
	if cfg.Name == "" {
		return nil, fmt.Errorf("%w: name is empty", ErrInvalidConfig)
	}
	for _, l := range cfg.Labels {
		if !models.ValidLabel(l) {
			return nil, fmt.Errorf("%w: label %q may only contain letters, digits, '.', '_', '=' and '-'", ErrInvalidConfig, l)
		}
	}

	if cfg.MinBackoff <= 0 {
		cfg.MinBackoff = defaultMinBackoff
	}
	if cfg.MaxBackoff < cfg.MinBackoff {
		cfg.MaxBackoff = max(defaultMaxBackoff, cfg.MinBackoff)
	}
	if cfg.FlushTimeout <= 0 {
		cfg.FlushTimeout = defaultFlushTimeout
	}
	if log == nil {
		log = slog.Default()
	}
	tp := cfg.TracerProvider
	if tp == nil {
		tp = noop.NewTracerProvider()
	}
	artifacts, err := artifactsBase(cfg.ServerURL)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	return &Agent{
		cfg: cfg, runner: r, log: log, client: newHTTPClient(cfg.TLS), artifacts: artifacts, tracer: tp.Tracer(tracerName), fleet: fleetID(cfg),
		out: newOutbox(outboxLogBytes), cancelLater: map[int64]bool{},
	}, nil
}

// newHTTPClient returns the client for WebSocket handshakes. Keep-alives
// are off: a handshake either takes the connection over or fails, and a
// pooled connection, e.g. one whose dial finished after it was abandoned,
// would sit idle on the server and hold up its graceful shutdown.
func newHTTPClient(tlsConfig *tls.Config) *http.Client {
	dialer := &net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}
	t := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         dialer.DialContext,
		TLSHandshakeTimeout: tlsHandshakeTimeout,
		DisableKeepAlives:   true,
	}
	if tlsConfig != nil {
		t.TLSClientConfig = tlsConfig.Clone()
	}
	return &http.Client{Transport: t}
}

// Run connects to the server and runs assigned jobs until ctx is canceled,
// reconnecting with exponential backoff whenever the connection is lost.
//
// On cancellation the running job is stopped, its result is delivered
// (bounded by Config.FlushTimeout) and then the connection is closed.
func (a *Agent) Run(ctx context.Context) error {
	// Buffered so the reader never blocks; busy guarantees one job in flight.
	jobs := make(chan models.JobAssignment, 1)

	// The connection outlives ctx so the final result can still be sent.
	connCtx, stopConn := context.WithCancel(context.WithoutCancel(ctx))
	defer stopConn()

	execDone := make(chan struct{})
	go func() {
		defer close(execDone)
		a.executeJobs(ctx, jobs)
	}()

	go func() {
		select {
		case <-execDone:
		case <-connCtx.Done():
			return
		}
		flushCtx, cancel := context.WithTimeout(connCtx, a.cfg.FlushTimeout)
		defer cancel()
		if err := a.out.flush(flushCtx); err != nil {
			a.log.WarnContext(flushCtx, "shutting down with undelivered messages", "error", err)
		}
		stopConn()
	}()

	// Before the server hears of this agent and hands its old jobs out
	// again: what a crash left running must not run beside the new run.
	a.sweep(ctx, "an earlier run of this agent", a.labels(0))

	a.connectLoop(connCtx, ctx.Done(), jobs)
	<-execDone
	return nil
}

// connectLoop keeps a session open until ctx is canceled.
func (a *Agent) connectLoop(ctx context.Context, stopping <-chan struct{}, jobs chan<- models.JobAssignment) {
	bo := newBackoff(a.cfg.MinBackoff, a.cfg.MaxBackoff)
	for {
		connected, err := a.session(ctx, stopping, jobs)
		if ctx.Err() != nil {
			return
		}
		if connected {
			bo.Reset()
		}

		delay := bo.Next()
		a.log.WarnContext(ctx, "connection to server lost, reconnecting",
			"server", a.cfg.ServerURL, "error", err, "retry_in", delay)

		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// session runs one WebSocket connection until it fails or ctx is canceled.
// connected reports whether the handshake succeeded.
func (a *Agent) session(ctx context.Context, stopping <-chan struct{}, jobs chan<- models.JobAssignment) (connected bool, err error) {
	header := http.Header{}
	header.Set(agentHeader, a.cfg.Name)
	if a.cfg.Token != "" {
		header.Set("Authorization", "Bearer "+a.cfg.Token)
	}
	opts := &websocket.DialOptions{HTTPHeader: header, HTTPClient: a.client}

	conn, resp, err := websocket.Dial(ctx, a.cfg.ServerURL, opts)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusUnauthorized {
			return false, fmt.Errorf("dial %s: server rejected the agent token: %w", a.cfg.ServerURL, err)
		}
		return false, fmt.Errorf("dial %s: %w", a.cfg.ServerURL, err)
	}
	defer conn.CloseNow()
	conn.SetReadLimit(maxMessageBytes)

	a.log.InfoContext(ctx, "connected to server", "server", a.cfg.ServerURL)

	// Written before the writer goroutine starts, so there is still a single writer.
	hello, err := models.NewMessage(models.MsgAgentHello, models.AgentHello{
		Name:         a.cfg.Name,
		Capacity:     1,
		RunningJobID: a.runningJob.Load(),
		Labels:       a.cfg.Labels,
	})
	if err != nil {
		return true, err
	}
	if err := writeMessage(ctx, conn, hello); err != nil {
		return true, err
	}

	// Closed by the reader when the server announces it is shutting down.
	draining := make(chan struct{})
	var drainOnce sync.Once
	drain := func() { drainOnce.Do(func() { close(draining) }) }

	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return a.writeLoop(gctx, conn, draining) })
	g.Go(func() error { return a.readLoop(gctx, conn, stopping, jobs, drain) })
	err = g.Wait()

	if ctx.Err() != nil {
		_ = conn.Close(websocket.StatusNormalClosure, "agent shutting down")
	}
	return true, err
}

// writeLoop is the only goroutine that writes to conn after the hello. It
// first resends what an earlier connection left unacknowledged. When
// draining is closed it stops taking messages from the outbox and closes
// the connection, so the server processes everything sent so far.
func (a *Agent) writeLoop(ctx context.Context, conn *websocket.Conn, draining <-chan struct{}) error {
	for _, msg := range a.out.unacked() {
		if err := writeMessage(ctx, conn, msg); err != nil {
			return err
		}
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-draining:
			a.log.InfoContext(ctx, "server is shutting down, closing connection")
			_ = conn.Close(websocket.StatusNormalClosure, "server closing")
			return errServerClosing
		case msg := <-a.out.ch:
			// A failed write leaves the message unacknowledged, so it is
			// sent again on the next connection.
			if err := writeMessage(ctx, conn, a.out.take(msg)); err != nil {
				return err
			}
		}
	}
}

func (a *Agent) readLoop(ctx context.Context, conn *websocket.Conn, stopping <-chan struct{},
	jobs chan<- models.JobAssignment, drain func()) error {
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return fmt.Errorf("read from server: %w", err)
		}

		var msg models.Message
		if err := json.Unmarshal(data, &msg); err != nil {
			a.log.WarnContext(ctx, "ignoring malformed message", "error", err)
			continue
		}

		switch msg.Type {
		case models.MsgJobAssigned:
			var job models.JobAssignment
			if err := msg.Decode(&job); err != nil {
				a.log.WarnContext(ctx, "ignoring malformed job assignment", "error", err)
				continue
			}
			a.accept(ctx, stopping, jobs, job)
		case models.MsgServerClosing:
			// Keep reading: the close handshake needs a reader.
			drain()
		case models.MsgJobCancel:
			var c models.JobCancel
			if err := msg.Decode(&c); err != nil {
				a.log.WarnContext(ctx, "ignoring malformed cancel request", "error", err)
				continue
			}
			a.cancel(ctx, c.JobID)
		case models.MsgAck:
			var ack models.Ack
			if err := msg.Decode(&ack); err != nil {
				a.log.WarnContext(ctx, "ignoring malformed ack", "error", err)
				continue
			}
			a.acked(ack.ID)
		default:
			a.log.DebugContext(ctx, "ignoring unknown message", "type", msg.Type)
		}
	}
}

// cancel stops job jobID if it is running, or marks it to be stopped as
// soon as it starts if it was accepted but not started yet.
func (a *Agent) cancel(ctx context.Context, jobID int64) {
	a.jobMu.Lock()
	defer a.jobMu.Unlock()
	switch {
	case a.jobID == jobID && a.cancelJob != nil:
		a.log.InfoContext(ctx, "canceling job", "job_id", jobID)
		a.cancelJob(errCanceledByServer)
	case a.runningJob.Load() == jobID:
		a.cancelLater[jobID] = true
	default:
		a.log.DebugContext(ctx, "ignoring cancel for a job not held", "job_id", jobID)
	}
}

// acked forgets acknowledged messages. Once a job's result is acknowledged
// the agent no longer reports the job as running.
func (a *Agent) acked(id int64) {
	for _, msg := range a.out.ack(id) {
		if msg.Type != models.MsgJobResult {
			continue
		}
		var res models.JobResult
		if msg.Decode(&res) == nil {
			a.runningJob.CompareAndSwap(res.JobID, 0)
		}
	}
}

// accept hands job to the executor or rejects it.
func (a *Agent) accept(ctx context.Context, stopping <-chan struct{}, jobs chan<- models.JobAssignment, job models.JobAssignment) {
	select {
	case <-stopping:
		a.reject(ctx, job.JobID, "agent shutting down")
		return
	default:
	}
	if !a.busy.CompareAndSwap(false, true) {
		a.reject(ctx, job.JobID, "agent busy")
		return
	}
	a.log.InfoContext(ctx, "job assigned", "job_id", job.JobID, "steps", len(job.Steps))
	// Set here, not in the executor, so a hello sent right after this
	// message was read already reports the job.
	a.runningJob.Store(job.JobID)
	jobs <- job
}

func (a *Agent) reject(ctx context.Context, jobID int64, reason string) {
	a.log.WarnContext(ctx, "rejecting job", "job_id", jobID, "reason", reason)
	a.enqueue(ctx, models.MsgJobRejected, models.JobRejected{JobID: jobID, Reason: reason})
}

// enqueue queues a message other than a log, without blocking.
func (a *Agent) enqueue(ctx context.Context, typ models.MessageType, payload any) {
	msg, err := models.NewMessage(typ, payload)
	if err != nil {
		a.log.ErrorContext(ctx, "encode message", "type", typ, "error", err)
		return
	}
	if err := a.out.tryPut(queued{Message: msg}); err != nil {
		a.log.WarnContext(ctx, "dropping message", "type", typ, "error", err)
	}
}

func writeMessage(ctx context.Context, conn *websocket.Conn, msg models.Message) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("encode %s message: %w", msg.Type, err)
	}
	if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
		return fmt.Errorf("write %s message: %w", msg.Type, err)
	}
	return nil
}
