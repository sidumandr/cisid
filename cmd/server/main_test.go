package main

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sidumandr/cisid/internal/agent"
	"github.com/sidumandr/cisid/internal/config"
	"github.com/sidumandr/cisid/internal/db"
	"github.com/sidumandr/cisid/internal/db/dbtest"
	"github.com/sidumandr/cisid/internal/notify"
	"github.com/sidumandr/cisid/internal/runner"
	"github.com/sidumandr/cisid/internal/telemetry"
	"github.com/sidumandr/cisid/internal/telemetry/telemetrytest"
	"github.com/sidumandr/cisid/pkg/models"
)

const testTimeout = 5 * time.Second

var discard = slog.New(slog.DiscardHandler)

func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	return ln
}

func TestServeGracefulShutdown(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		_, _ = io.WriteString(w, "finished")
	})}
	ln := listen(t)
	url := "http://" + ln.Addr().String()

	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)
	go func() { served <- serve(ctx, srv, ln, testTimeout, discard) }()

	type result struct {
		body string
		err  error
	}
	inflight := make(chan result, 1)
	go func() {
		resp, err := http.Get(url)
		if err != nil {
			inflight <- result{err: err}
			return
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		inflight <- result{string(b), err}
	}()
	<-started

	cancel()

	// New connections are refused once shutdown has begun...
	assert.Eventually(t, func() bool {
		conn, err := net.DialTimeout("tcp", ln.Addr().String(), 100*time.Millisecond)
		if err == nil {
			conn.Close()
		}
		return err != nil
	}, testTimeout, 10*time.Millisecond)

	// ...but the in-flight request still completes.
	close(release)
	res := <-inflight
	require.NoError(t, res.err)
	assert.Equal(t, "finished", res.body)

	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(testTimeout):
		t.Fatal("serve did not return")
	}
}

func TestServeShutdownTimeout(t *testing.T) {
	started := make(chan struct{})
	stuck := make(chan struct{})
	defer close(stuck)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-stuck
	})}
	ln := listen(t)

	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)
	go func() { served <- serve(ctx, srv, ln, 50*time.Millisecond, discard) }()
	go func() {
		if resp, err := http.Get("http://" + ln.Addr().String()); err == nil {
			resp.Body.Close()
		}
	}()
	<-started

	cancel()

	select {
	case err := <-served:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(testTimeout):
		t.Fatal("serve did not give up after the shutdown timeout")
	}
}

func TestRunRejectsInvalidConfig(t *testing.T) {
	err := run(t.Context(), func(string) string { return "" }, io.Discard)
	assert.ErrorIs(t, err, config.ErrInvalidConfig)
}

func TestRunRejectsInvalidTracingConfig(t *testing.T) {
	env := map[string]string{
		"CISID_DATABASE_URL":          "postgres://cisid@127.0.0.1:1/cisid",
		"CISID_GITHUB_WEBHOOK_SECRET": "secret",
		"OTEL_EXPORTER_OTLP_ENDPOINT": "http://127.0.0.1:4317",
		"OTEL_EXPORTER_OTLP_PROTOCOL": "grpc",
	}
	err := run(t.Context(), func(k string) string { return env[k] }, io.Discard)
	assert.ErrorContains(t, err, "set up tracing")
}

// stepRunner stands in for Docker in the end-to-end test.
type stepRunner struct{}

func (stepRunner) Run(_ context.Context, step runner.Step, stdout, _ io.Writer) (int, error) {
	if step.Env["CISID_ARTIFACT_UPLOAD"] == "1" {
		// The artifacts step: a tar stream of the files to keep.
		tw := tar.NewWriter(stdout)
		report := []byte("e2e report\n")
		if err := tw.WriteHeader(&tar.Header{Name: "report.txt", Mode: 0o644, Size: int64(len(report))}); err != nil {
			return 1, err
		}
		if _, err := tw.Write(report); err != nil {
			return 1, err
		}
		return 0, tw.Close()
	}
	out := step.Env["CISID_STEP"] + " in " + step.Image + " at " + step.Env["CISID_COMMIT_SHA"] + "\n"
	if token := step.Env["DEPLOY_TOKEN"]; token != "" {
		out += "token=" + token + "\n" // a careless step printing its secret
	}
	_, err := io.WriteString(stdout, out)
	return 0, err
}

// ghStatus is a commit status as GitHub receives it.
type ghStatus struct {
	State       string `json:"state"`
	TargetURL   string `json:"target_url"`
	Description string `json:"description"`
	Context     string `json:"context"`
}

