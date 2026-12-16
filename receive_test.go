package webhook_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/eventtest"
	"go.laravel.com/laraveltest"
	"go.laravel.com/queuetest"

	"github.com/crenspire/laravel-go-webhook"
)

var body = []byte(`{"type":"invoice.paid","id":42}`)

func TestAValidCallIsStoredAndProcessed(t *testing.T) {
	client := newApp(t)

	client.WithHeader("Signature", webhook.Sign(body, secret)).
		PostBody("/webhooks/default", "application/json", body).
		AssertOK()

	stored := calls(t, client.Context())
	if len(stored) != 1 {
		t.Fatalf("got %d calls, want 1", len(stored))
	}
	call := stored[0]
	equal(t, "name", call.Name, "default")
	equal(t, "raw payload", string(call.Body()), string(body))
	equal(t, "signature header", call.Header().Get("Signature"), webhook.Sign(body, secret))
	if !strings.HasSuffix(call.URL, "/webhooks/default") {
		t.Errorf("url: got %s, want it to end with /webhooks/default", call.URL)
	}
	if call.Payload == nil {
		t.Fatal("payload: got nil, want the decoded body")
	}
	payload, _ := call.Payload.V.(map[string]any)
	equal(t, "payload type", payload["type"], any("invoice.paid"))
	if call.ProcessedAt == nil {
		t.Error("processed_at: got nil, want the time the call was processed")
	}
	if call.Exception != nil {
		t.Errorf("exception: got %s, want nil", *call.Exception)
	}

	type invoiceEvent struct {
		Type string `json:"type"`
		ID   int64  `json:"id"`
	}
	decoded, err := webhook.PayloadAs[invoiceEvent](call)
	must(t, err)
	equal(t, "decoded id", decoded.ID, 42)
}

func TestACallIsProcessedOnTheQueue(t *testing.T) {
	client := newApp(t)
	queued := queuetest.New(client)

	client.WithHeader("Signature", webhook.Sign(body, secret)).
		PostBody("/webhooks/default", "application/json", body).
		AssertOK()

	stored := calls(t, client.Context())
	queued.AssertPushed(func(job queuetest.Job[webhook.ProcessCall]) bool {
		return job.Job.CallID == stored[0].ID
	})
	if stored[0].ProcessedAt != nil {
		t.Error("processed_at: got a time, want nil until the job runs")
	}

	client.Attempt(webhook.ProcessCall{CallID: stored[0].ID}).AssertSucceeded()
	if calls(t, client.Context())[0].ProcessedAt == nil {
		t.Error("processed_at: got nil after the job ran")
	}
}

func TestACallWithoutASignatureIsRefusedWith401(t *testing.T) {
	client := newApp(t)
	dispatched := eventtest.New(client, eventtest.Only(webhook.InvalidSignature{}))

	client.PostBody("/webhooks/default", "application/json", body).AssertUnauthorized()

	client.AssertDatabaseCount("webhook_calls", 0)
	dispatched.AssertDispatched(func(e webhook.InvalidSignature) bool {
		return e.Endpoint == "default" && e.Status == 401 && errors.Is(e.Err, webhook.ErrMissingSignature)
	})
}

func TestACallWithAWrongSignatureIsRefusedWith403(t *testing.T) {
	client := newApp(t)
	dispatched := eventtest.New(client, eventtest.Only(webhook.InvalidSignature{}))

	client.WithHeader("Signature", webhook.Sign(body, "another secret")).
		PostBody("/webhooks/default", "application/json", body).
		AssertForbidden()

	client.AssertDatabaseCount("webhook_calls", 0)
	dispatched.AssertDispatched(func(e webhook.InvalidSignature) bool {
		return e.Status == 403 && errors.Is(e.Err, webhook.ErrInvalidSignature)
	})
}

func TestASignatureOfAnotherBodyIsRefused(t *testing.T) {
	client := newApp(t)

	client.WithHeader("Signature", webhook.Sign(body, secret)).
		PostBody("/webhooks/default", "application/json", []byte(`{"type":"invoice.paid","id":43}`)).
		AssertForbidden()
}

func TestStripeSignatures(t *testing.T) {
	client := newApp(t).Freeze()

	client.WithHeader("Stripe-Signature", webhook.StripeHeader(body, secret, client.Now().Add(-time.Minute))).
		PostBody("/webhooks/stripe", "application/json", body).
		AssertOK()
	client.AssertDatabaseCount("webhook_calls", 1)

	dispatched := eventtest.New(client, eventtest.Only(webhook.InvalidSignature{}))
	client.WithHeader("Stripe-Signature", webhook.StripeHeader(body, secret, client.Now().Add(-10*time.Minute))).
		PostBody("/webhooks/stripe", "application/json", body).
		AssertForbidden()
	dispatched.AssertDispatched(func(e webhook.InvalidSignature) bool {
		return errors.Is(e.Err, webhook.ErrSignatureExpired)
	})

	client.WithHeader("Stripe-Signature", "t=123,v1=nonsense").
		PostBody("/webhooks/stripe", "application/json", body).
		AssertForbidden()
	client.AssertDatabaseCount("webhook_calls", 1)
}

