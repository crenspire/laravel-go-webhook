// Package migrations creates the webhook_calls table, where the webhook
// package stores the webhook calls it receives.
package migrations

import (
	"context"

	"go.laravel.com/db"
	"go.laravel.com/schema"
)

// All are the package's migrations, which webhook registers.
var All = []db.Migration{
	{Name: "2026_12_15_000001_create_webhook_calls_table", Run: createWebhookCallsTable},
}

func createWebhookCallsTable(ctx context.Context) error {
	return schema.Create(ctx, "webhook_calls", func(table *schema.Blueprint) {
		table.ID()
		table.String("name").Index()
		table.Text("url")
		table.JSON("headers").Nullable()
		table.JSON("payload").Nullable()
		table.LongText("raw_payload").Nullable()
		table.Text("exception").Nullable()
		table.Timestamp("processed_at").Nullable()
		table.Timestamps()

		table.Index("created_at")
	})
}
