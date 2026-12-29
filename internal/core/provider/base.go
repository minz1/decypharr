package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/sirrobot01/decypharr/internal/core/outcome"
)

const DefaultSettleWindow = 2 * time.Minute

type Config struct {
	Name         string
	AccountID    string
	APIKey       string
	BaseURL      string
	UserAgent    string
	HTTP         Doer
	SettleWindow time.Duration
	Now          func() time.Time
	Wait         func(context.Context, time.Duration) error
	AllowFile    func(name string, size int64) bool
}

type pauser interface {
	Pause(d time.Duration)
}

type Base struct {
	config Config
}

func NewBase(config Config, defaultName, defaultURL string) (Base, error) {
	if config.Name == "" {
		config.Name = defaultName
	}
	if config.BaseURL == "" {
		config.BaseURL = defaultURL
	}
	config.BaseURL = strings.TrimSuffix(config.BaseURL, "/")
	var problems []error
	require := func(ok bool, problem string) {
		if !ok {
			problems = append(problems, errors.New(problem))
		}
	}
	require(config.AccountID != "", "no account id")
	require(config.APIKey != "", "no API key")
	require(!isNil(config.HTTP), "no HTTP client")
	require(config.SettleWindow >= 0, "negative settle window")
	if err := errors.Join(problems...); err != nil {
		return Base{}, fmt.Errorf("provider %s: %w", config.Name, err)
	}
	if config.SettleWindow == 0 {
		config.SettleWindow = DefaultSettleWindow
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	if config.Wait == nil {
		config.Wait = wait
	}
	config.HTTP = withoutRedirects(config.HTTP)
	return Base{config: config}, nil
}

func isNil(value any) bool {
	reflected := reflect.ValueOf(value)
	nillable := []reflect.Kind{
		reflect.Pointer,
		reflect.Func,
		reflect.Map,
		reflect.Chan,
		reflect.Slice,
		reflect.Interface,
		reflect.UnsafePointer,
	}
	return !reflected.IsValid() || slices.Contains(nillable, reflected.Kind()) && reflected.IsNil()
}

func withoutRedirects(doer Doer) Doer {
	client, ok := doer.(*http.Client)
	if !ok {
		return doer
	}
	clone := *client
	clone.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &clone
}

func wait(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
	return ctx.Err()
}

func (b *Base) Provider() string { return b.config.Name }

func (b *Base) AccountID() string { return b.config.AccountID }

func (b *Base) Key() string { return b.config.APIKey }

func (b *Base) Scope() outcome.PlacementContext {
	return outcome.PlacementContext{Provider: b.config.Name, AccountID: b.config.AccountID}
}

func (b *Base) Placement(providerTorrentID string, addedAt time.Time) outcome.PlacementContext {
	placement := b.Scope()
	placement.ProviderTorrentID, placement.AddedAt = providerTorrentID, addedAt
	return placement
}

func (b *Base) Added(providerTorrentID string) outcome.PlacementContext {
	return b.Placement(providerTorrentID, b.config.Now())
}

func (b *Base) Owns(placement outcome.PlacementContext) bool {
	return placement.Named() && placement.Provider == b.config.Name && placement.AccountID == b.config.AccountID
}

func (b *Base) Wait(ctx context.Context, d time.Duration) error { return b.config.Wait(ctx, d) }

func (b *Base) Cooldown(d time.Duration) {
	if paced, ok := b.config.HTTP.(pauser); ok {
		paced.Pause(d)
	}
}

func (b *Base) Allows(file File) bool {
	return file.Archive || b.config.AllowFile == nil || b.config.AllowFile(file.base(), file.Size)
}
