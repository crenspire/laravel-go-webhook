package webhook

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"go.laravel.com/web"
)

// Endpoint describes webhooks the application receives from one provider,
// such as Stripe or GitHub, at a path of its own.
//
// Calls whose signature is valid are stored in the webhook_calls table and
// processed on the queue: by Handle, in the package's [ProcessCall] job, or
// by the job that Job returns.
type Endpoint struct {
	// Name names the endpoint, such as "stripe". It is stored in the name
	// column of each call, and names the endpoint's route
	// ("webhook.stripe").
	Name string
	// Path is where the provider posts its calls, such as
	// "/webhooks/stripe". The route has no session and no CSRF check.
	Path string
	// Secret is the signing secret the provider shares with you. Unless
	// set, it is read from WEBHOOK_<NAME>_SECRET (see [SecretVariable]).
	Secret string
	// SignatureHeader is the header that carries the signature. Unless set,
	// it is the validator's own header (Stripe-Signature for [Stripe],
	// X-Hub-Signature-256 for [GitHub]), or Config.SignatureHeader.
	SignatureHeader string
	// Validator checks each call's signature. Unless set, it is [HMAC]: the
	// hex HMAC-SHA256 of the raw body.
	Validator SignatureValidator
	// ShouldProcess decides whether a call with a valid signature is
	// stored and processed, such as to ignore event types the application
	// doesn't handle. A call it refuses still gets a successful response.
	// Unless set, every call is processed.
	ShouldProcess func(r *web.Request, payload []byte) bool
	// StoreHeaders are the request headers stored with each call. Unless
	// set (nil), every header is stored; an empty, non-nil slice stores
	// none.
	StoreHeaders []string
	// Handle processes a stored call in the package's [ProcessCall] job. A
	// returned error is stored in the call's exception column and fails the
	// job. Set Handle or Job.
	Handle func(ctx context.Context, call Call) error
	// Job returns a job of the application's own that processes a stored
	// call, which the package dispatches in place of [ProcessCall]. List a
	// value of its type in the application's jobs. Use [MarkProcessed] and
	// [MarkFailed] to record the outcome. Set Handle or Job.
	Job func(call Call) any
	// Respond returns the response to a call with a valid signature. call
	// is nil when ShouldProcess refused the call. Unless set, the response
	// is a 200 with {"message":"ok"}.
	Respond func(r *web.Request, call *Call) *web.Response
}

// check returns a descriptive error for each setting of the endpoint that
// can't work.
func (ep Endpoint) check() []error {
	var errs []error
	name := ep.Name
	if name == "" {
		errs = append(errs, errors.New("webhook: an endpoint has no name: give each endpoint a Name, such as stripe"))
		name = ep.Path
	}
	if !strings.HasPrefix(ep.Path, "/") {
		errs = append(errs, fmt.Errorf("webhook: the endpoint %s has the path %q: give it a Path that starts with /, such as /webhooks/%s", name, ep.Path, ep.Name))
	}
	if ep.Handle == nil && ep.Job == nil {
		errs = append(errs, fmt.Errorf("webhook: the endpoint %s doesn't process its calls: give it a Handle function or a Job", name))
	}
	if ep.Handle != nil && ep.Job != nil {
		errs = append(errs, fmt.Errorf("webhook: the endpoint %s has both Handle and Job: give it one of them", name))
	}
	if needs, ok := ep.Validator.(interface{ needsSecret() bool }); ok && needs.needsSecret() && ep.Secret == "" {
		errs = append(errs, fmt.Errorf("webhook: the endpoint %s has no signing secret: set %s, or give it a Secret", name, SecretVariable(ep.Name)))
	}

	return errs
}

// headers returns the headers of r that the endpoint stores.
func (ep Endpoint) headers(r *web.Request) map[string][]string {
	if ep.StoreHeaders == nil {
		return r.Header.Clone()
	}
	stored := map[string][]string{}
	for _, name := range ep.StoreHeaders {
		if values := r.Header.Values(name); len(values) > 0 {
			stored[http.CanonicalHeaderKey(name)] = append([]string(nil), values...)
		}
	}

	return stored
}
