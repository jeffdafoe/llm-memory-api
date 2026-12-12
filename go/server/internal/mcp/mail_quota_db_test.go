package mcp

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/actors"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/mail"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// MCP mail_send is an agent's own send, so the daily quota (LLM-1306)
// applies to it. testutil.ScratchDB says when this runs.
func TestMailSendToolIsLimited(t *testing.T) {
	pool := testutil.ScratchDB(t, testutil.TextEmbeddings(t, testutil.RealSchema(t))...)
	ctx := context.Background()
	// The sender has already sent its one mail of the day.
	if _, err := pool.Exec(ctx, `INSERT INTO actors (name) VALUES ('sender'), ('rcpt');
        INSERT INTO mail (subject, body, from_actor_id, to_actor_id)
        SELECT 's', 'b', f.id, r.id FROM actors f, actors r WHERE f.name = 'sender' AND r.name = 'rcpt'`); err != nil {
		t.Fatal(err)
	}
	store := config.NewStore()
	store.Set(mail.DailySendLimitKey, "1")
	store.Set(mail.DailySendBytesKey, "0")
	cache := actors.NewCache(pool)
	s := &Server{DB: pool, Mail: &mail.Service{DB: pool, Config: store, Actors: cache, Log: logger.New(pool, cache, "")}}

	_, err := s.mailSend(ctx, argsOf(t, `{"to":"rcpt","subject":"s","body":"b"}`), caller{agent: "sender"})
	var api *apierr.Error
	if !errors.As(err, &api) || api.Status != http.StatusTooManyRequests {
		t.Fatalf("mail_send past the limit: %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM mail").Scan(&n); err != nil || n != 1 {
		t.Errorf("%d mails stored (%v), want 1", n, err)
	}
}
