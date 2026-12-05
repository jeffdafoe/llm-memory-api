package server

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/mail"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/providers"
)

// rankAlert tells the admins that an OpenRouter head host was moved down for
// failing (LLM-1229): a row on the dashboard's error log, and, unless
// provider_rank_alert_mail is false, mail to every superadmin from system.
// It runs on its own goroutine (providers starts it), so no call waits for it.
func rankAlert(conn db.DB, store *config.Store, log *logger.Logger, mailer *mail.Service) func(providers.RankAlert) {
	return func(a providers.RankAlert) {
		summary := fmt.Sprintf("OpenRouter host %s was moved down for %s: %s. Calls now use the order %s.",
			a.Host, a.Model, a.Reason, strings.Join(a.Order, ", "))
		log.LogError("provider", "rank-demote", logger.ErrorOpts{Message: summary})
		if v, ok := store.Lookup("provider_rank_alert_mail"); ok {
			if on, err := strconv.ParseBool(strings.TrimSpace(v)); err == nil && !on {
				return
			}
		}
		body := summary + "\n\n" +
			"The ranker moves it back once OpenRouter lists it as up again and its wait is over " +
			"(provider_rank_recovery_minutes, doubled for each new failure within a day). " +
			"The live order is on the admin Agents page.\n\n" +
			"At " + a.At.UTC().Format("2006-01-02 15:04 UTC") + ". " +
			"To stop these mails, set provider_rank_alert_mail to false on the Config page."
		db.Background(func(ctx context.Context) {
			admins, err := superadmins(ctx, conn)
			if err != nil {
				log.Errorf("Rank alert: %s", err)
				return
			}
			for _, name := range admins {
				// One job each, so a slow mail does not hold up the others.
				db.Background(func(ctx context.Context) {
					if _, err := mailer.Send(ctx, name, "system", "llm-memory: OpenRouter host "+a.Host+" moved down", body, ""); err != nil {
						log.Errorf("Rank alert to %s: %s", name, err)
					}
				})
			}
		})
	}
}

// superadmins is every account that holds '*:*'.
func superadmins(ctx context.Context, conn db.DB) ([]string, error) {
	rows, err := conn.Query(ctx, superadminsSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

// rankSeed reads back the OpenRouter calls of the last day for one model, up
// to before, so the ranker keeps its measured cost per host across a restart.
//
// The cost column does not record whether OpenRouter billed it or memory-api
// estimated it from the catalog. A row with served_by comes from an
// OpenRouter answer, and OpenRouter reports the billed cost on every answer
// (usage.cost), so these rows are taken as billed; an estimate would only
// make that host look a little dearer or cheaper until live calls replace it.
func rankSeed(conn db.DB) func(ctx context.Context, model string, before time.Time) ([]providers.RankSample, error) {
	return func(ctx context.Context, model string, before time.Time) ([]providers.RankSample, error) {
		rows, err := conn.Query(ctx, `
            SELECT created_at, served_by, COALESCE(input_tokens, 0), COALESCE(cache_read_tokens, 0),
                   COALESCE(output_tokens, 0), cost
              FROM virtual_agent_calls
             WHERE provider = 'openrouter' AND model = $1
               AND status = 'success' AND served_by IS NOT NULL AND cost IS NOT NULL
               AND created_at > NOW() - INTERVAL '1 day' AND created_at < $2
             ORDER BY created_at`, model, before)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []providers.RankSample
		for rows.Next() {
			var s providers.RankSample
			var at time.Time
			var input, cacheRead, output int64
			if err := rows.Scan(&at, &s.ServedBy, &input, &cacheRead, &output, &s.Cost); err != nil {
				return nil, err
			}
			s.At = at
			s.Input, s.CacheRead, s.Output = float64(input), float64(cacheRead), float64(output)
			out = append(out, s)
		}
		return out, rows.Err()
	}
}