// fakeGitHub serves .cisid.yml, with extra appended, and records the
// commit statuses it receives.
func fakeGitHub(t *testing.T, extra ...string) (url string, statuses func() []ghStatus) {
	t.Helper()
	const sha = "6113728f27ae82c7b1a177c8d03f9e96e0adf246"
	var (
		mu       sync.Mutex
		received []ghStatus
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer e2e-token", r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/repos/sidumandr/cisid/contents/.cisid.yml":
			assert.Equal(t, sha, r.URL.Query().Get("ref"))
			_, _ = io.WriteString(w, "steps:\n  - name: test\n    image: golang:1.27\n    commands: [go test ./...]\n    secrets: [DEPLOY_TOKEN]\n"+
				strings.Join(extra, ""))
		case "/repos/sidumandr/cisid/statuses/" + sha:
			var st ghStatus
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&st))
			mu.Lock()
			received = append(received, st)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		default:
			t.Errorf("unexpected GitHub request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []ghStatus {
		mu.Lock()
		defer mu.Unlock()
		return append([]ghStatus(nil), received...)
	}
}

func (stepRunner) RemoveVolume(context.Context, string) error { return nil }
func (stepRunner) CreateNetwork(context.Context, string, map[string]string) error {
	return nil
}
func (stepRunner) Sweep(context.Context, map[string]string) (runner.Swept, error) {
	return runner.Swept{}, nil
}
func (stepRunner) RemoveNetwork(context.Context, string) error { return nil }
func (stepRunner) StopService(context.Context, string) error   { return nil }
func (stepRunner) StartService(_ context.Context, svc runner.Service) (string, error) {
	return "svc-" + svc.Name, nil
}

