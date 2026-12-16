// Package webhook receives and sends webhooks in a Laravel Go application, in
// the spirit of spatie/laravel-webhook-client and spatie/laravel-webhook-server
// combined.
//
// To receive webhooks, describe each provider as an [Endpoint]. The package
// adds a bare route for each (no session, no CSRF check), verifies the
// signature of each call against the raw body, stores valid calls in the
// webhook_calls table, and processes them on the queue:
//
//	Packages: []laravel.Package{
//		webhook.New(func(cfg *webhook.Config) {
//			cfg.Endpoints = []webhook.Endpoint{{
//				Name:      "stripe",
//				Path:      "/webhooks/stripe",
//				Validator: webhook.Stripe(5 * time.Minute),
//				Handle:    billing.HandleStripeWebhook,
//			}}
//		}),
//	},
//
// To send a webhook, build it with [Send] and dispatch it. A queued job signs
// the JSON body, posts it, and retries with exponential backoff:
//
//	_, err := webhook.Send("https://example.com/hooks").
//		Payload(map[string]any{"event": "order.shipped", "id": order.ID}).
//		Secret(customer.WebhookSecret).
//		Dispatch(r)
package webhook

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/schedule"

	"github.com/crenspire/laravel-go-webhook/migrations"
)

// Config is the package's settings.
type Config struct {
	// SignatureHeader is the header that carries the signature of the
	// webhooks the package sends, and of the calls an [Endpoint] receives
	// with the default [HMAC] validator. WEBHOOK_SIGNATURE_HEADER sets it,
	// and it is "Signature" unless set.
	SignatureHeader string
	// Timeout is how long a sent webhook waits for its response.
	// WEBHOOK_TIMEOUT sets it, in seconds ("3") or as a duration ("1500ms"),
	// and it is 3 seconds unless set.
	Timeout time.Duration
	// Tries is how many times a queued webhook is attempted before it fails
	// for good. WEBHOOK_TRIES sets it, and it is 3 unless set.
	Tries int
	// Backoff are the waits before each retry of a sent webhook; the last
	// one repeats. Set it in code. Unless set, the waits grow tenfold from
	// 10 seconds, as [Exponential] (10*time.Second, 10, Tries-1) returns.
	Backoff []time.Duration
	// Queue is the queue that sent webhooks and received calls are
	// processed on. WEBHOOK_QUEUE sets it, and the connection's default
	// queue is used unless set.
	Queue string
	// PruneDays is how many days of received calls webhook:prune keeps
	// when it runs without --days. WEBHOOK_PRUNE_DAYS sets it, and it is 30
	// unless set.
	PruneDays int
	// SchedulePrune runs webhook:prune every day at midnight on the
	// application's scheduler. WEBHOOK_SCHEDULE_PRUNE sets it, and it is
	// off unless set.
	SchedulePrune bool
	// VerifySSL checks the TLS certificate of the hosts webhooks are sent
	// to. WEBHOOK_VERIFY_SSL sets it, and it is on unless set. Turn it off
	// only for hosts with self-signed certificates you trust.
	VerifySSL bool
	// UserAgent is the User-Agent header of sent webhooks.
	// WEBHOOK_USER_AGENT sets it, and the application's HTTP client's
	// User-Agent is used unless set.
	UserAgent string
	// Signer computes the signature of sent webhooks from the JSON body and
	// the secret. Set it in code. Unless set, it is [Sign]: the hex
	// HMAC-SHA256 of the body.
	Signer func(payload []byte, secret string) string
	// Endpoints are the webhooks the application receives. Set them in
	// code. An endpoint without a Secret reads it from
	// WEBHOOK_<NAME>_SECRET, such as WEBHOOK_STRIPE_SECRET.
	Endpoints []Endpoint
}

// Webhook is the package. Install it with laravel.Options.Packages.
type Webhook struct {
	configure []func(cfg *Config)
	cfg       Config
	endpoints map[string]Endpoint
}

// New returns the package. Each configure function changes the settings that
// the package read from the environment:
//
//	webhook.New(func(cfg *webhook.Config) {
//		cfg.Endpoints = []webhook.Endpoint{{Name: "github", Path: "/webhooks/github", Validator: webhook.GitHub(), Handle: HandleGitHub}}
//	})
func New(configure ...func(cfg *Config)) *Webhook {
	return &Webhook{configure: configure}
}

