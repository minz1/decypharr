package nntp

import (
	"bufio"
	"context"
	"errors"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/testutil/nntpd"
)

func TestFailoverAttributesMissingArticleToActualProvider(t *testing.T) {
	t.Parallel()
	first, err := nntpd.New(nntpd.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := nntpd.New(nntpd.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	host, firstPort := first.Addr()
	_, secondPort := second.Addr()
	providers := []config.UsenetProvider{
		{Host: host, Port: firstPort, MaxConnections: 1, Priority: 1, Backbone: "first"},
		{Host: "localhost", Port: secondPort, MaxConnections: 1, Priority: 2, Backbone: "second"},
	}
	cfg := &config.Config{Retries: 1, Usenet: config.Usenet{Providers: providers}}
	client, err := NewClient(newTestGroup(t), cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	var visited []string
	err = client.ExecuteWithFailover(t.Context(), WorkloadStreamDemand, func(conn *Connection) error {
		backbone := conn.pool.config.Backbone
		visited = append(visited, backbone)
		if backbone == "second" {
			return &Error{Type: ErrorTypeArticleNotFound}
		}
		if len(visited) == 1 {
			return NewConnectionError(errors.New("connection failed"))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("failover failed: %v", err)
	}
	if !slices.Equal(visited, []string{"first", "second", "first"}) {
		t.Fatalf("visited %v", visited)
	}
	for _, pp := range client.orderedPools {
		if len(pp.slots) != 0 {
			t.Fatalf("provider %s leaked an admission slot", pp.config.Host)
		}
	}
}

func TestFailoverHonorsSingleProviderRetryBudget(t *testing.T) {
	t.Parallel()
	server, err := nntpd.New(nntpd.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	host, port := server.Addr()
	client, err := NewClient(
		newTestGroup(t),
		&config.Config{
			Retries: 1,
			Usenet:  config.Usenet{Providers: []config.UsenetProvider{{Host: host, Port: port, MaxConnections: 1}}},
		},
		zerolog.Nop(),
	)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	failure := NewTimeoutError(errors.New("timeout"))
	err = client.ExecuteWithFailover(
		t.Context(),
		WorkloadStreamDemand,
		func(*Connection) error { calls++; return failure },
	)
	if calls != 2 || !errors.Is(err, ErrAllProvidersFailed) || !errors.Is(err, failure) {
		t.Fatalf("calls=%d, error=%v", calls, err)
	}
	if len(client.orderedPools[0].slots) != 0 {
		t.Fatal("retry budget exhaustion leaked an admission slot")
	}
}

func deadPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if closeErr := ln.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	return port
}

func scriptedReply(command, messageID string) string {
	if command != "STAT" && command != "BODY" {
		return ""
	}
	code, _, ok := strings.Cut(strings.Trim(messageID, "<>"), "@")
	if _, convErr := strconv.Atoi(code); !ok || convErr != nil || code == scriptBodyCode {
		return ""
	}
	return code + " scripted"
}

const scriptBodyCode = "222"

func livePort(t *testing.T) int {
	t.Helper()
	server, err := nntpd.New(nntpd.Config{Reply: scriptedReply})
	if err != nil {
		t.Fatal(err)
	}
	server.AddArticle("<"+scriptBodyCode+"@script>", []byte("no yenc data here\r\n"))
	t.Cleanup(server.Close)
	_, port := server.Addr()
	return port
}

func failoverProvider(
	host string, port int, user string, priority int, backbone string, backup bool,
) config.UsenetProvider {
	return config.UsenetProvider{
		Host: host, Port: port, Username: user, MaxConnections: 1,
		Priority: priority, Backbone: backbone, Backup: backup,
	}
}

func failoverClient(t *testing.T, retries int, providers ...config.UsenetProvider) *Client {
	t.Helper()
	client, err := NewClient(
		newTestGroup(t),
		&config.Config{Retries: retries, Usenet: config.Usenet{Providers: providers}},
		zerolog.Nop(),
	)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

type scriptStep struct {
	reply string
	wrap  func(error) error
}

func (s scriptStep) run(conn *Connection) error {
	var err error
	switch s.reply {
	case "":
	case scriptBodyCode:
		_, err = conn.requestBody("<" + scriptBodyCode + "@script>")
	default:
		_, _, err = conn.Stat("<" + s.reply + "@script>")
	}
	if s.wrap != nil {
		return s.wrap(err)
	}
	return err
}

func notFound430() scriptStep {
	return scriptStep{reply: "430"}
}

func raised(err error) scriptStep {
	return scriptStep{wrap: func(error) error { return err }}
}

func wrapped430(wrap func(error) error) scriptStep {
	return scriptStep{reply: "430", wrap: wrap}
}

type scripted struct {
	mu     sync.Mutex
	script map[string][]scriptStep
	seen   []string
}

func (s *scripted) fn(conn *Connection) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	user := conn.pool.config.Username
	s.seen = append(s.seen, user)
	queue := s.script[user]
	if len(queue) == 0 {
		return nil
	}
	step := queue[0]
	if len(queue) > 1 {
		s.script[user] = queue[1:]
	}
	return step.run(conn)
}

func runScripted(t *testing.T, client *Client, prove bool, script map[string][]scriptStep) ([]string, Answer, error) {
	t.Helper()
	s := &scripted{script: script}
	if !prove {
		err := client.ExecuteWithFailover(t.Context(), WorkloadDownload, s.fn)
		return s.seen, Answer{}, err
	}
	answer, err := client.ExecuteArticle(t.Context(), WorkloadDownload, s.fn)
	return s.seen, answer, err
}

func twoHosts(t *testing.T, labelA, labelB string) *Client {
	t.Helper()
	port := livePort(t)
	return failoverClient(t, 0,
		failoverProvider("127.0.0.1", port, "a", 1, labelA, false),
		failoverProvider("localhost", port, "b", 2, labelB, false),
	)
}

func TestExecuteWithFailoverNeverProves(t *testing.T) {
	t.Parallel()
	client := twoHosts(t, "", "")
	_, _, err := runScripted(t, client, false, map[string][]scriptStep{"a": {notFound430()}, "b": {notFound430()}})
	if err == nil || !IsArticleNotFoundError(err) {
		t.Fatalf("err = %v", err)
	}
}

func TestFailoverEveryProvider430IsNotFoundEverywhere(t *testing.T) {
	t.Parallel()
	script := func() map[string][]scriptStep {
		return map[string][]scriptStep{"a": {notFound430()}, "b": {notFound430()}}
	}
	_, _, plain := runScripted(t, twoHosts(t, "", ""), false, script())
	_, answer, proven := runScripted(t, twoHosts(t, "", ""), true, script())
	if answer.Kind() != AnswerMissing || !IsArticleNotFoundError(proven) || !errors.Is(proven, ErrAllProvidersFailed) {
		t.Fatalf("err = %v", proven)
	}
	if proven.Error() != plain.Error() {
		t.Fatalf("text changed: %q vs %q", proven.Error(), plain.Error())
	}
}

func TestFailoverSharedBackbone430IsNotProof(t *testing.T) {
	t.Parallel()
	client := twoHosts(t, "shared", "shared")
	seen, answer, err := runScripted(t, client, true, map[string][]scriptStep{"a": {notFound430()}})
	if answer.Kind() == AnswerMissing || !IsArticleNotFoundError(err) || !slices.Equal(seen, []string{"a"}) {
		t.Fatalf("err = %v, seen = %v", err, seen)
	}
}

func TestFailoverSameHostSecondAccountIsNotProof(t *testing.T) {
	t.Parallel()
	port := livePort(t)
	client := failoverClient(t, 0,
		failoverProvider("127.0.0.1", port, "a", 1, "", false),
		failoverProvider("127.0.0.1", port, "b", 2, "", false),
	)
	seen, answer, err := runScripted(t, client, true, map[string][]scriptStep{"a": {notFound430()}})
	if !IsArticleNotFoundError(err) || answer.Kind() == AnswerMissing || !slices.Equal(seen, []string{"a"}) {
		t.Fatalf("err = %v, seen = %v", err, seen)
	}
}

func TestFailoverBackupCoverage(t *testing.T) {
	t.Parallel()
	port := livePort(t)
	unlabelled := failoverClient(t, 0,
		failoverProvider("127.0.0.1", port, "a", 1, "", false),
		failoverProvider("127.0.0.1", port, "b", 2, "", true),
	)
	_, answer, err := runScripted(t, unlabelled, true, map[string][]scriptStep{"a": {notFound430()}})
	if answer.Kind() == AnswerMissing {
		t.Fatalf("unasked backup counted as covered: %v", err)
	}
	labelled := failoverClient(t, 0,
		failoverProvider("127.0.0.1", port, "a", 1, "shared", false),
		failoverProvider("127.0.0.1", port, "b", 2, "shared", true),
	)
	_, answer, err = runScripted(t, labelled, true, map[string][]scriptStep{"a": {notFound430()}})
	if answer.Kind() == AnswerMissing {
		t.Fatalf("unasked labelled backup counted as covered: %v", err)
	}
}

func TestFailoverRecoveredAcquireFailureIsNotProof(t *testing.T) {
	t.Parallel()
	client := failoverClient(t, 0,
		failoverProvider("localhost", deadPort(t), "a", 1, "shared", false),
		failoverProvider("127.0.0.1", livePort(t), "b", 2, "shared", false),
	)
	seen, answer, err := runScripted(t, client, true, map[string][]scriptStep{"b": {notFound430()}})
	if !IsArticleNotFoundError(err) || answer.Kind() == AnswerMissing || !slices.Equal(seen, []string{"b"}) {
		t.Fatalf("err = %v, seen = %v", err, seen)
	}
}

func TestFailoverTerminalAcquireFailureIsNotProof(t *testing.T) {
	t.Parallel()
	client := failoverClient(t, 0,
		failoverProvider("127.0.0.1", livePort(t), "a", 1, "", false),
		failoverProvider("localhost", deadPort(t), "b", 2, "", true),
	)
	_, answer, err := runScripted(t, client, true, map[string][]scriptStep{"a": {notFound430()}})
	if err == nil || answer.Kind() == AnswerMissing {
		t.Fatalf("err = %v", err)
	}
}

func TestFailoverTransientThenNotFoundIsNotProof(t *testing.T) {
	t.Parallel()
	transient := raised(NewTimeoutError(errors.New("timeout")))
	_, answer, err := runScripted(t, failoverClientRetries(t), true, map[string][]scriptStep{
		"a": {transient, notFound430()},
		"b": {notFound430()},
	})
	if !IsArticleNotFoundError(err) || answer.Kind() == AnswerMissing {
		t.Fatalf("err = %v", err)
	}
}

func failoverClientRetries(t *testing.T) *Client {
	t.Helper()
	port := livePort(t)
	return failoverClient(t, 1,
		failoverProvider("127.0.0.1", port, "a", 1, "", false),
		failoverProvider("localhost", port, "b", 2, "", false),
	)
}

func TestFailoverNotFoundThenTransientIsNotProof(t *testing.T) {
	t.Parallel()
	transient := raised(NewTimeoutError(errors.New("timeout")))
	client := failoverClientRetries(t)
	_, answer, err := runScripted(t, client, true, map[string][]scriptStep{
		"a": {notFound430()},
		"b": {transient},
	})
	if err == nil || answer.Kind() == AnswerMissing || IsArticleNotFoundError(err) {
		t.Fatalf("err = %v", err)
	}
}

func TestFailoverSingleProviderTransientThenNotFoundIsNotProof(t *testing.T) {
	t.Parallel()
	client := failoverClient(t, 1, failoverProvider("127.0.0.1", livePort(t), "a", 1, "", false))
	seen, answer, err := runScripted(t, client, true, map[string][]scriptStep{
		"a": {raised(NewTimeoutError(errors.New("timeout"))), notFound430()},
	})
	if !slices.Equal(seen, []string{"a", "a"}) || !IsArticleNotFoundError(err) || answer.Kind() == AnswerMissing {
		t.Fatalf("err = %v, seen = %v", err, seen)
	}
}

func TestFailover423IsNotProof(t *testing.T) {
	t.Parallel()
	notInGroup := scriptStep{reply: "423"}
	_, answer, err := runScripted(
		t,
		twoHosts(t, "", ""),
		true,
		map[string][]scriptStep{"a": {notInGroup}, "b": {notInGroup}},
	)
	if err == nil || answer.Kind() == AnswerMissing {
		t.Fatalf("err = %v", err)
	}
}

func TestFailoverNoDataBodyIsNotProof(t *testing.T) {
	t.Parallel()
	noData := scriptStep{reply: scriptBodyCode}
	_, answer, err := runScripted(
		t,
		twoHosts(t, "", ""),
		true,
		map[string][]scriptStep{"a": {noData}, "b": {notFound430()}},
	)
	if err == nil || answer.Kind() == AnswerMissing {
		t.Fatalf("err = %v", err)
	}
}

func TestStatProves(t *testing.T) {
	t.Parallel()
	port := livePort(t)
	client := failoverClient(t, 0,
		failoverProvider("127.0.0.1", port, "a", 1, "", false),
		failoverProvider("localhost", port, "b", 2, "", false),
	)
	_, _, answer, err := client.Stat(t.Context(), WorkloadDownload, "missing@example")
	if answer.Kind() != AnswerMissing {
		t.Fatalf("answer = %v, err = %v", answer, err)
	}
}

func TestFailoverJoined430IsNotProof(t *testing.T) {
	t.Parallel()
	joined := wrapped430(func(err error) error { return errors.Join(err, context.DeadlineExceeded) })
	_, answer, err := runScripted(
		t,
		twoHosts(t, "", ""),
		true,
		map[string][]scriptStep{"a": {joined}, "b": {notFound430()}},
	)
	if err == nil || answer.Kind() == AnswerMissing {
		t.Fatalf("err = %v", err)
	}
}

func TestFailoverTimeoutAround430IsNotProof(t *testing.T) {
	t.Parallel()
	timeout := wrapped430(func(err error) error { return NewTimeoutError(err) })
	_, answer, err := runScripted(
		t,
		twoHosts(t, "", ""),
		true,
		map[string][]scriptStep{"a": {timeout}, "b": {notFound430()}},
	)
	if err == nil || answer.Kind() == AnswerMissing {
		t.Fatalf("err = %v", err)
	}
}

type wireError = Error

type aliasEmbedded430Error struct {
	*wireError

	other error
}

func (e aliasEmbedded430Error) Unwrap() []error { return []error{e.wireError, e.other} }

func TestFailoverAliasEmbedded430BesideADeadlineIsNotProof(t *testing.T) {
	t.Parallel()
	mixed := wrapped430(func(err error) error {
		inner, ok := errors.AsType[*Error](err)
		if !ok {
			t.Error("wire 430 is not an *Error")
		}
		return aliasEmbedded430Error{wireError: inner, other: context.DeadlineExceeded}
	})
	_, answer, err := runScripted(
		t,
		twoHosts(t, "", ""),
		true,
		map[string][]scriptStep{"a": {mixed}, "b": {notFound430()}},
	)
	if err == nil || answer.Kind() == AnswerMissing {
		t.Fatalf("err = %v", err)
	}
}

type timeoutWrapError struct{ err error }

func (e timeoutWrapError) Error() string { return "timed out: " + e.err.Error() }

func (e timeoutWrapError) Unwrap() error { return e.err }

func (timeoutWrapError) Timeout() bool { return true }

func TestFailoverTimeoutWrapped430IsNotProof(t *testing.T) {
	t.Parallel()
	_, answer, err := runScripted(t, twoHosts(t, "", ""), true, map[string][]scriptStep{
		"a": {wrapped430(func(err error) error { return timeoutWrapError{err} })},
		"b": {notFound430()},
	})
	if answer.Kind() == AnswerMissing {
		t.Fatalf("a timeout around a 430 counted as a miss: %v", err)
	}
}

func TestFailoverCancelledDuringTheAttemptIsFailedWithCtxError(t *testing.T) {
	t.Parallel()
	transient := NewTimeoutError(errors.New("timeout"))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	answer, err := twoHosts(t, "", "").ExecuteArticle(ctx, WorkloadDownload, func(*Connection) error {
		cancel()
		return transient
	})
	if answer.Kind() != AnswerFailed || !errors.Is(err, context.Canceled) {
		t.Fatalf("ExecuteArticle = (%v, %v), want (AnswerFailed, context.Canceled)", answer, err)
	}
}

func TestFailoverCancelAroundTheBackoffSleep(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name         string
		timerFirst   bool
		wantAttempts int32
	}{
		{"cancel while the sleep waits kills Found() on the sleepCtx return", false, 1},
		{"sleep ends, next attempt cancelled kills Found() on the post-attempt ctx check", true, 2},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			port := livePort(t)
			synctest.Test(t, func(t *testing.T) {
				answer, attempts, err := cancelAroundBackoff(t, port, row.timerFirst)
				if answer.Kind() != AnswerFailed || !errors.Is(err, context.Canceled) {
					t.Fatalf("ExecuteArticle = (%v, %v), want (AnswerFailed, context.Canceled)", answer, err)
				}
				if attempts != row.wantAttempts {
					t.Fatalf("attempts = %d, want %d", attempts, row.wantAttempts)
				}
			})
		})
	}
}

func cancelAroundBackoff(t *testing.T, port int, timerFirst bool) (Answer, int32, error) {
	t.Helper()
	transient := NewTimeoutError(errors.New("timeout"))
	client := failoverClient(t, 1, failoverProvider("127.0.0.1", port, "a", 1, "", false))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var attempts atomic.Int32
	fn := func(*Connection) error {
		if attempts.Add(1) == 2 {
			cancel()
		}
		return transient
	}
	type outcome struct {
		answer Answer
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		answer, err := client.ExecuteArticle(ctx, WorkloadDownload, fn)
		done <- outcome{answer, err}
	}()
	synctest.Wait()
	if attempts.Load() != 1 {
		t.Fatalf("attempts before the sleep = %d, want 1", attempts.Load())
	}
	if timerFirst {
		<-time.After(retryDelay(1))
	} else {
		cancel()
	}
	got := <-done
	return got.answer, attempts.Load(), got.err
}

func TestFailoverEveryBackboneAskedAndMissingIsProof(t *testing.T) {
	t.Parallel()
	client := twoHosts(t, "one", "two")
	script := map[string][]scriptStep{"a": {notFound430()}, "b": {notFound430()}}
	seen, answer, err := runScripted(t, client, true, script)
	if answer.Kind() != AnswerMissing || !slices.Equal(seen, []string{"a", "b"}) {
		t.Fatalf("answer = %v, err = %v, seen = %v", answer, err, seen)
	}
}

func stallingPort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var serving sync.WaitGroup
	done := make(chan struct{})
	t.Cleanup(func() {
		close(done)
		_ = listener.Close()
		serving.Wait()
	})
	serving.Go(func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			serving.Go(func() { stall(conn, done) })
		}
	})
	return listener.Addr().(*net.TCPAddr).Port
}

