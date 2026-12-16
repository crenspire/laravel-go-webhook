package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/date"
	"go.laravel.com/web"
)

// Errors that signature validators return. The package answers a call
// without a signature with a 401, and a call with a wrong or expired
// signature with a 403.
var (
	// ErrMissingSignature is a call without the signature header.
	ErrMissingSignature = errors.New("webhook: the call has no signature")
	// ErrInvalidSignature is a call whose signature doesn't match its body.
	ErrInvalidSignature = errors.New("webhook: the call's signature doesn't match its body")
	// ErrSignatureExpired is a call whose signed timestamp is further from
	// now than the validator's tolerance.
	ErrSignatureExpired = errors.New("webhook: the call's signature is too old")
)

// SignatureValidator checks the signature of a call to an [Endpoint]. Validate
// receives the request, its raw body, and the endpoint (with its Secret and
// SignatureHeader filled in), and returns nil for a valid signature, or an
// error that wraps [ErrMissingSignature], [ErrInvalidSignature], or
// [ErrSignatureExpired].
//
// A validator may also have a DefaultHeader() string method, naming the
// header it reads when the endpoint sets no SignatureHeader.
type SignatureValidator interface {
	Validate(r *web.Request, payload []byte, endpoint Endpoint) error
}

// ValidatorFunc adapts a function to a [SignatureValidator]:
//
//	Validator: webhook.ValidatorFunc(func(r *web.Request, payload []byte, ep webhook.Endpoint) error {
//		if r.Header.Get("X-Token") != ep.Secret {
//			return webhook.ErrInvalidSignature
//		}
//		return nil
//	}),
type ValidatorFunc func(r *web.Request, payload []byte, endpoint Endpoint) error

// Validate calls f.
func (f ValidatorFunc) Validate(r *web.Request, payload []byte, endpoint Endpoint) error {
	return f(r, payload, endpoint)
}

// Sign returns the hex-encoded HMAC-SHA256 of payload with secret, the
// signature that sent webhooks carry and that [HMAC] expects.
func Sign(payload []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)

	return hex.EncodeToString(mac.Sum(nil))
}

// equalHex compares a hex signature a caller sent with the expected one in
// constant time, ignoring case and surrounding space.
func equalHex(sent, want string) bool {
	return hmac.Equal([]byte(strings.ToLower(strings.TrimSpace(sent))), []byte(want))
}

// HMAC returns the default validator: the signature header holds the
// hex-encoded HMAC-SHA256 of the raw body, keyed with the endpoint's secret.
// It reads Config.SignatureHeader unless the endpoint sets its own.
func HMAC() SignatureValidator {
	return hmacValidator{}
}

type hmacValidator struct{}

func (hmacValidator) needsSecret() bool { return true }

func (hmacValidator) Validate(r *web.Request, payload []byte, ep Endpoint) error {
	sent := r.Header.Get(ep.SignatureHeader)
	if sent == "" {
		return ErrMissingSignature
	}
	if !equalHex(sent, Sign(payload, ep.Secret)) {
		return ErrInvalidSignature
	}

	return nil
}

// GitHub returns the validator for GitHub's webhooks: the X-Hub-Signature-256
// header holds "sha256=" and the hex HMAC-SHA256 of the raw body.
func GitHub() SignatureValidator {
	return githubValidator{}
}

type githubValidator struct{}

func (githubValidator) needsSecret() bool { return true }

// DefaultHeader returns X-Hub-Signature-256.
func (githubValidator) DefaultHeader() string { return "X-Hub-Signature-256" }

func (githubValidator) Validate(r *web.Request, payload []byte, ep Endpoint) error {
	sent := r.Header.Get(ep.SignatureHeader)
	if sent == "" {
		return ErrMissingSignature
	}
	hexSig, ok := strings.CutPrefix(strings.TrimSpace(sent), "sha256=")
	if !ok || !equalHex(hexSig, Sign(payload, ep.Secret)) {
		return ErrInvalidSignature
	}

	return nil
}

// Stripe returns the validator for Stripe-style signatures: the
// Stripe-Signature header holds "t=<unix time>,v1=<signature>", where the
// signature is the hex HMAC-SHA256 of "<unix time>.<raw body>". The header
// may hold several v1 signatures (while a secret is rolled), and any one may
// match. A timestamp more than tolerance away from now fails with
// [ErrSignatureExpired]; a tolerance of 0 accepts any timestamp. Stripe
// recommends 5 minutes.
func Stripe(tolerance time.Duration) SignatureValidator {
	return stripeValidator{tolerance: tolerance}
}

type stripeValidator struct {
	tolerance time.Duration
}

func (stripeValidator) needsSecret() bool { return true }

// DefaultHeader returns Stripe-Signature.
func (stripeValidator) DefaultHeader() string { return "Stripe-Signature" }

func (v stripeValidator) Validate(r *web.Request, payload []byte, ep Endpoint) error {
	sent := r.Header.Get(ep.SignatureHeader)
	if sent == "" {
		return ErrMissingSignature
	}
	var timestamp string
	var signatures []string
	for part := range strings.SplitSeq(sent, ",") {
		key, value, _ := strings.Cut(strings.TrimSpace(part), "=")
		switch key {
		case "t":
			timestamp = value
		case "v1":
			signatures = append(signatures, value)
		}
	}
	unix, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || len(signatures) == 0 {
		return ErrInvalidSignature
	}

	want := Sign(append([]byte(timestamp+"."), payload...), ep.Secret)
	matched := false
	for _, signature := range signatures {
		// Compare every signature, so the time taken doesn't tell which
		// one matched.
		if equalHex(signature, want) {
			matched = true
		}
	}
	if !matched {
		return ErrInvalidSignature
	}
	if v.tolerance > 0 {
		age := date.Now(r).Sub(time.Unix(unix, 0))
		if age > v.tolerance || age < -v.tolerance {
			return ErrSignatureExpired
		}
	}

	return nil
}

// StripeHeader returns a Stripe-Signature header value for payload signed
// with secret at t, as [Stripe] expects. Use it in tests, or to sign
// Stripe-style webhooks of your own.
func StripeHeader(payload []byte, secret string, t time.Time) string {
	timestamp := strconv.FormatInt(t.Unix(), 10)

	return "t=" + timestamp + ",v1=" + Sign(append([]byte(timestamp+"."), payload...), secret)
}

// signatureStatus returns the status that answers a call that failed
// validation with err.
func signatureStatus(err error) int {
	if errors.Is(err, ErrMissingSignature) {
		return http.StatusUnauthorized
	}

	return http.StatusForbidden
}
