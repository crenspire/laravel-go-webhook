package webhook

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/event"
	"go.laravel.com/httpclient"
	"go.laravel.com/queue"
)

// WebhookSent is dispatched when a sent webhook gets a 2xx response.
type WebhookSent struct {
	// Webhook is the webhook as it was sent.
	Webhook CallWebhook
	// Attempt is the attempt that succeeded, counting from 1.
	Attempt int
	// Response is the response the webhook got.
	Response *httpclient.Response
}

// WebhookAttemptFailed is dispatched when an attempt of a queued webhook
// fails, before the queue decides whether to retry it.
type WebhookAttemptFailed struct {
	// Webhook is the webhook as it was sent.
	Webhook CallWebhook
	// Attempt is the attempt that failed, counting from 1.
	Attempt int
	// Response is the response the attempt got, or nil when it got none
	// (such as when the host couldn't be reached or the request timed out).
	Response *httpclient.Response
	// Err is why the attempt failed.
	Err error
}

// WebhookFailed is dispatched once a webhook has failed for good: its last
// attempt failed, or it failed in a way that can't be retried.
type WebhookFailed struct {
	// Webhook is the webhook as it was sent.
	Webhook CallWebhook
	// Attempt is the last attempt, counting from 1.
	Attempt int
	// Response is the last attempt's response, or nil when it got none.
	Response *httpclient.Response
	// Err is why the webhook failed.
	Err error
}

// PendingWebhook is a webhook being built with [Send]. Each method sets one
// of its options and returns it for chaining. Options left unset take the
// package's [Config].
type PendingWebhook struct {
	url             string
	method          string
	payload         any
	secret          string
	unsigned        bool
	headers         map[string]string
	meta            map[string]any
	tries           int
	backoff         []time.Duration
	backoffSet      bool
	timeout         time.Duration
	verifySSL       *bool
	userAgent       string
	signatureHeader string
	queue           string
	connection      string
	delay           time.Duration
}

// Send starts a webhook to url, which [PendingWebhook.Dispatch] queues or
// [PendingWebhook.DispatchSync] sends at once:
//
//	_, err := webhook.Send("https://example.com/hooks").
//		Payload(map[string]any{"event": "invoice.paid", "id": invoice.ID}).
//		Secret(endpoint.Secret).
//		Meta(map[string]any{"endpoint_id": endpoint.ID}).
//		Dispatch(r)
func Send(url string) *PendingWebhook {
	return &PendingWebhook{url: url, method: http.MethodPost}
}

// Method sets the HTTP method, which is POST unless set.
func (p *PendingWebhook) Method(method string) *PendingWebhook {
	p.method = method
	return p
}

// Payload sets the value sent as the JSON body.
func (p *PendingWebhook) Payload(v any) *PendingWebhook {
	p.payload = v
	return p
}

// Secret sets the secret that signs the body.
func (p *PendingWebhook) Secret(secret string) *PendingWebhook {
	p.secret = secret
	return p
}

// DoNotSign sends the webhook without a signature header. Without it, a
// webhook without a secret fails to dispatch.
func (p *PendingWebhook) DoNotSign() *PendingWebhook {
	p.unsigned = true
	return p
}

// Headers adds headers to the request, replacing earlier ones with the same
// names.
func (p *PendingWebhook) Headers(headers map[string]string) *PendingWebhook {
	if p.headers == nil {
		p.headers = map[string]string{}
	}
	for name, value := range headers {
		p.headers[name] = value
	}
	return p
}

// Header adds one header to the request.
func (p *PendingWebhook) Header(name, value string) *PendingWebhook {
	return p.Headers(map[string]string{name: value})
}

// Meta attaches data that isn't sent but that the [WebhookSent],
// [WebhookAttemptFailed], and [WebhookFailed] events carry, such as the ID of
// the subscription the webhook belongs to. It must encode as JSON, since the
// queue stores it.
func (p *PendingWebhook) Meta(meta map[string]any) *PendingWebhook {
	p.meta = meta
	return p
}

// Tries sets how many times the webhook is attempted before it fails for
// good, which is Config.Tries unless set.
func (p *PendingWebhook) Tries(tries int) *PendingWebhook {
	p.tries = tries
	return p
}

// Backoff sets the waits before each retry; the last one repeats. Unless
// set, they are Config.Backoff, or the waits [Exponential] returns for the
// webhook's tries when Tries changes them.
func (p *PendingWebhook) Backoff(waits ...time.Duration) *PendingWebhook {
	p.backoff, p.backoffSet = waits, true
	return p
}

// Timeout sets how long each attempt waits for a response, which is
// Config.Timeout unless set.
func (p *PendingWebhook) Timeout(timeout time.Duration) *PendingWebhook {
	p.timeout = timeout
	return p
}

// VerifySSL sets whether the host's TLS certificate is checked, which is
// Config.VerifySSL unless set.
func (p *PendingWebhook) VerifySSL(verify bool) *PendingWebhook {
	p.verifySSL = &verify
	return p
}

