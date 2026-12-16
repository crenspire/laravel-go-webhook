package webhook

import (
	"context"
	"flag"

	laravel "go.laravel.com"
	"go.laravel.com/console"
	"go.laravel.com/date"
	"go.laravel.com/model"
)

// PruneCommand deletes old received calls. It is webhook:prune:
//
//	laravel webhook:prune
//	laravel webhook:prune --days=7 stripe
type PruneCommand struct {
	webhook *Webhook
	days    int
}

// Name returns webhook:prune.
func (*PruneCommand) Name() string { return "webhook:prune" }

// Description returns the command's summary.
func (*PruneCommand) Description() string {
	return "Delete received webhook calls older than the retention period"
}

// Flags declares --days.
func (c *PruneCommand) Flags(flags *flag.FlagSet) {
	flags.IntVar(&c.days, "days", c.webhook.cfg.PruneDays, "Delete calls older than this many `days` (WEBHOOK_PRUNE_DAYS)")
}

// Arguments describes the optional endpoint names.
func (*PruneCommand) Arguments() []laravel.Argument {
	return []laravel.Argument{
		{Name: "ENDPOINT", Description: "Only prune the calls of these endpoints (all unless given)", Many: true},
	}
}

// Run deletes the calls.
func (c *PruneCommand) Run(ctx context.Context, cmd *console.Console) error {
	if c.days < 1 {
		return console.Usagef("`--days` must be 1 or more, not %d", c.days)
	}
	deleted, err := Prune(ctx, c.days, cmd.Args...)
	if err != nil {
		return err
	}
	cmd.Successf("Deleted %d webhook calls older than %d days.", deleted, c.days)

	return nil
}

// Prune deletes the calls received more than days days ago by the named
// endpoints or, when none are named, by every endpoint, and returns how many
// it deleted.
func Prune(ctx context.Context, days int, endpoints ...string) (int64, error) {
	cutoff := date.Now(ctx).UTC().AddDate(0, 0, -days)
	q := model.Query[Call]().Where("created_at", "<", cutoff)
	if len(endpoints) > 0 {
		q = q.WhereIn("name", endpoints)
	}

	return q.Delete(ctx)
}
