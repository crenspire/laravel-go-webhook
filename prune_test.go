package webhook_test

import (
	"context"
	"testing"
	"time"

	"go.laravel.com/model"

	"github.com/crenspire/laravel-go-webhook"
)

func storeCall(t testing.TB, ctx context.Context, name string, at time.Time) {
	t.Helper()

	raw := "{}"
	call := webhook.Call{Name: name, URL: "https://app.test/webhooks/" + name, RawPayload: &raw, CreatedAt: at, UpdatedAt: at}
	must(t, model.Create(ctx, &call))
}

func TestPruneDeletesOldCalls(t *testing.T) {
	client := newApp(t).Freeze()
	ctx := client.Context()
	now := client.Now()

	storeCall(t, ctx, "stripe", now.AddDate(0, 0, -40))
	storeCall(t, ctx, "github", now.AddDate(0, 0, -40))
	storeCall(t, ctx, "stripe", now.AddDate(0, 0, -10))

	client.Command("webhook:prune").AssertSuccessful().AssertErrorOutputContains("Deleted 2 webhook calls")
	client.AssertDatabaseCount("webhook_calls", 1)

	client.Command("webhook:prune --days=5").AssertSuccessful()
	client.AssertDatabaseCount("webhook_calls", 0)
}

func TestPruneOnlyTheNamedEndpoints(t *testing.T) {
	client := newApp(t).Freeze()
	ctx := client.Context()
	old := client.Now().AddDate(0, 0, -40)

	storeCall(t, ctx, "stripe", old)
	storeCall(t, ctx, "github", old)

	deleted, err := webhook.Prune(ctx, 30, "stripe")
	must(t, err)
	equal(t, "deleted", deleted, 1)
	equal(t, "left", calls(t, ctx)[0].Name, "github")
}

func TestPruneRefusesZeroDays(t *testing.T) {
	client := newApp(t)

	client.Command("webhook:prune --days=0").AssertFailed()
}