// Register installs the package in an application.
func (w *Webhook) Register(app *laravel.Registrar) error {
	env := app.Env()
	cfg := Config{
		SignatureHeader: env.String("WEBHOOK_SIGNATURE_HEADER", "Signature"),
		Timeout:         env.Value("WEBHOOK_TIMEOUT", 3*time.Second, parseSeconds),
		Tries:           env.Int("WEBHOOK_TRIES", 3),
		Queue:           env.String("WEBHOOK_QUEUE", ""),
		PruneDays:       env.Int("WEBHOOK_PRUNE_DAYS", 30),
		SchedulePrune:   env.Bool("WEBHOOK_SCHEDULE_PRUNE", false),
		VerifySSL:       env.Bool("WEBHOOK_VERIFY_SSL", true),
		UserAgent:       env.String("WEBHOOK_USER_AGENT", ""),
	}
	for _, change := range w.configure {
		change(&cfg)
	}
	if cfg.Backoff == nil && cfg.Tries > 1 {
		cfg.Backoff = Exponential(10*time.Second, 10, cfg.Tries-1)
	}
	if cfg.Signer == nil {
		cfg.Signer = Sign
	}

	// Copy the endpoints, so filling in their defaults never changes the
	// configure function's slice.
	cfg.Endpoints = append([]Endpoint(nil), cfg.Endpoints...)
	for i := range cfg.Endpoints {
		ep := &cfg.Endpoints[i]
		if ep.Validator == nil {
			ep.Validator = HMAC()
		}
		if ep.Secret == "" && ep.Name != "" {
			ep.Secret = env.String(SecretVariable(ep.Name), "")
		}
		if ep.SignatureHeader == "" {
			ep.SignatureHeader = cfg.SignatureHeader
			if own, ok := ep.Validator.(interface{ DefaultHeader() string }); ok {
				ep.SignatureHeader = cmp.Or(own.DefaultHeader(), cfg.SignatureHeader)
			}
		}
	}
	if err := cfg.check(); err != nil {
		return err
	}

	w.cfg = cfg
	w.endpoints = make(map[string]Endpoint, len(cfg.Endpoints))
	for _, ep := range cfg.Endpoints {
		w.endpoints[ep.Name] = ep
	}

	app.Services(w)
	app.Migrations(migrations.All...)
	app.Jobs(ProcessCall{}, CallWebhook{})
	app.Commands(&PruneCommand{webhook: w})
	if len(cfg.Endpoints) > 0 {
		app.Bare(w.routes)
	}
	if cfg.SchedulePrune {
		app.Schedule(func(ctx context.Context, s *schedule.Schedule) {
			s.Command("webhook:prune").Daily()
		})
	}

	return nil
}

// check returns a descriptive error for each setting that can't work.
func (cfg Config) check() error {
	var errs []error
	if cfg.SignatureHeader == "" {
		errs = append(errs, errors.New("webhook: the signature header has no name: set WEBHOOK_SIGNATURE_HEADER, or leave it unset for \"Signature\""))
	}
	if cfg.Timeout <= 0 {
		errs = append(errs, fmt.Errorf("webhook: webhooks can't wait %s for a response: set WEBHOOK_TIMEOUT to a positive number of seconds", cfg.Timeout))
	}
	if cfg.Tries < 1 {
		errs = append(errs, fmt.Errorf("webhook: webhooks can't be tried %d times: set WEBHOOK_TRIES to 1 or more", cfg.Tries))
	}
	if cfg.PruneDays < 1 {
		errs = append(errs, fmt.Errorf("webhook: received calls can't be kept for %d days: set WEBHOOK_PRUNE_DAYS to 1 or more", cfg.PruneDays))
	}
	for _, wait := range cfg.Backoff {
		if wait < 0 {
			errs = append(errs, fmt.Errorf("webhook: Config.Backoff holds the negative wait %s: give each retry a wait of 0 or more", wait))
			break
		}
	}

	names, paths := map[string]bool{}, map[string]bool{}
	for _, ep := range cfg.Endpoints {
		errs = append(errs, ep.check()...)
		if ep.Name != "" && names[ep.Name] {
			errs = append(errs, fmt.Errorf("webhook: two endpoints are named %s: give each endpoint a name of its own", ep.Name))
		}
		if ep.Path != "" && paths[ep.Path] {
			errs = append(errs, fmt.Errorf("webhook: two endpoints receive calls at %s: give each endpoint a path of its own", ep.Path))
		}
		names[ep.Name], paths[ep.Path] = true, true
	}

	return errors.Join(errs...)
}

// Config returns the settings the package registered with.
func (w *Webhook) Config() Config {
	return w.cfg
}

// Endpoint returns the endpoint named name, with its defaults filled in.
func (w *Webhook) Endpoint(name string) (Endpoint, bool) {
	ep, ok := w.endpoints[name]

	return ep, ok
}

// From returns the Webhook that ctx's application installed. It panics if the
// application didn't list the package in laravel.Options.Packages.
func From(ctx context.Context) *Webhook {
	return laravel.ServicesOf[*Webhook](ctx)
}

// SecretVariable returns the environment variable an endpoint named name
// reads its secret from when it sets none: WEBHOOK_, the name in upper case
// with each other character than a letter or digit replaced by _, and
// _SECRET. For "stripe-connect", it is WEBHOOK_STRIPE_CONNECT_SECRET.
func SecretVariable(name string) string {
	upper := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z':
			return r - 'a' + 'A'
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			return r
		}

		return '_'
	}, name)

	return "WEBHOOK_" + upper + "_SECRET"
}

// parseSeconds parses a number of seconds, such as "3", or a duration, such
// as "1500ms".
func parseSeconds(s string) (time.Duration, error) {
	if seconds, err := strconv.Atoi(s); err == nil {
		return time.Duration(seconds) * time.Second, nil
	}

	return time.ParseDuration(s)
}

// Exponential returns retries waits that grow by factor from first, such as
// 10s, 100s, 1000s for Exponential(10*time.Second, 10, 3). Each wait is at
// most 100000 seconds (about 28 hours).
func Exponential(first time.Duration, factor, retries int) []time.Duration {
	const ceiling = 100000 * time.Second
	waits := make([]time.Duration, 0, max(retries, 0))
	wait := first
	for range max(retries, 0) {
		waits = append(waits, min(wait, ceiling))
		if wait < ceiling {
			wait *= time.Duration(max(factor, 1))
		}
	}

	return waits
}