func TestStripeAcceptsAnyOfSeveralSignatures(t *testing.T) {
	client := newApp(t).Freeze()

	valid := webhook.StripeHeader(body, secret, client.Now())
	timestamp, signature, _ := strings.Cut(valid, ",")
	header := timestamp + ",v1=" + strings.Repeat("0", 64) + "," + signature

	client.WithHeader("Stripe-Signature", header).
		PostBody("/webhooks/stripe", "application/json", body).
		AssertOK()
}

func TestGitHubSignaturesAndTheShouldProcessFilter(t *testing.T) {
	client := newApp(t)
	signature := "sha256=" + webhook.Sign(body, secret)

	client.WithHeader("X-Hub-Signature-256", signature).
		WithHeader("X-GitHub-Event", "ping").
		PostBody("/webhooks/github", "application/json", body).
		AssertOK()
	client.AssertDatabaseCount("webhook_calls", 0)

	client.WithHeader("X-Hub-Signature-256", signature).
		WithHeader("X-GitHub-Event", "push").
		PostBody("/webhooks/github", "application/json", body).
		AssertOK()
	stored := calls(t, client.Context())
	if len(stored) != 1 {
		t.Fatalf("got %d calls, want 1", len(stored))
	}
	equal(t, "stored event header", stored[0].Header().Get("X-GitHub-Event"), "push")
	equal(t, "stored signature header", stored[0].Header().Get("X-Hub-Signature-256"), "")

	client.WithHeader("X-Hub-Signature-256", webhook.Sign(body, secret)).
		WithHeader("X-GitHub-Event", "push").
		PostBody("/webhooks/github", "application/json", body).
		AssertForbidden()
}

func TestAFailingHandlerStoresTheException(t *testing.T) {
	client := newApp(t)
	dispatched := eventtest.New(client, eventtest.Only(webhook.CallFailed{}))

	client.WithHeader("Signature", webhook.Sign(body, secret)).
		PostBody("/webhooks/failing", "application/json", body).
		AssertOK()

	call := calls(t, client.Context())[0]
	if call.Exception == nil || *call.Exception != errHandler.Error() {
		t.Errorf("exception: got %v, want %q", call.Exception, errHandler.Error())
	}
	if call.ProcessedAt != nil {
		t.Error("processed_at: got a time, want nil for a failed call")
	}
	dispatched.AssertDispatched(func(e webhook.CallFailed) bool {
		return e.Call.ID == call.ID && errors.Is(e.Err, errHandler)
	})

	client.Attempt(webhook.ProcessCall{CallID: call.ID}).AssertFailedWith(errHandler)
}

func TestANonJSONBodyIsStoredRaw(t *testing.T) {
	client := newApp(t)
	form := []byte("event=paid&id=42")

	client.WithHeader("Signature", webhook.Sign(form, secret)).
		PostBody("/webhooks/default", "application/x-www-form-urlencoded", form).
		AssertOK()

	call := calls(t, client.Context())[0]
	equal(t, "raw payload", string(call.Body()), string(form))
	if call.Payload != nil {
		t.Errorf("payload: got %v, want nil for a body that isn't JSON", call.Payload.V)
	}
}

func TestTheSecretIsReadFromTheEnvironment(t *testing.T) {
	client := newAppWith(t, func(cfg *webhook.Config) {
		cfg.Endpoints = []webhook.Endpoint{{
			Name:   "acme-hooks",
			Path:   "/webhooks/acme",
			Handle: func(ctx context.Context, call webhook.Call) error { return nil },
		}}
	}, laraveltest.Env(map[string]string{"WEBHOOK_ACME_HOOKS_SECRET": "from-env"}))

	client.WithHeader("Signature", webhook.Sign(body, "from-env")).
		PostBody("/webhooks/acme", "application/json", body).
		AssertOK()
}

func TestTheSignatureHeaderIsConfigurable(t *testing.T) {
	client := newApp(t, laraveltest.Env(map[string]string{"WEBHOOK_SIGNATURE_HEADER": "X-Signature"}))

	client.WithHeader("X-Signature", webhook.Sign(body, secret)).
		PostBody("/webhooks/default", "application/json", body).
		AssertOK()
}

func TestAnEndpointWithoutASecretStopsTheApplication(t *testing.T) {
	_, err := laravel.New(laravel.Options{
		Config: laraveltest.Config(),
		Env:    config.NewEnv(nil),
		Packages: []laravel.Package{
			webhook.New(func(cfg *webhook.Config) {
				cfg.Endpoints = []webhook.Endpoint{{
					Name:   "stripe",
					Path:   "/webhooks/stripe",
					Handle: func(ctx context.Context, call webhook.Call) error { return nil },
				}}
			}),
		},
	})

	if err == nil || !strings.Contains(err.Error(), "WEBHOOK_STRIPE_SECRET") {
		t.Fatalf("got %v, want an error naming WEBHOOK_STRIPE_SECRET", err)
	}
}

func TestAnEndpointThatProcessesNothingStopsTheApplication(t *testing.T) {
	_, err := laravel.New(laravel.Options{
		Config: laraveltest.Config(),
		Env:    config.NewEnv(nil),
		Packages: []laravel.Package{
			webhook.New(func(cfg *webhook.Config) {
				cfg.Endpoints = []webhook.Endpoint{{Name: "stripe", Path: "webhooks/stripe", Secret: secret}}
			}),
		},
	})

	if err == nil || !strings.Contains(err.Error(), "Handle function or a Job") || !strings.Contains(err.Error(), "starts with /") {
		t.Fatalf("got %v, want errors about the handler and the path", err)
	}
}