func stall(conn net.Conn, done <-chan struct{}) {
	defer func() { _ = conn.Close() }()
	if _, err := conn.Write([]byte("200 ready\r\n")); err != nil {
		return
	}
	command, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil || !strings.HasPrefix(command, "BODY") {
		<-done
		return
	}
	head := "222 0 <slow@test> body\r\n=ybegin line=128 size=1000000 name=slow.bin\r\n"
	if _, err = conn.Write([]byte(head)); err != nil {
		return
	}
	trickle := time.NewTicker(10 * time.Millisecond)
	defer trickle.Stop()
	for {
		select {
		case <-done:
			return
		case <-trickle.C:
			if _, err = conn.Write([]byte("a")); err != nil {
				return
			}
		}
	}
}

func idleConnections(client *Client) int {
	var idle int
	for _, pool := range client.orderedPools {
		pool.mu.Lock()
		idle += len(pool.conns) + len(pool.slots)
		pool.mu.Unlock()
	}
	return idle
}

func TestAnExpiredContextAbortsAnActiveRead(t *testing.T) {
	t.Parallel()
	commands := map[string]func(ctx context.Context, client *Client) (Answer, error){
		"a stalled STAT": func(ctx context.Context, client *Client) (Answer, error) {
			_, _, answer, err := client.Stat(ctx, WorkloadDownload, "slow@test")
			return answer, err
		},
		"a trickling BODY": func(ctx context.Context, client *Client) (Answer, error) {
			return client.ExecuteArticle(ctx, WorkloadDownload, func(conn *Connection) error {
				_, _, fetchErr := conn.GetDecodedBodyWithMetadata("slow@test")
				return fetchErr
			})
		},
	}
	for name, command := range commands {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client := failoverClient(t, 0, failoverProvider("127.0.0.1", stallingPort(t), "", 1, "", false))
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			started := time.Now()
			answer, err := command(ctx, client)
			if waited := time.Since(started); waited > 5*time.Second {
				t.Fatalf("waited %v past the deadline", waited)
			}
			if !errors.Is(err, context.DeadlineExceeded) || answer.Kind() != AnswerFailed {
				t.Fatalf("answer = %v, err = %v", answer, err)
			}
			if held := idleConnections(client); held != 0 {
				t.Fatalf("%d connections or slots kept", held)
			}
		})
	}
}

func TestAConnectionInterruptedByCancellationIsNotPooled(t *testing.T) {
	t.Parallel()
	client := failoverClient(t, 0, failoverProvider("127.0.0.1", livePort(t), "a", 1, "", false))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := client.ExecuteWithFailover(ctx, WorkloadDownload, func(*Connection) error {
		cancel()
		return nil
	})
	if err != nil || idleConnections(client) != 0 {
		t.Fatalf("err = %v, held = %d", err, idleConnections(client))
	}
}
