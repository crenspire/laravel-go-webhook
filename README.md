# Webhook

<!-- crenspire:header -->
[![Go Reference](https://pkg.go.dev/badge/github.com/crenspire/laravel-go-webhook.svg)](https://pkg.go.dev/github.com/crenspire/laravel-go-webhook) ![Laravel Go 0.4](https://img.shields.io/badge/Laravel%20Go-0.4-ff2d20) ![Go 1.27+](https://img.shields.io/badge/go-1.27%2B-00add8) [![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

Also available for Laravel Rust: [crenspire/laravel-rust-webhook](https://github.com/crenspire/laravel-rust-webhook).

<!-- crenspire:docs -->
**Documentation:** [crenspire.github.io/laravel-go-webhook](https://crenspire.github.io/laravel-go-webhook/)

Receive and send webhooks in [Laravel Go](https://laravel.com/go), in the spirit of `spatie/laravel-webhook-client` and `spatie/laravel-webhook-server` combined.

> [!NOTE]
> Laravel Go is in beta (0.x). This package targets `go.laravel.com` v0.4 and may need changes when the framework releases breaking changes.

- [Installation](#installation)
- [Configuration](#configuration)
- [Receiving webhooks](#receiving-webhooks)
    - [Endpoints](#endpoints)
    - [Signatures](#signatures)
    - [Processing calls](#processing-calls)
    - [Pruning calls](#pruning-calls)
- [Sending webhooks](#sending-webhooks)
    - [Retries](#retries)
    - [Events](#events)
- [Testing](#testing)
- [Roadmap](#roadmap)

## Installation

```shell
go get github.com/crenspire/laravel-go-webhook
```

List the package in `bootstrap/app.go`:

```go
import "github.com/crenspire/laravel-go-webhook"

func Options() laravel.Options {
	return laravel.Options{
		Packages: []laravel.Package{
			webhook.New(func(cfg *webhook.Config) {
				cfg.Endpoints = []webhook.Endpoint{
					{Name: "stripe", Path: "/webhooks/stripe", Validator: webhook.Stripe(5 * time.Minute), Handle: billing.HandleStripe},
					{Name: "github", Path: "/webhooks/github", Validator: webhook.GitHub(), Handle: deploys.HandleGitHub},
				}
			}),
		},
		// ...
	}
}
```

Then run your migrations, which add the `webhook_calls` table:

```shell
laravel migrate
```

## Configuration

| Variable | Default | Meaning |
| --- | --- | --- |
| `WEBHOOK_SIGNATURE_HEADER` | `Signature` | Header that carries the signature of sent webhooks, and of received calls checked by the default `HMAC` validator. |
| `WEBHOOK_TIMEOUT` | `3` | How long a sent webhook waits for its response, in seconds (`3`) or as a duration (`1500ms`). |
| `WEBHOOK_TRIES` | `3` | How many times a queued webhook is attempted. |
| `WEBHOOK_QUEUE` | connection default | Queue for sent webhooks and for processing received calls. |
| `WEBHOOK_PRUNE_DAYS` | `30` | Days of received calls that `webhook:prune` keeps. |
| `WEBHOOK_SCHEDULE_PRUNE` | `false` | Run `webhook:prune` daily on the scheduler. |
| `WEBHOOK_VERIFY_SSL` | `true` | Check the TLS certificate of the hosts webhooks are sent to. |
| `WEBHOOK_USER_AGENT` | the app's | `User-Agent` of sent webhooks. |
| `WEBHOOK_<NAME>_SECRET` | none | Signing secret of the endpoint `<name>` when it sets no `Secret` (`WEBHOOK_STRIPE_SECRET`). |

In code, you may also set `Backoff` (the waits between retries) and `Signer` (how sent webhooks are signed). The application refuses to start when a setting can't work, such as an endpoint without a secret.

## Receiving webhooks

### Endpoints

Each `webhook.Endpoint` adds a bare `POST` route (no session, no CSRF check, no `/api` prefix) named `webhook.<name>`. A call to it:

1. has its signature checked against the raw body. A call without a signature is answered with `401`, a wrong or expired one with `403`, and a `webhook.InvalidSignature` event is dispatched;
2. passes the endpoint's `ShouldProcess` filter, if any. A refused call is answered `200` and not stored;
3. is stored in `webhook_calls` (`name`, `url`, `headers`, `payload` as JSON when the body is JSON, `raw_payload`, `exception`, `processed_at`, timestamps);
4. is processed on the queue, and answered with `{"message":"ok"}` (or your `Respond` function's response).

```go
webhook.Endpoint{
	Name:      "github",
	Path:      "/webhooks/github",
	Validator: webhook.GitHub(),
	ShouldProcess: func(r *web.Request, payload []byte) bool {
		return r.Header.Get("X-GitHub-Event") == "push"
	},
	StoreHeaders: []string{"X-GitHub-Event", "X-GitHub-Delivery"},
	Handle:       deploys.HandleGitHub,
}
```

`StoreHeaders` left `nil` stores every header; an empty slice stores none.

### Signatures

| Validator | Header (default) | Format |
| --- | --- | --- |
| `webhook.HMAC()` (default) | `WEBHOOK_SIGNATURE_HEADER` | hex HMAC-SHA256 of the raw body |
| `webhook.GitHub()` | `X-Hub-Signature-256` | `sha256=<hex HMAC-SHA256>` |
| `webhook.Stripe(tolerance)` | `Stripe-Signature` | `t=<unix>,v1=<hex HMAC-SHA256 of "<unix>.<body>">`, any of several `v1`, timestamp within `tolerance` |

Every comparison is constant-time. Set `SignatureHeader` on an endpoint to read another header. For anything else, write a `webhook.SignatureValidator`, or a `webhook.ValidatorFunc`, returning `webhook.ErrMissingSignature`, `ErrInvalidSignature`, or `ErrSignatureExpired`.

### Processing calls

`Handle` runs in the package's `webhook.ProcessCall` job. Success sets `processed_at`; an error is stored in `exception`, dispatches `webhook.CallFailed`, and fails the job:

```go
func HandleStripe(ctx context.Context, call webhook.Call) error {
	event, err := webhook.PayloadAs[StripeEvent](call)
	if err != nil {
		return err
	}

	// ...
	return nil
}
```

To process calls with a job of your own, set `Job` instead of `Handle`, list the job type in your application's jobs, and record the outcome with `webhook.MarkProcessed` / `webhook.MarkFailed`:

```go
Job: func(call webhook.Call) any { return jobs.HandleStripe{CallID: call.ID} },
```

Process a stored call again with `webhook.Process(ctx, call)`.

When your queue runs jobs at once (the `sync` connection), a failing handler doesn't fail the response: the call already records the error, and the provider would only send it again.

### Pruning calls

```shell
laravel webhook:prune              # older than WEBHOOK_PRUNE_DAYS
laravel webhook:prune --days=7 stripe
```

Or call `webhook.Prune(ctx, days, endpoints...)`. Set `WEBHOOK_SCHEDULE_PRUNE=true` to run it daily.

## Sending webhooks

```go
_, err := webhook.Send("https://example.com/hooks").
	Payload(map[string]any{"event": "order.shipped", "id": order.ID}).
	Secret(subscription.Secret).
	Headers(map[string]string{"X-Tenant": "acme"}).
	Meta(map[string]any{"subscription_id": subscription.ID}).
	Tries(5).
	Backoff(10*time.Second, time.Minute, 10*time.Minute).
	Dispatch(r)
```

`Dispatch` queues a `webhook.CallWebhook` job that posts the JSON body with a `Signature` header (the hex HMAC-SHA256 of the body; set `Config.Signer` for another scheme), waiting `WEBHOOK_TIMEOUT` for a 2xx response. The signature is computed at dispatch, so the queue stores the signature, not the secret.

Other options: `Method`, `Header`, `Timeout`, `VerifySSL(false)`, `UserAgent`, `SignatureHeader`, `OnQueue`, `OnConnection`, `Delay`, and `DoNotSign` (a webhook without a secret fails to dispatch unless you call it).

`DispatchSync(ctx)` sends the webhook now, in-process, retrying after the backoff, and returns the last error. `Job(ctx)` returns the job without dispatching it.

### Retries

A failed attempt (connection error, timeout, or non-2xx status) fails the job, and the queue retries it up to `Tries` times, waiting `Backoff` between attempts. Unless set, the waits grow tenfold from 10 seconds (10s, 100s, 1000s, ...), as `webhook.Exponential(10*time.Second, 10, tries-1)` returns. Once the last attempt fails, the queue records the job in its failed jobs table.

### Events

| Event | When |
| --- | --- |
| `webhook.WebhookSent` | An attempt got a 2xx response |
| `webhook.WebhookAttemptFailed` | A queued attempt failed (the queue may retry it) |
| `webhook.WebhookFailed` | The webhook failed for good |
| `webhook.InvalidSignature` | A received call was refused |
| `webhook.CallFailed` | Processing a received call failed |

```go
laravel.Listen(func(ctx context.Context, e webhook.WebhookFailed) error {
	return subscriptions.Disable(ctx, e.Webhook.Meta["subscription_id"])
})
```

## Testing

Sign test calls with `webhook.Sign(body, secret)` or `webhook.StripeHeader(body, secret, client.Now())`:

```go
client.WithHeader("Stripe-Signature", webhook.StripeHeader(body, secret, client.Now())).
	PostBody("/webhooks/stripe", "application/json", body).
	AssertOK()
```

Fake sent webhooks with `httpclienttest.New(client)`, or assert they were queued with `queuetest.New(client)`:

```go
queued.AssertPushed(func(job queuetest.Job[webhook.CallWebhook]) bool {
	return job.Job.URL == "https://example.com/hooks"
})
```

The package's own tests run with `go test ./...` (after `go mod tidy`).

## Roadmap

- Per-endpoint queue and connection.
- Storing outgoing webhook attempts in a table of their own.
- More ready validators (Shopify, Slack, Paddle).

## More packages

This package is one of crenspire's community packages for Laravel Go. See them all at [github.com/crenspire](https://github.com/crenspire).

## License

MIT. See [LICENSE](LICENSE).