// UserAgent sets the User-Agent header, which is Config.UserAgent unless set.
func (p *PendingWebhook) UserAgent(userAgent string) *PendingWebhook {
	p.userAgent = userAgent
	return p
}

// SignatureHeader sets the header that carries the signature, which is
// Config.SignatureHeader unless set.
func (p *PendingWebhook) SignatureHeader(name string) *PendingWebhook {
	p.signatureHeader = name
	return p
}

// OnQueue sets the queue the webhook waits on, which is Config.Queue unless
// set.
func (p *PendingWebhook) OnQueue(name string) *PendingWebhook {
	p.queue = name
	return p
}

// OnConnection sets the queue connection, which is the default connection
// unless set.
func (p *PendingWebhook) OnConnection(name string) *PendingWebhook {
	p.connection = name
	return p
}

// Delay waits d before the first attempt.
func (p *PendingWebhook) Delay(d time.Duration) *PendingWebhook {
	p.delay = d
	return p
}

// Dispatch queues the webhook as a [CallWebhook] job and returns its ID.
func (p *PendingWebhook) Dispatch(ctx context.Context) (queue.JobID, error) {
	job, err := p.Job(ctx)
	if err != nil {
		return "", err
	}
	pending := queue.OnQueue(job.Queue)
	if p.connection != "" {
		pending = pending.OnConnection(p.connection)
	}
	if p.delay > 0 {
		pending = pending.Delay(p.delay)
	}

	return pending.Dispatch(ctx, job)
}

// DispatchSync sends the webhook now, in this process, retrying failed
// attempts after the webhook's backoff, and returns the last attempt's error.
// It dispatches the same events as a queued webhook, except
// [WebhookAttemptFailed]. Each wait holds up the caller, so prefer
// [PendingWebhook.Dispatch] in requests.
func (p *PendingWebhook) DispatchSync(ctx context.Context) error {
	job, err := p.Job(ctx)
	if err != nil {
		return err
	}

	return job.sendNow(ctx)
}

// Job returns the [CallWebhook] job that [PendingWebhook.Dispatch] queues,
// with the package's settings filled in.
func (p *PendingWebhook) Job(ctx context.Context) (CallWebhook, error) {
	cfg := From(ctx).cfg
	if p.url == "" {
		return CallWebhook{}, errors.New("webhook: the webhook has no URL: pass one to webhook.Send")
	}
	if p.secret == "" && !p.unsigned {
		return CallWebhook{}, fmt.Errorf("webhook: the webhook to %s has no secret: call Secret, or DoNotSign to send it unsigned", p.url)
	}
	body, err := json.Marshal(p.payload)
	if err != nil {
		return CallWebhook{}, fmt.Errorf("webhook: the payload of the webhook to %s doesn't encode as JSON: %w", p.url, err)
	}

	tries := cfg.Tries
	if p.tries > 0 {
		tries = p.tries
	}
	backoff := cfg.Backoff
	switch {
	case p.backoffSet:
		backoff = p.backoff
	case p.tries > 0:
		backoff = Exponential(10*time.Second, 10, tries-1)
	}
	timeout := cfg.Timeout
	if p.timeout > 0 {
		timeout = p.timeout
	}
	verify := cfg.VerifySSL
	if p.verifySSL != nil {
		verify = *p.verifySSL
	}
	signatureHeader := cfg.SignatureHeader
	if p.signatureHeader != "" {
		signatureHeader = p.signatureHeader
	}
	userAgent := cfg.UserAgent
	if p.userAgent != "" {
		userAgent = p.userAgent
	}
	queueName := cfg.Queue
	if p.queue != "" {
		queueName = p.queue
	}

	job := CallWebhook{
		URL:             p.url,
		Method:          p.method,
		Body:            string(body),
		Headers:         p.headers,
		Meta:            p.meta,
		Tries:           tries,
		TimeoutMillis:   timeout.Milliseconds(),
		VerifySSL:       verify,
		UserAgent:       userAgent,
		SignatureHeader: signatureHeader,
		Queue:           queueName,
	}
	for _, wait := range backoff {
		job.BackoffMillis = append(job.BackoffMillis, wait.Milliseconds())
	}
	if !p.unsigned {
		job.Signature = cfg.Signer([]byte(job.Body), p.secret)
	}

	return job, nil
}