// TestRunEndToEnd starts the real server on a fresh database with a real
// agent, delivers a signed webhook, waits for the job to finish and shuts
// everything down. Both export traces to a collector. Skipped unless
// CISID_TEST_DATABASE_URL is set.
func TestRunEndToEnd(t *testing.T) {
	dbURL := dbtest.NewURL(t)
	// Without keep-alives the client never leaves a connected but idle
	// socket behind, which http.Server.Shutdown waits up to 5s for.
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	const secret = "e2e-secret"

	ln := listen(t)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())

	ghURL, statuses := fakeGitHub(t, "artifacts: [report.txt]\n")
	collector := telemetrytest.NewCollector(t)
	const apiToken = "e2e-api-token-0123456789"
	env := map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT": collector.URL(),
		"CISID_HTTP_ADDR":             addr,
		"CISID_DATABASE_URL":          dbURL,
		"CISID_GITHUB_WEBHOOK_SECRET": secret,
		"CISID_SHUTDOWN_TIMEOUT":      "5s",
		"CISID_GITHUB_API_URL":        ghURL,
		"CISID_GITHUB_TOKEN":          "e2e-token",
		"CISID_PUBLIC_URL":            "https://ci.example.com",
		"CISID_API_TOKEN":             apiToken,
		"CISID_SECRET_KEY":            "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=", // 32 bytes
		"CISID_READ_ACCESS":           "public",                                       // the test reads without signing in
	}
	var logs syncBuffer
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- run(ctx, func(k string) string { return env[k] }, &logs) }()

	base := "http://" + addr
	require.Eventually(t, func() bool {
		resp, err := client.Get(base + "/readyz")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, testTimeout, 50*time.Millisecond, "server did not become ready")

	// Store the secret the pipeline asks for.
	putReq, err := http.NewRequestWithContext(t.Context(), http.MethodPut,
		base+"/api/repos/sidumandr/cisid/secrets/DEPLOY_TOKEN", strings.NewReader(`{"value":"dep_e2e_s3cret"}`))
	require.NoError(t, err)
	putReq.Header.Set("Authorization", "Bearer "+apiToken)
	putResp, err := client.Do(putReq)
	require.NoError(t, err)
	putResp.Body.Close()
	require.Equal(t, http.StatusNoContent, putResp.StatusCode)

	// Announce passing builds to a webhook.
	var (
		hookMu     sync.Mutex
		hookBodies []string
		hookSigs   []string
	)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		hookMu.Lock()
		defer hookMu.Unlock()
		hookBodies = append(hookBodies, string(b))
		hookSigs = append(hookSigs, r.Header.Get("X-Cisid-Signature"))
	}))
	t.Cleanup(hook.Close)
	const hookPath = "/hooks/e2e-hook-credential"
	noteReq, err := http.NewRequestWithContext(t.Context(), http.MethodPut,
		base+"/api/repos/sidumandr/cisid/notifications/audit",
		strings.NewReader(`{"kind":"webhook","url":"`+hook.URL+hookPath+`","secret":"hook-signing","on":["passed"]}`))
	require.NoError(t, err)
	noteReq.Header.Set("Authorization", "Bearer "+apiToken)
	noteResp, err := client.Do(noteReq)
	require.NoError(t, err)
	noteResp.Body.Close()
	require.Equal(t, http.StatusNoContent, noteResp.StatusCode)

	agentTracing, err := telemetry.Setup(t.Context(), "cisid-agent", func(k string) string {
		return map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": collector.URL()}[k]
	})
	require.NoError(t, err)
	a, err := agent.New(agent.Config{
		ServerURL:      "ws://" + addr + "/agent/ws",
		Name:           "e2e-agent",
		MinBackoff:     10 * time.Millisecond,
		MaxBackoff:     50 * time.Millisecond,
		FlushTimeout:   2 * time.Second,
		TracerProvider: agentTracing.Provider,
	}, stepRunner{}, discard)
	require.NoError(t, err)
	agentCtx, stopAgent := context.WithCancel(t.Context())
	agentDone := make(chan error, 1)
	go func() { agentDone <- a.Run(agentCtx) }()

	body, err := os.ReadFile(filepath.Join("..", "..", "internal", "api", "testdata", "push.json"))
	require.NoError(t, err)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/webhooks/github", bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Event", "push")
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusAccepted, resp.StatusCode)

	var queued struct {
		JobID int64 `json:"job_id"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&queued))

	pool, err := pgxpool.New(t.Context(), dbURL)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	store := db.New(pool)

	var job models.Job
	// Generous like the other end-to-end waits: under -race the whole
	// module's tests compete for the machine.
	if !assert.Eventually(t, func() bool {
		job, err = store.GetJob(t.Context(), queued.JobID)
		return err == nil && job.Status.Finished()
	}, 3*testTimeout, 20*time.Millisecond) {
		t.Fatalf("job did not finish (status %q); log:\n%s", job.Status, logs.String())
	}
	assert.Equal(t, models.JobStatusSuccess, job.Status)
	assert.Equal(t, "e2e-agent", job.Agent)
	assert.Equal(t, "main", job.Branch)
	require.Len(t, job.StepResults, 3, "the agent reports how each step went")
	for i, st := range job.StepResults {
		assert.Equal(t, models.StepSuccess, st.State, "step %d", i)
		require.NotNil(t, st.FinishedAt)
	}

	jobLogs, err := store.JobLogs(t.Context(), queued.JobID)
	require.NoError(t, err)
	const sha = "6113728f27ae82c7b1a177c8d03f9e96e0adf246"
	var lines []string
	for _, l := range jobLogs {
		lines = append(lines, l.Data)
	}
	assert.Equal(t, []string{
		"clone in alpine/git:2.52.0 at " + sha + "\n",
		"test in golang:1.27 at " + sha + "\ntoken=***\n",
		"uploaded report.txt (11 B)\n",
	}, lines, "the clone step runs first, then the steps of .cisid.yml, then the artifacts are kept; the secret is masked")

	// The artifact went from the agent to the server and comes back.
	artResp, err := client.Get(fmt.Sprintf("%s/api/jobs/%d/artifacts", base, queued.JobID))
	require.NoError(t, err)
	var arts []models.Artifact
	require.NoError(t, json.NewDecoder(artResp.Body).Decode(&arts))
	artResp.Body.Close()
	require.Len(t, arts, 1)
	assert.Equal(t, "report.txt", arts[0].Name)
	assert.EqualValues(t, 11, arts[0].Size)
	dl, err := client.Get(fmt.Sprintf("%s/api/jobs/%d/artifacts/report.txt", base, queued.JobID))
	require.NoError(t, err)
	content, err := io.ReadAll(dl.Body)
	dl.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, "e2e report\n", string(content))
	assert.Equal(t, `attachment; filename*=UTF-8''report.txt`, dl.Header.Get("Content-Disposition"))

	// GitHub sees the commit go from pending to success, linked to the job.
	require.Eventually(t, func() bool {
		sts := statuses()
		return len(sts) > 0 && sts[len(sts)-1].State == "success"
	}, testTimeout, 20*time.Millisecond, "success status not reported")
	sts := statuses()
	assert.Equal(t, "pending", sts[0].State)
	last := sts[len(sts)-1]
	assert.Equal(t, "cisid", last.Context)
	assert.Equal(t, fmt.Sprintf("https://ci.example.com/jobs/%d", queued.JobID), last.TargetURL)
	assert.True(t, strings.HasPrefix(last.Description, "Passed in "), last.Description)

	// The webhook hears that the build passed, signed.
	require.Eventually(t, func() bool {
		hookMu.Lock()
		defer hookMu.Unlock()
		return len(hookBodies) > 0
	}, testTimeout, 20*time.Millisecond, "the notification was not sent")
	hookMu.Lock()
	require.Len(t, hookBodies, 1)
	var announced notify.WebhookBody
	require.NoError(t, json.Unmarshal([]byte(hookBodies[0]), &announced))
	assert.Equal(t, "passed", announced.Result)
	assert.Equal(t, fmt.Sprintf("https://ci.example.com/jobs/%d", queued.JobID), announced.URL)
	assert.Equal(t, notify.Signature("hook-signing", []byte(hookBodies[0])), hookSigs[0])
	hookMu.Unlock()

	// So does the branch's badge.
	badgeResp, err := client.Get(base + "/api/repos/sidumandr/cisid/badge.svg?branch=main")
	require.NoError(t, err)
	badge, err := io.ReadAll(badgeResp.Body)
	badgeResp.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, "image/svg+xml", badgeResp.Header.Get("Content-Type"))
	assert.Contains(t, string(badge), ">passing</text>")

	// The API serves the job and replays its logs as a finished stream.
	listResp, err := client.Get(base + "/api/jobs")
	require.NoError(t, err)
	var listed []models.Job
	require.NoError(t, json.NewDecoder(listResp.Body).Decode(&listed))
	listResp.Body.Close()
	require.Len(t, listed, 1)
	assert.Equal(t, queued.JobID, listed[0].ID)

	streamResp, err := client.Get(fmt.Sprintf("%s/api/jobs/%d/logs/stream", base, queued.JobID))
	require.NoError(t, err)
	stream, err := io.ReadAll(streamResp.Body)
	streamResp.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, 3, strings.Count(string(stream), "event: log\n"))
	assert.Contains(t, string(stream), `"status":"success"`)

	// Stop the server first: it asks the agent to close, then exits.
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * testTimeout): // CISID_SHUTDOWN_TIMEOUT plus slack
		var stacks strings.Builder
		_ = pprof.Lookup("goroutine").WriteTo(&stacks, 1)
		t.Fatalf("server did not shut down; log:\n%s\ngoroutines:\n%s", logs.String(), stacks.String())
	}
	stopAgent()
	select {
	case err := <-agentDone:
		require.NoError(t, err)
	case <-time.After(testTimeout):
		t.Fatal("agent did not stop")
	}
	flushCtx, flushed := context.WithTimeout(t.Context(), testTimeout)
	defer flushed()
	require.NoError(t, agentTracing.Shutdown(flushCtx))

	// One trace runs from the webhook through dispatch to the agent's steps.
	webhook := findSpan(t, collector, "cisid-server", "POST /webhooks/github")
	dispatch := findSpan(t, collector, "cisid-server", "dispatch job")
	run := findSpan(t, collector, "cisid-agent", "run job")
	assert.Equal(t, webhook.SpanID, dispatch.ParentID, "dispatch continues the webhook's trace")
	assert.Equal(t, dispatch.SpanID, run.ParentID, "the agent continues the dispatch")
	assert.Equal(t, strconv.FormatInt(queued.JobID, 10), run.Attrs["cisid.job.id"])
	for _, name := range []string{"step clone", "step test"} {
		step := findSpan(t, collector, "cisid-agent", name)
		assert.Equal(t, run.SpanID, step.ParentID, name)
	}
	var fetches, reports int
	for _, s := range collector.Spans() {
		if strings.Contains(s.Name, " /api/") {
			continue // the test's own API calls are traces of their own
		}
		assert.Equal(t, webhook.TraceID, s.TraceID, "%s/%s belongs to another trace", s.Service, s.Name)
		if s.ParentID == dispatch.SpanID && s.Service == "cisid-server" {
			fetches++ // the .cisid.yml request to GitHub
		}
		if s.Name == "report commit status" {
			reports++
		}
	}
	assert.Equal(t, 1, fetches)
	assert.GreaterOrEqual(t, reports, 2, "pending and success")

	out := logs.String()
	assert.Contains(t, out, "trace_id="+webhook.TraceID, "logs carry the trace ID")
	assert.NotContains(t, out, secret, "secrets must not be logged")
	assert.NotContains(t, out, "dep_e2e_s3cret")
	assert.NotContains(t, out, hookPath, "a notification's URL is a credential")
	assert.NotContains(t, out, apiToken)
	assert.Contains(t, out, "job assigned")
	assert.Contains(t, out, "job finished")
	assert.Contains(t, out, "server stopped")
}

// findSpan returns the span service exported under name.
func findSpan(t *testing.T, c *telemetrytest.Collector, service, name string) telemetrytest.Span {
	t.Helper()
	for _, s := range c.Spans() {
		if s.Service == service && s.Name == name {
			return s
		}
	}
	t.Fatalf("no %s span %q among %d spans", service, name, len(c.Spans()))
	return telemetrytest.Span{}
}

// syncBuffer is a bytes.Buffer safe for concurrent writes from the logger.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// selfSignedCert writes a certificate for 127.0.0.1 and its key to dir and
// returns their paths and a pool trusting the certificate.
func selfSignedCert(t *testing.T, dir string) (certFile, keyFile string, roots *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "cisid test"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)

	certFile, keyFile = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600))

	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	roots = x509.NewCertPool()
	roots.AddCert(cert)
	return certFile, keyFile, roots
}

// TestRunServesTLSToAuthenticatedAgents runs the server over HTTPS with an
// agent token; an agent with the token and the CA connects over wss:// and
// runs a job, one without the token is turned away.
func TestRunServesTLSToAuthenticatedAgents(t *testing.T) {
	dbURL := dbtest.NewURL(t)
	certFile, keyFile, roots := selfSignedCert(t, t.TempDir())
	const agentToken = "tls-agent-token-0123456789"
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "steps:\n  - {name: test, image: alpine:3.22, commands: [true]}\n")
	}))
	defer gh.Close()
	ghURL := gh.URL

	ln := listen(t)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	env := map[string]string{
		"CISID_HTTP_ADDR":             addr,
		"CISID_DATABASE_URL":          dbURL,
		"CISID_GITHUB_WEBHOOK_SECRET": "tls-secret",
		"CISID_SHUTDOWN_TIMEOUT":      "5s",
		"CISID_AGENT_TOKEN":           agentToken,
		"CISID_TLS_CERT_FILE":         certFile,
		"CISID_TLS_KEY_FILE":          keyFile,
		"CISID_GITHUB_API_URL":        ghURL,
	}
	var logs syncBuffer
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- run(ctx, func(k string) string { return env[k] }, &logs) }()

	tlsConfig := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: tlsConfig, DisableKeepAlives: true}}
	base := "https://" + addr
	require.Eventually(t, func() bool {
		resp, err := client.Get(base + "/readyz")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, testTimeout, 50*time.Millisecond, "server did not become ready over HTTPS")

	startAgent := func(token string) (*agent.Agent, func()) {
		a, err := agent.New(agent.Config{
			ServerURL: "wss://" + addr + "/agent/ws", Name: "tls-agent", Token: token, TLS: tlsConfig,
			MinBackoff: 10 * time.Millisecond, MaxBackoff: 50 * time.Millisecond, FlushTimeout: 2 * time.Second,
		}, stepRunner{}, discard)
		require.NoError(t, err)
		actx, stop := context.WithCancel(t.Context())
		stopped := make(chan struct{})
		go func() { defer close(stopped); _ = a.Run(actx) }()
		return a, func() { stop(); <-stopped }
	}

	_, stopIntruder := startAgent("wrong-token-0123456789")
	require.Eventually(t, func() bool { return strings.Contains(logs.String(), "rejected agent with missing or wrong token") },
		testTimeout, 20*time.Millisecond)
	stopIntruder()

	pool, err := pgxpool.New(t.Context(), dbURL)
	require.NoError(t, err)
	defer pool.Close()
	store := db.New(pool)
	id, err := store.CreateJob(t.Context(), models.Job{
		Repo: "sidumandr/cisid", CloneURL: "https://github.com/sidumandr/cisid.git", Branch: "main",
		CommitSHA: "9999999999999999999999999999999999999999", Status: models.JobStatusPending,
	})
	require.NoError(t, err)

	// The agent registering wakes the dispatcher, which finds the job.
	_, stopAgent := startAgent(agentToken)
	defer stopAgent()

	var job models.Job
	require.Eventually(t, func() bool {
		job, err = store.GetJob(t.Context(), id)
		return err == nil && job.Status.Finished()
	}, 3*testTimeout, 50*time.Millisecond, "job did not finish")
	assert.Equal(t, models.JobStatusSuccess, job.Status)
	assert.Equal(t, "tls-agent", job.Agent)

	cancel()
	select {
	case err := <-done:
		require.NoError(t, err, logs.String())
	case <-time.After(2 * testTimeout):
		t.Fatalf("server did not shut down; log:\n%s", logs.String())
	}
	assert.NotContains(t, logs.String(), agentToken)
}
