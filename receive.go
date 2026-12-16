package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/event"
	"go.laravel.com/model"
	"go.laravel.com/queue"
	"go.laravel.com/routing"
	"go.laravel.com/web"
)

// InvalidSignature is dispatched when an [Endpoint] refuses a call because
// its signature is missing, wrong, or expired.
type InvalidSignature struct {
	// Endpoint is the name of the endpoint that refused the call.
	Endpoint string
	// URL is the full URL the call was posted to.
	URL string
	// IP is the address the call came from.
	IP string
	// Status is the status the call was answered with: 401 or 403.
	Status int
	// Err says why: it wraps [ErrMissingSignature], [ErrInvalidSignature],
	// or [ErrSignatureExpired].
	Err error
}

// CallFailed is dispatched when an endpoint's Handle function fails to
// process a stored call.
type CallFailed struct {
	// Call is the call, with its exception stored.
	Call Call
	// Err is the error Handle returned.
	Err error
}

// routes adds a bare route for each endpoint.
func (w *Webhook) routes(route *routing.Router, _ *config.Config) {
	for _, ep := range w.cfg.Endpoints {
		route.Post(ep.Path, w.receive(ep.Name)).Name("webhook." + ep.Name)
	}
}

// receive returns the handler of the endpoint named name.
func (w *Webhook) receive(name string) web.Handler {
	return func(r *web.Request) *web.Response {
		ep, ok := w.endpoints[name]
		if !ok {
			return web.Abort(http.StatusNotFound)
		}

		payload, err := io.ReadAll(r.Body)
		if err != nil {
			return web.Fail(err)
		}

		if err := ep.Validator.Validate(r, payload, ep); err != nil {
			status := signatureStatus(err)
			refused := InvalidSignature{Endpoint: ep.Name, URL: r.FullURL(), IP: r.IP(), Status: status, Err: err}
			if err := event.Dispatch(r, refused); err != nil {
				laravel.Report(r, err)
			}

			return web.Abortf(status, "The webhook's signature is invalid.")
		}

		if ep.ShouldProcess != nil && !ep.ShouldProcess(r, payload) {
			return respond(r, ep, nil)
		}

		call, err := store(r, ep, payload)
		if err != nil {
			return web.Fail(err)
		}

		if err := dispatchProcessing(r, w.cfg.Queue, ep, call); err != nil {
			// On a queue that runs jobs at once (sync), the error is the
			// processing's, which the call already records: answering
			// with an error would only make the provider send it again.
			if queue.From(r).Delays("") {
				return web.Fail(err)
			}
			laravel.Report(r, err)
		}

		return respond(r, ep, &call)
	}
}

// respond returns the endpoint's response to a call with a valid signature.
func respond(r *web.Request, ep Endpoint, call *Call) *web.Response {
	if ep.Respond != nil {
		return ep.Respond(r, call)
	}

	return web.JSON(map[string]string{"message": "ok"})
}

// store saves a call with a valid signature to webhook_calls.
func store(r *web.Request, ep Endpoint, payload []byte) (Call, error) {
	raw := string(payload)
	headers := db.NewJSON(ep.headers(r))
	call := Call{
		Name:       ep.Name,
		URL:        r.FullURL(),
		Headers:    &headers,
		RawPayload: &raw,
	}
	var decoded any
	if json.Unmarshal(payload, &decoded) == nil {
		body := db.NewJSON(decoded)
		call.Payload = &body
	}

	return call, model.Create(r, &call)
}

// dispatchProcessing queues the processing of call.
func dispatchProcessing(ctx context.Context, queueName string, ep Endpoint, call Call) error {
	var job any = ProcessCall{CallID: call.ID}
	if ep.Job != nil {
		job = ep.Job(call)
	}
	if queueName != "" {
		_, err := queue.OnQueue(queueName).Dispatch(ctx, job)
		return err
	}
	_, err := queue.Dispatch(ctx, job)

	return err
}

// Process processes a stored call again on the queue, such as one whose
// processing failed.
func Process(ctx context.Context, call Call) error {
	w := From(ctx)
	ep, ok := w.Endpoint(call.Name)
	if !ok {
		return fmt.Errorf("webhook: no endpoint is named %s, which received the call %d", call.Name, call.ID)
	}

	return dispatchProcessing(ctx, w.cfg.Queue, ep, call)
}

// ProcessCall is the job that processes a stored call with its endpoint's
// Handle function. It stores the outcome in the call: processed_at when
// Handle succeeds, or the error in exception when it fails.
type ProcessCall struct {
	// CallID is the ID of the call in webhook_calls.
	CallID int64
}

// JobName returns webhook.process-call.
func (ProcessCall) JobName() string { return "webhook.process-call" }

// Handle processes the call.
func (j ProcessCall) Handle(ctx context.Context) error {
	call, err := model.Find[Call](ctx, j.CallID)
	var missing *db.NotFoundError
	if errors.As(err, &missing) {
		// The call was pruned or deleted before it could run.
		return queue.Delete()
	}
	if err != nil {
		return err
	}

	ep, ok := From(ctx).Endpoint(call.Name)
	if !ok || ep.Handle == nil {
		return queue.Fail(fmt.Errorf("webhook: no endpoint named %s handles calls, so the call %d can't be processed", call.Name, call.ID))
	}

	if err := ep.Handle(ctx, call); err != nil {
		if markErr := MarkFailed(ctx, &call, err); markErr != nil {
			laravel.Report(ctx, markErr)
		}
		if dispatchErr := event.Dispatch(ctx, CallFailed{Call: call, Err: err}); dispatchErr != nil {
			laravel.Report(ctx, dispatchErr)
		}

		return err
	}

	return MarkProcessed(ctx, &call)
}