// CallWebhook is the queued job that sends a webhook built with [Send]. The
// signature is computed when the webhook is dispatched, so the queue stores
// the signature rather than the secret.
type CallWebhook struct {
	// URL is where the webhook is sent.
	URL string
	// Method is the HTTP method, such as POST.
	Method string
	// Body is the JSON body.
	Body string
	// Signature is the body's signature, or empty for an unsigned webhook.
	Signature string `json:",omitempty"`
	// SignatureHeader is the header that carries Signature.
	SignatureHeader string
	// Headers are the extra request headers.
	Headers map[string]string `json:",omitempty"`
	// Meta is the data the events carry, which isn't sent.
	Meta map[string]any `json:",omitempty"`
	// Tries is how many times the webhook is attempted.
	Tries int
	// BackoffMillis are the waits before each retry, in milliseconds.
	BackoffMillis []int64 `json:",omitempty"`
	// TimeoutMillis is how long each attempt waits for a response, in
	// milliseconds.
	TimeoutMillis int64
	// VerifySSL checks the host's TLS certificate.
	VerifySSL bool
	// UserAgent is the User-Agent header, or empty for the application's.
	UserAgent string `json:",omitempty"`
	// Queue is the queue the job waits on, or empty for the connection's
	// default.
	Queue string `json:",omitempty"`
}

// JobName returns webhook.call.
func (CallWebhook) JobName() string { return "webhook.call" }

// JobOptions returns the webhook's tries and backoff. Each attempt may take
// as long as the request's timeout, plus time for the events' listeners.
func (j CallWebhook) JobOptions() queue.Options {
	backoff := make([]time.Duration, len(j.BackoffMillis))
	for i, wait := range j.BackoffMillis {
		backoff[i] = time.Duration(wait) * time.Millisecond
	}

	return queue.Options{
		Queue:   j.Queue,
		Tries:   max(j.Tries, 1),
		Backoff: backoff,
		Timeout: j.timeout() + 30*time.Second,
	}
}

// Handle makes one attempt to send the webhook. A failed attempt returns its
// error, so the queue retries the webhook as its options allow.
func (j CallWebhook) Handle(ctx context.Context) error {
	attempt := queue.AttemptOf(ctx).Number()
	res, err := j.client().Send(ctx, j.method(), j.URL)
	if err != nil {
		j.dispatch(ctx, WebhookAttemptFailed{Webhook: j, Attempt: attempt, Response: responseOf(err), Err: err})
		return err
	}
	j.dispatch(ctx, WebhookSent{Webhook: j, Attempt: attempt, Response: res})

	return nil
}

// Failed dispatches [WebhookFailed] once the webhook has failed for good.
func (j CallWebhook) Failed(ctx context.Context, err error) error {
	j.dispatch(ctx, WebhookFailed{Webhook: j, Attempt: queue.AttemptOf(ctx).Number(), Response: responseOf(err), Err: err})

	return nil
}

// sendNow sends the webhook in this process, retrying as its options allow.
func (j CallWebhook) sendNow(ctx context.Context) error {
	options := j.JobOptions()
	var mu sync.Mutex
	attempts := 0
	client := j.client().BeforeSending(func(*http.Request) error {
		mu.Lock()
		attempts++
		mu.Unlock()
		return nil
	})
	if options.Tries > 1 {
		client = client.Retry(options.Tries, options.Backoff...)
	}

	res, err := client.Send(ctx, j.method(), j.URL)
	mu.Lock()
	attempt := max(attempts, 1)
	mu.Unlock()
	if err != nil {
		j.dispatch(ctx, WebhookFailed{Webhook: j, Attempt: attempt, Response: responseOf(err), Err: err})
		return err
	}
	j.dispatch(ctx, WebhookSent{Webhook: j, Attempt: attempt, Response: res})

	return nil
}

// client returns the HTTP client that sends the webhook.
func (j CallWebhook) client() *httpclient.Client {
	client := httpclient.Timeout(j.timeout()).
		Body([]byte(j.Body), "application/json").
		Header("Accept", "application/json").
		EnsureSuccessful()
	if len(j.Headers) > 0 {
		client = client.Headers(j.Headers)
	}
	if j.Signature != "" {
		client = client.Header(j.SignatureHeader, j.Signature)
	}
	if j.UserAgent != "" {
		client = client.UserAgent(j.UserAgent)
	}
	if !j.VerifySSL {
		client = client.Transport(insecureTransport())
	}

	return client
}

func (j CallWebhook) method() string {
	if j.Method == "" {
		return http.MethodPost
	}

	return j.Method
}

func (j CallWebhook) timeout() time.Duration {
	if j.TimeoutMillis <= 0 {
		return 3 * time.Second
	}

	return time.Duration(j.TimeoutMillis) * time.Millisecond
}

// dispatch dispatches e, reporting a listener's error rather than returning
// it, so a failing listener never sends a webhook again.
func (j CallWebhook) dispatch(ctx context.Context, e any) {
	if err := event.Dispatch(ctx, e); err != nil {
		laravel.Report(ctx, err)
	}
}

// responseOf returns the response a failed request got, or nil.
func responseOf(err error) *httpclient.Response {
	var status *httpclient.StatusError
	if errors.As(err, &status) {
		return status.Response
	}

	return nil
}

// insecureTransport is the transport of webhooks sent without checking the
// host's certificate.
var insecureTransport = sync.OnceValue(func() http.RoundTripper {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // The application turned VerifySSL off.

	return transport
})
