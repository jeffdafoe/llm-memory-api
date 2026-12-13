package mcp

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/actors"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/chat"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/notes"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/permissions"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// The client limits of LLM-1313 on the MCP tools. testutil.ScratchDB says
// when these run.

// MCP chat_send is a client's own send, so the daily chat quota applies.
func TestChatSendToolIsLimited(t *testing.T) {
	pool := testutil.ScratchDB(t, testutil.TextEmbeddings(t, testutil.RealSchema(t))...)
	ctx := context.Background()
	// The sender has already sent its one message of the day.
	if _, err := pool.Exec(ctx, `INSERT INTO actors (name) VALUES ('sender'), ('rcpt');
        INSERT INTO chat_message_texts (message, from_actor_id) SELECT 'hi', id FROM actors WHERE name = 'sender'`); err != nil {
		t.Fatal(err)
	}
	store := config.NewStore()
	store.Set(chat.DailySendLimitKey, "1")
	store.Set(chat.DailySendBytesKey, "0")
	cache := actors.NewCache(pool)
	s := &Server{DB: pool, Chat: &chat.Service{DB: pool, Config: store, Actors: cache, Log: logger.New(pool, cache, "")}}

	_, err := s.chatSend(ctx, argsOf(t, `{"to":"rcpt","message":"again"}`), caller{agent: "sender"})
	var api *apierr.Error
	if !errors.As(err, &api) || api.Status != http.StatusTooManyRequests {
		t.Fatalf("chat_send past the limit: %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM chat_message_texts").Scan(&n); err != nil || n != 1 {
		t.Errorf("%d messages stored (%v), want 1", n, err)
	}
}

// MCP list_notes caps the client's limit at notes.ListMaxLimit.
func TestListNotesToolCapsTheLimit(t *testing.T) {
	pool := testutil.ScratchDB(t, testutil.TextEmbeddings(t, testutil.RealSchema(t))...)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO actors (name) VALUES ('owner');
        INSERT INTO documents (namespace, slug, content)
        SELECT 'owner', 'notes/n' || i, 'body ' || i FROM generate_series(1, 600) AS i`); err != nil {
		t.Fatal(err)
	}
	s := &Server{DB: pool, Notes: &notes.Service{DB: pool}, Namespaces: &permissions.Namespaces{DB: pool}, Shares: &permissions.NoteShares{DB: pool}}
	c := caller{agent: "owner", namespace: "owner"}
	cases := map[string]int{
		`{}`:                                 50,
		`{"limit":10}`:                       10,
		`{"limit":100000}`:                   notes.ListMaxLimit,
		`{"limit":100000,"prefix":"notes/"}`: notes.ListMaxLimit,
	}
	for args, want := range cases {
		out, err := s.listNotes(ctx, argsOf(t, args), c)
		if err != nil {
			t.Fatalf("%s: %v", args, err)
		}
		if got := len(strings.Split(out, "\n")); got != want {
			t.Errorf("%s: %d lines, want %d", args, got, want)
		}
	}
}
