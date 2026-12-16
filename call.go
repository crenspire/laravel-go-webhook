package webhook

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"go.laravel.com/date"
	"go.laravel.com/db"
	"go.laravel.com/model"
)

// Call is a webhook call the application received, stored in the
// webhook_calls table. Query calls with model.Query:
//
//	failed, err := model.Query[webhook.Call]().
//		WhereEq("name", "stripe").
//		WhereNotNull("exception").
//		Get(ctx)
type Call struct {
	ID int64 `json:"id"`
	// Name is the name of the [Endpoint] that received the call.
	Name string `json:"name"`
	// URL is the full URL the call was posted to.
	URL string `json:"url" db:"url"`
	// Headers are the request headers the endpoint stores, or nil.
	Headers *db.JSON[map[string][]string] `json:"headers"`
	// Payload is the decoded JSON body, or nil when the body isn't JSON.
	Payload *db.JSON[any] `json:"payload"`
	// RawPayload is the body exactly as it was received.
	RawPayload *string `json:"raw_payload"`
	// Exception is the error the call's processing failed with, or nil.
	Exception *string `json:"exception"`
	// ProcessedAt is when the call was processed, or nil while it waits or
	// after it failed.
	ProcessedAt *time.Time `json:"processed_at"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

// TableName returns webhook_calls.
func (Call) TableName() string { return "webhook_calls" }

// Header returns the stored headers as an [http.Header], which is empty when
// none were stored.
func (c Call) Header() http.Header {
	if c.Headers == nil {
		return http.Header{}
	}

	return http.Header(c.Headers.V)
}

// Body returns the body exactly as it was received.
func (c Call) Body() []byte {
	if c.RawPayload == nil {
		return nil
	}

	return []byte(*c.RawPayload)
}

// PayloadAs decodes the call's body as JSON into a T:
//
//	event, err := webhook.PayloadAs[stripe.Event](call)
func PayloadAs[T any](call Call) (T, error) {
	var v T
	err := json.Unmarshal(call.Body(), &v)

	return v, err
}

// MarkProcessed records that call was processed, clearing any exception an
// earlier attempt stored.
func MarkProcessed(ctx context.Context, call *Call) error {
	return model.Update(ctx, call, db.Values{"processed_at": date.Now(ctx).UTC(), "exception": nil})
}

// MarkFailed records that processing call failed with err.
func MarkFailed(ctx context.Context, call *Call, err error) error {
	return model.Update(ctx, call, db.Values{"exception": err.Error(), "processed_at": nil})
}
