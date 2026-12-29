package nntp

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/rs/zerolog"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/testutil/nntpd"
)

func rejected() error { return fmt.Errorf("auth: %w", classifyNNTPError(codeAuthRejected, "rejected")) }

func TestIsTransientErrorFindsAnyFaultThatCanPass(t *testing.T) {
	t.Parallel()
	dropped := NewConnectionError(errors.New("reset"))
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"none":              {nil, false},
		"connection":        {fmt.Errorf("%w: %w", ErrAllProvidersFailed, dropped), true},
		"timeout":           {NewTimeoutError(errors.New("slow")), true},
		"deadline":          {fmt.Errorf("x: %w", context.DeadlineExceeded), true},
		"busy":              {classifyNNTPError(codeServiceUnavailable, "busy"), true},
		"cancelled":         {context.Canceled, false},
		"481":               {fmt.Errorf("%w: %w", ErrAllProvidersFailed, rejected()), false},
		"permission denied": {classifyNNTPError(codePermissionDenied, "denied"), false},
		"not found":         {classifyNNTPError(codeNoSuchArticle, "gone"), false},
		"corrupt":           {NewYencDecodeError(errors.New("crc")), false},
		"untyped":           {errors.New("no eligible providers available"), false},
		"481 then dropped":  {errors.Join(rejected(), dropped), true},
		"404 then dropped":  {fmt.Errorf("%w and %w", classifyNNTPError(codeNoSuchArticle, "gone"), dropped), true},
	} {
		if got := IsTransientError(tc.err); got != tc.want {
			t.Errorf("%s: transient = %v, want %v", name, got, tc.want)
		}
	}
}

func rejectingServer(t *testing.T) *nntpd.Server {
	t.Helper()
	srv, err := nntpd.New(nntpd.Config{Reply: func(command, _ string) string {
		if command == "AUTHINFO" {
			return "481 authentication rejected"
		}
		return ""
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	return srv
}

func TestARejectedLoginHidesNoFaultOfAnotherProvider(t *testing.T) {
	t.Parallel()
	healthy, err := nntpd.New(nntpd.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(healthy.Close)
	_, rejecting := rejectingServer(t).Addr()
	_, healthyPort := healthy.Addr()
	login := config.UsenetProvider{
		Host: "localhost", Port: rejecting, Username: "u", Password: "p", MaxConnections: 1, Priority: 2,
	}
	down := config.UsenetProvider{Host: "127.0.0.1", Port: deadPort(t), MaxConnections: 1, Priority: 1}
	dropping := config.UsenetProvider{Host: "127.0.0.1", Port: healthyPort, MaxConnections: 1, Priority: 1}
	for name, tc := range map[string]struct {
		providers []config.UsenetProvider
		want      bool
	}{
		"only the rejected login": {[]config.UsenetProvider{login}, false},
		"the other is down":       {[]config.UsenetProvider{down, login}, true},
		"the other drops":         {[]config.UsenetProvider{dropping, login}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client, clientErr := NewClient(
				newTestGroup(t), &config.Config{Usenet: config.Usenet{Providers: tc.providers}}, zerolog.Nop())
			if clientErr != nil {
				t.Fatal(clientErr)
			}
			answer, got := client.ExecuteArticle(t.Context(), WorkloadDownload, func(*Connection) error {
				return NewConnectionError(errors.New("reset"))
			})
			if got == nil || IsTransientError(got) != tc.want || answer.Kind() != AnswerFailed {
				t.Fatalf("answer %v with %v, want transient %v", answer, got, tc.want)
			}
			if !errors.Is(got, &Error{Type: ErrorTypeAuthentication}) && !tc.want {
				t.Fatalf("error %v lost the rejected login", got)
			}
		})
	}
}
