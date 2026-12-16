package webhook_test

import (
	"context"
	"errors"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/laraveltest"
	"go.laravel.com/model"
	"go.laravel.com/web"

	"github.com/crenspire/laravel-go-webhook"
)

const secret = "whsec_test"

// errHandler is the error the failing endpoint's Handle returns.
var errHandler = errors.New("the handler failed")

// testConfig is the package's configuration in the test application.
func testConfig(cfg *webhook.Config) {
	cfg.Endpoints = []webhook.Endpoint{
		{
			Name:   "default",
			Path:   "/webhooks/default",
			Secret: secret,
			Handle: func(ctx context.Context, call webhook.Call) error { return nil },
		},
		{
			Name:      "stripe",
			Path:      "/webhooks/stripe",
			Secret:    secret,
			Validator: webhook.Stripe(5 * time.Minute),
			Handle:    func(ctx context.Context, call webhook.Call) error { return nil },
		},
		{
			Name:      "github",
			Path:      "/webhooks/github",
			Secret:    secret,
			Validator: webhook.GitHub(),
			// Only push events are stored.
			ShouldProcess: func(r *web.Request, payload []byte) bool {
				return r.Header.Get("X-GitHub-Event") == "push"
			},
			StoreHeaders: []string{"X-GitHub-Event"},
			Handle:       func(ctx context.Context, call webhook.Call) error { return nil },
		},
		{
			Name:   "failing",
			Path:   "/webhooks/failing",
			Secret: secret,
			Handle: func(ctx context.Context, call webhook.Call) error { return errHandler },
		},
	}
}

func newApp(t testing.TB, with ...laraveltest.Option) *laraveltest.Client {
	t.Helper()

	return newAppWith(t, testConfig, with...)
}

// newAppWith builds the test application with the package configured by
// configure.
func newAppWith(t testing.TB, configure func(cfg *webhook.Config), with ...laraveltest.Option) *laraveltest.Client {
	t.Helper()

	with = append([]laraveltest.Option{
		laraveltest.Env(map[string]string{"DATABASE_URL": "sqlite::memory:"}),
		laraveltest.RefreshDatabase,
	}, with...)

	return laraveltest.New(t, laravel.Options{
		Drivers:  []db.Driver{sqlite.Driver},
		Packages: []laravel.Package{webhook.New(configure)},
	}, with...)
}

// calls returns every stored call, oldest first.
func calls(t testing.TB, ctx context.Context) []webhook.Call {
	t.Helper()

	found, err := model.Query[webhook.Call]().OrderBy("id").Get(ctx)
	must(t, err)

	return found
}

func must(t testing.TB, err error) {
	t.Helper()

	if err != nil {
		t.Fatal(err)
	}
}

func equal[T comparable](t testing.TB, what string, got, want T) {
	t.Helper()

	if got != want {
		t.Errorf("%s: got %v, want %v", what, got, want)
	}
}
