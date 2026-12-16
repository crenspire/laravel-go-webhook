package webhook_test

import (
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"go.laravel.com/eventtest"
	"go.laravel.com/httpclient"
	"go.laravel.com/httpclienttest"
	"go.laravel.com/laraveltest"
	"go.laravel.com/queuetest"

	"github.com/crenspire/laravel-go-webhook"
)

const hookURL = "https://example.com/hooks"

var payload = map[string]any{"event": "order.shipped", "id": 7}

func TestDispatchQueuesASignedWebhook(t *testing.T) {
	client := newApp(t)
	queued := queuetest.New(client)

	_, err := webhook.Send(hookURL).
		Payload(payload).
		Secret(secret).
		Header("X-Tenant", "acme").
		Meta(map[string]any{"subscription": 3}).
		Tries(5).
		OnQueue("webhooks").
		Dispatch(client.Context())
	must(t, err)

	queued.AssertPushed(func(job queuetest.Job[webhook.CallWebhook]) bool {
		j := job.Job
		return job.Queue == "webhooks" &&
			j.URL == hookURL &&
			j.Body == `{"event":"order.shipped","id":7}` &&
			j.Signature == webhook.Sign([]byte(j.Body), secret) &&
			j.SignatureHeader == "Signature" &&
			j.Headers["X-Tenant"] == "acme" &&
			j.Tries == 5 &&
			len(j.BackoffMillis) == 4
	})
}

func TestTheWebhookIsPostedWithItsSignature(t *testing.T) {
	client := newApp(t)
	hooks := httpclienttest.New(client).Respond("example.com/*", httpclienttest.Status(200))
	dispatched := eventtest.New(client, eventtest.Only(webhook.WebhookSent{}, webhook.WebhookFailed{}))

	_, err := webhook.Send(hookURL).
		Payload(payload).
		Secret(secret).
		UserAgent("Acme-Webhooks/1.0").
		Meta(map[string]any{"subscription": 3}).
		Dispatch(client.Context())
	must(t, err)

	hooks.AssertSent(func(req *httpclienttest.Request) bool {
		return req.Method == http.MethodPost &&
			req.URL == hookURL &&
			req.HasHeader("Content-Type", "application/json") &&
			req.HasHeader("Signature", webhook.Sign(req.Body, secret)) &&
			req.HasHeader("User-Agent", "Acme-Webhooks/1.0") &&
			req.Data()["event"] == "order.shipped"
	})
	dispatched.AssertDispatched(func(e webhook.WebhookSent) bool {
		return e.Attempt == 1 && e.Response.Status == 200 && e.Webhook.Meta["subscription"] != nil
	})
	dispatched.AssertNotDispatched[webhook.WebhookFailed]()
}

func TestTheSignatureHeaderOfSentWebhooksIsConfigurable(t *testing.T) {
	client := newApp(t, laraveltest.Env(map[string]string{"WEBHOOK_SIGNATURE_HEADER": "X-Acme-Signature"}))
	hooks := httpclienttest.New(client)

	must(t, webhook.Send(hookURL).Payload(payload).Secret(secret).DispatchSync(client.Context()))

	hooks.AssertSent(func(req *httpclienttest.Request) bool {
		return req.HasHeader("X-Acme-Signature", webhook.Sign(req.Body, secret))
	})
}

func TestAFailedAttemptIsRetriedByTheQueue(t *testing.T) {
	client := newApp(t)
	httpclienttest.New(client).Respond("example.com/*", httpclienttest.Status(500))
	dispatched := eventtest.New(client, eventtest.Only(webhook.WebhookAttemptFailed{}, webhook.WebhookFailed{}))

	job, err := webhook.Send(hookURL).Payload(payload).Secret(secret).Tries(3).Job(client.Context())
	must(t, err)

	client.Attempt(job, queuetest.Number(2)).AssertFailed()

	dispatched.AssertDispatched(func(e webhook.WebhookAttemptFailed) bool {
		var status *httpclient.StatusError
		return e.Attempt == 2 && e.Response != nil && e.Response.Status == 500 && errors.As(e.Err, &status)
	})
	// A test attempt doesn't call Failed, as a worker that will retry doesn't.
	dispatched.AssertNotDispatched[webhook.WebhookFailed]()
}

