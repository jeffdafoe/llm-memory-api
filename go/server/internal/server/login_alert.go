package server

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/attempts"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/mail"
)

// superadminsSQL is every account that holds '*:*'.
const superadminsSQL = `SELECT a.name FROM actors a JOIN admin_permissions p ON p.actor_id = a.id
    WHERE p.resource = '*' AND p.action = '*' ORDER BY a.id`

// loginAlert tells the admins about a burst of failed logins: an error on the
// dashboard's error log page, and mail to every superadmin. It runs in the
// background, so a login never waits for it.
//
// The error row has only numbers, because more accounts than the admins can
// open that page. The mail names the accounts that were tried.
func loginAlert(conn db.DB, log *logger.Logger, mailer *mail.Service) func(attempts.Burst) {
	return func(b attempts.Burst) {
		summary := fmt.Sprintf("%d failed logins since %s, for %s accounts from %s addresses. %s",
			b.Failures, b.Since.UTC().Format("2006-01-02 15:04 UTC"), upTo(b.AccountCount), upTo(b.AddressCount), outcome(b))
		log.LogError("auth", "failed-logins", logger.ErrorOpts{Message: summary})
		db.Background(func(ctx context.Context) {
			rows, err := conn.Query(ctx, superadminsSQL)
			if err != nil {
				log.Errorf("Login alert: %s", err)
				return
			}
			var admins []string
			for rows.Next() {
				var name string
				if err := rows.Scan(&name); err != nil {
					log.Errorf("Login alert: %s", err)
					break
				}
				admins = append(admins, name)
			}
			if err := rows.Err(); err != nil {
				log.Errorf("Login alert: %s", err)
			}
			rows.Close()
			// One job each, so a slow mail does not hold up the others.
			for _, name := range admins {
				db.Background(func(ctx context.Context) {
					if _, err := mailer.Send(ctx, name, "system", subject(b), summary+"\n\n"+details(b), ""); err != nil {
						log.Errorf("Login alert to %s: %s", name, err)
					}
				})
			}
		})
	}
}

// upTo is a count that stops at attempts.MaxBurstKeys.
func upTo(n int) string {
	if n >= attempts.MaxBurstKeys {
		return "at least " + strconv.Itoa(n)
	}
	return strconv.Itoa(n)
}

func subject(b attempts.Burst) string {
	if b.FollowUp {
		return "llm-memory: a login succeeded during many failed ones"
	}
	return "llm-memory: many failed logins"
}

func outcome(b attempts.Burst) string {
	if len(b.Broken) == 0 {
		return "No account was logged in to from a new address."
	}
	// The list stops at 10 names.
	n := strconv.Itoa(len(b.Broken))
	if len(b.Broken) >= 10 {
		n = "at least " + n
	}
	return "Accounts logged in to from a new address: " + n + "."
}

// details lists the account names. They are text from whoever tried to log in,
// so each is cut short and quoted.
func details(b attempts.Burst) string {
	var s strings.Builder
	s.WriteString("Accounts tried most: " + quoted(b.Accounts) + "\n")
	if len(b.Broken) > 0 {
		s.WriteString("Logged in to from a new address: " + quoted(b.Broken) + "\n")
		s.WriteString("If you do not know that login, change the password of that account.\n")
	}
	s.WriteString("\nWrong guesses are limited. This alert is not repeated for each attempt.\n")
	return s.String()
}

func quoted(names []string) string {
	out := make([]string, len(names))
	for i, name := range names {
		out[i] = strconv.Quote(name[:min(len(name), 40)])
	}
	return strings.Join(out, ", ")
}