func TestAWebhookThatFailsForGoodDispatchesWebhookFailed(t *testing.T) {
	client := newApp(t)
	httpclienttest.New(client).Respond("example.com/*", httpclienttest.FailedConnection())
	dispatched := eventtest.New(client, eventtest.Only(webhook.WebhookAttemptFailed{}, webhook.WebhookFailed{}))

	// Tests run jobs on the sync connection, which makes one attempt and
	// then calls Failed.
	_, err := webhook.Send(hookURL).Payload(payload).Secret(secret).Dispatch(client.Context())

	var unreachable *httpclient.ConnectionError
	if !errors.As(err, &unreachable) {
		t.Fatalf("got %v, want a *httpclient.ConnectionError", err)
	}
	dispatched.AssertDispatchedTimes[webhook.WebhookAttemptFailed](1)
	dispatched.AssertDispatched(func(e webhook.WebhookFailed) bool {
		return e.Attempt == 1 && e.Response == nil && errors.As(e.Err, &unreachable)
	})
}

func TestDispatchSyncRetriesInProcess(t *testing.T) {
	client := newApp(t)
	hooks := httpclienttest.New(client).Respond("example.com/*", httpclienttest.NewSequence(
		httpclienttest.Status(503),
		httpclienttest.FailedConnection(),
		httpclienttest.Status(204),
	))
	dispatched := eventtest.New(client, eventtest.Only(webhook.WebhookSent{}, webhook.WebhookFailed{}))

	err := webhook.Send(hookURL).Payload(payload).Secret(secret).
		Tries(3).
		Backoff(time.Second).
		DispatchSync(client.Context())
	must(t, err)

	hooks.AssertSentCount(3)
	dispatched.AssertDispatched(func(e webhook.WebhookSent) bool {
		return e.Attempt == 3 && e.Response.Status == 204
	})
	dispatched.AssertNotDispatched[webhook.WebhookFailed]()
}

func TestDispatchSyncFailsAfterTheLastTry(t *testing.T) {
	client := newApp(t)
	hooks := httpclienttest.New(client).Respond("example.com/*", httpclienttest.Status(500))
	dispatched := eventtest.New(client, eventtest.Only(webhook.WebhookFailed{}))

	err := webhook.Send(hookURL).Payload(payload).Secret(secret).Tries(2).Backoff(0).DispatchSync(client.Context())

	var status *httpclient.StatusError
	if !errors.As(err, &status) || status.Response.Status != 500 {
		t.Fatalf("got %v, want a 500 *httpclient.StatusError", err)
	}
	hooks.AssertSentCount(2)
	dispatched.AssertDispatched(func(e webhook.WebhookFailed) bool {
		return e.Attempt == 2 && e.Response.Status == 500
	})
}

func TestAWebhookWithoutASecretIsntSent(t *testing.T) {
	client := newApp(t)
	hooks := httpclienttest.New(client)

	if _, err := webhook.Send(hookURL).Payload(payload).Dispatch(client.Context()); err == nil {
		t.Fatal("got nil, want an error about the missing secret")
	}
	hooks.AssertNothingSent()

	must(t, webhook.Send(hookURL).Payload(payload).DoNotSign().DispatchSync(client.Context()))
	hooks.AssertSent(func(req *httpclienttest.Request) bool {
		return len(req.Header.Values("Signature")) == 0
	})
}

func TestJobOptionsComeFromTheWebhook(t *testing.T) {
	client := newApp(t, laraveltest.Env(map[string]string{"WEBHOOK_TRIES": "4", "WEBHOOK_QUEUE": "hooks", "WEBHOOK_TIMEOUT": "10"}))

	job, err := webhook.Send(hookURL).Payload(payload).Secret(secret).Job(client.Context())
	must(t, err)

	options := job.JobOptions()
	equal(t, "tries", options.Tries, 4)
	equal(t, "queue", options.Queue, "hooks")
	equal(t, "timeout", options.Timeout, 40*time.Second)
	want := []time.Duration{10 * time.Second, 100 * time.Second, 1000 * time.Second}
	if !slices.Equal(options.Backoff, want) {
		t.Errorf("backoff: got %v, want %v", options.Backoff, want)
	}

	job, err = webhook.Send(hookURL).Payload(payload).Secret(secret).Backoff(time.Minute).Job(client.Context())
	must(t, err)
	if !slices.Equal(job.JobOptions().Backoff, []time.Duration{time.Minute}) {
		t.Errorf("backoff: got %v, want [1m0s]", job.JobOptions().Backoff)
	}
}

func TestExponential(t *testing.T) {
	got := webhook.Exponential(10*time.Second, 10, 6)
	want := []time.Duration{10 * time.Second, 100 * time.Second, 1000 * time.Second, 10000 * time.Second, 100000 * time.Second, 100000 * time.Second}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if len(webhook.Exponential(time.Second, 2, 0)) != 0 {
		t.Error("got waits for no retries")
	}
}
