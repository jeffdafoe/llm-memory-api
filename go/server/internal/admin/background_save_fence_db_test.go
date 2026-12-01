package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/dream"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/notes"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/permissions"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/providers"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/virtualagent"
)

// These run a background note save against the admin actor delete on a
// real Postgres (LLM-1089). The writer reads the namespace's actor when it
// decides to write (the dream's agent row, the virtual agent's row), then
// works for a long time (the model call), and only then saves. When the
// delete commits in that gap, a save that read the actor itself would see a
// name no actor holds and write the note and its usage row back into the
// erased namespace. The writer passes the id it read
// (notes.SaveInput.NamespaceActorID), and the save is refused.

// mapConfig is the dream's config: a missing key is "", which the dream
// reads as its default.
type mapConfig map[string]string

func (c mapConfig) Get(key string) (string, error) { return c[key], nil }

// trustAll trusts every creator of a dream agent.
type trustAll struct{}

func (trustAll) IsTrustedCreator(context.Context, int) (bool, error) { return true, nil }

// dreamLog keeps the dream's log lines, so a test can show why a chunk
// failed.
type dreamLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *dreamLog) Log(_, action string, details logger.Fields) {
	l.mu.Lock()
	defer l.mu.Unlock()
	line := action
	for _, f := range details {
		if s, ok := f.Value.(string); ok {
			line += " " + f.Key + "=" + s
		}
	}
	l.lines = append(l.lines, line)
}

func (l *dreamLog) LogError(string, string, logger.ErrorOpts) {}
func (l *dreamLog) Errorf(string, ...any)                     {}

func (l *dreamLog) has(action, text string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, line := range l.lines {
		if strings.HasPrefix(line, action+" ") && strings.Contains(line, text) {
			return true
		}
	}
	return false
}

// deletingModel is the dream's model. In the call named by during it first
// runs the admin delete of actor 5 to its commit: the delete lands between
// the dream's read of the agent and its save.
type deletingModel struct {
	t       *testing.T
	fx      *fenceFixture
	during  string
	deleted bool
}

func (m *deletingModel) Invoke(_ context.Context, _ string, opts virtualagent.InvokeOptions) (*virtualagent.InvokeResult, error) {
	if opts.Context == m.during && !m.deleted {
		deleteActor(m.t, m.fx, "5")
		m.deleted = true
	}
	return &virtualagent.InvokeResult{Text: "# A quiet day\n\nThe victim wrote a note."}, nil
}

// deleteActor runs the admin delete of actorID to its commit. The delete
// request ends at its own deadline (startDelete gives it testDeadline). The
// cleanup, registered after the database's, runs first and waits up to the
// same time for the delete to end; a delete still running then fails the
// test, and the database is dropped under it.
func deleteActor(t *testing.T, fx *fenceFixture, actorID string) {
	t.Helper()
	done, result := startDelete(dbRoutes(fx.pool), actorID)
	t.Cleanup(func() {
		select {
		case <-done:
		case <-time.After(testDeadline):
			t.Error("the delete did not end before the database is dropped")
		}
	})
	r := receive(t, result, "the delete")
	if r.err != nil || r.code != http.StatusOK {
		t.Fatalf("delete: %d %s %v", r.code, r.body, r.err)
	}
}

// newBackgroundFixture is newFenceFixture with the config the re-index
// after a save reads for a conversation log (a transcript), which a save
// that goes through starts in the background.
func newBackgroundFixture(t *testing.T) *fenceFixture {
	t.Helper()
	fx := newFenceFixture(t)
	cfg := config.NewStore()
	cfg.Set("conversation_chunk_window", "6")
	cfg.Set("conversation_chunk_overlap", "1")
	cfg.Set("conversation_chunk_max_chars", "4000")
	fx.memory.Config = cfg
	return fx
}

// victimRows fails the test for each row left in namespace "victim".
func victimRows(t *testing.T, fx *fenceFixture) {
	t.Helper()
	for _, sql := range []string{
		`SELECT count(*) FROM documents WHERE namespace = $1`,
		`SELECT count(*) FROM namespace_usage WHERE namespace = $1`,
	} {
		if n := countFor(t, fx.pool, sql, "victim"); n != 0 {
			t.Errorf("%s: %d rows left for the deleted namespace, want 0", sql, n)
		}
	}
}

// The dream reads the agent (runAgents), the delete commits during the
// dream's model call, and the dream's save is refused: the erased
// namespace gets no dream note and no usage row.
func TestDreamSaveAfterActorDeleteDB(t *testing.T) {
	fx := newBackgroundFixture(t)
	seed(t, fx.pool,
		`UPDATE agent_configuration SET dream_mode = 'technical', dream_source = 'notes' WHERE actor_id = 5`,
		`INSERT INTO actors (id, name, created_by, expertise) VALUES (10, 'dreamer', 2, '["dream-technical"]')`,
		`INSERT INTO agent_configuration (actor_id, virtual, provider, model, api_key) VALUES (10, true, 'p', 'm', 'k')`,
		`INSERT INTO documents (namespace, slug, title, content, kind, updated_at)
		    VALUES ('victim', 'notes/day', 'Day', 'what happened', 'note', now() - interval '1 hour')`)
	model := &deletingModel{t: t, fx: fx, during: "dream"}
	log := &dreamLog{}
	job := &dream.Job{
		DB: fx.pool, Conns: dream.Pool{Pool: fx.pool},
		Config: mapConfig{"dream_processing_enabled": "true", "dream_interagent_delay": "0", "dream_interchunk_delay": "0"},
		Log:    log, Notes: fx.notes, Agents: model, Trust: trustAll{},
	}
	ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
	defer cancel()
	if _, err := job.Run(ctx); err != nil {
		t.Fatalf("dream run: %v", err)
	}
	if !model.deleted {
		t.Fatal("the dream never called its model, so the delete did not run")
	}
	if !log.has("chunk-error", "was deleted during this write") {
		t.Errorf("the dream's save was not refused as NAMESPACE_DELETED; log: %q", log.lines)
	}
	victimRows(t, fx)
}

// A virtual agent's transcript save: the agent is loaded before its model
// call, the delete commits before the log is written, and the save is
// refused with nothing written.
func TestVATranscriptSaveAfterActorDeleteDB(t *testing.T) {
	fx := newBackgroundFixture(t)
	seed(t, fx.pool, `UPDATE agent_configuration SET dream_mode = 'companion' WHERE actor_id = 5`)
	va := &virtualagent.Service{DB: fx.pool, Notes: fx.notes}
	ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
	defer cancel()
	agent, err := va.LoadAgent(ctx, "victim")
	if err != nil || agent == nil {
		t.Fatalf("load agent: %v %v", agent, err)
	}

	deleteActor(t, fx, "5")

	err = va.LogTranscript(ctx, agent, providers.TextPrompt("system"), "question", "answer", nil, "mail", virtualagent.TranscriptMeta{})
	status, code := apierr.StatusAndCode(err)
	if err == nil || status != http.StatusConflict || code != "NAMESPACE_DELETED" {
		t.Errorf("transcript save: %v (%d %s), want 409 NAMESPACE_DELETED", err, status, code)
	}
	victimRows(t, fx)
}

// The same, when a new account has taken the name before the save: the
// save is held to the deleted account's id, so the erased account's
// transcript does not land in the new account's namespace.
func TestVATranscriptSaveAfterNameReusedDB(t *testing.T) {
	fx := newBackgroundFixture(t)
	seed(t, fx.pool, `UPDATE agent_configuration SET dream_mode = 'companion' WHERE actor_id = 5`)
	va := &virtualagent.Service{DB: fx.pool, Notes: fx.notes}
	ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
	defer cancel()
	agent, err := va.LoadAgent(ctx, "victim")
	if err != nil || agent == nil {
		t.Fatalf("load agent: %v %v", agent, err)
	}

	deleteActor(t, fx, "5")
	seed(t, fx.pool, `INSERT INTO actors (id, name) VALUES (11, 'victim')`)

	err = va.LogTranscript(ctx, agent, providers.TextPrompt("system"), "question", "answer", nil, "mail", virtualagent.TranscriptMeta{})
	status, code := apierr.StatusAndCode(err)
	if err == nil || status != http.StatusConflict || code != "NAMESPACE_DELETED" {
		t.Errorf("transcript save: %v (%d %s), want 409 NAMESPACE_DELETED", err, status, code)
	}
	victimRows(t, fx)
}

// restSave posts body to /v1/documents/save as the session of actor id
// named name, the way the auth middleware leaves the request state.
func restSave(t *testing.T, fx *fenceFixture, id int, name, body string) *httptest.ResponseRecorder {
	t.Helper()
	rt := dbRoutes(fx.pool)
	mux := httpapi.NewRawMux("/v1", http.NotFoundHandler())
	(&notes.Routes{Service: fx.notes, Router: rt.Router, Namespaces: &permissions.Namespaces{DB: fx.pool}}).Register(mux)
	r := httptest.NewRequest(http.MethodPost, "/v1/documents/save", nil)
	r = httpapi.WithStateValue(r, &httpapi.State{ActorID: id, AuthenticatedAgent: name, Body: json.RawMessage(body)})
	ctx, cancel := context.WithTimeout(r.Context(), testDeadline)
	defer cancel()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, r.WithContext(ctx))
	return rec
}

// The REST save picks the id by identity: the session's own id for its own
// namespace, none for another namespace (Save reads that one's actor).
func TestRESTSaveActorIDDB(t *testing.T) {
	note := `"title":"New","content":"text","slug":"notes/new"`
	t.Run("own namespace, session from before the delete", func(t *testing.T) {
		fx := newBackgroundFixture(t)
		// The request was authenticated as the victim before the delete
		// committed; the route runs after it.
		deleteActor(t, fx, "5")
		rec := restSave(t, fx, 5, "victim", `{"namespace":"victim",`+note+`}`)
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "NAMESPACE_DELETED") {
			t.Errorf("save: %d %s, want 409 NAMESPACE_DELETED", rec.Code, rec.Body.String())
		}
		victimRows(t, fx)
	})
	t.Run("another actor's live namespace", func(t *testing.T) {
		fx := newBackgroundFixture(t)
		seed(t, fx.pool, `INSERT INTO namespace_permissions (actor_id, namespace, can_read, can_write) VALUES (7, 'victim', true, true)`)
		rec := restSave(t, fx, 7, "grantee", `{"namespace":"victim",`+note+`}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("save: %d %s", rec.Code, rec.Body.String())
		}
		if n := countFor(t, fx.pool, `SELECT count(*) FROM documents WHERE namespace = $1`, "victim"); n != 1 {
			t.Errorf("%d notes in the victim's namespace, want 1", n)
		}
	})
	t.Run("a namespace no actor holds", func(t *testing.T) {
		fx := newBackgroundFixture(t)
		seed(t, fx.pool, `INSERT INTO namespace_permissions (actor_id, namespace, can_read, can_write) VALUES (7, 'projects', true, true)`)
		rec := restSave(t, fx, 7, "grantee", `{"namespace":"projects",`+note+`}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("save: %d %s", rec.Code, rec.Body.String())
		}
		if n := countFor(t, fx.pool, `SELECT count(*) FROM documents WHERE namespace = $1`, "projects"); n != 1 {
			t.Errorf("%d notes in projects, want 1", n)
		}
	})
}

// With no delete the same writes work: the dream saves its note and the
// virtual agent its transcript into the live namespace. A save given the
// id of an actor that does not hold the namespace is refused: the id must
// be the namespace's actor, not the writer's.
func TestBackgroundSavesForALiveNamespaceDB(t *testing.T) {
	t.Run("dream", func(t *testing.T) {
		fx := newBackgroundFixture(t)
		seed(t, fx.pool,
			`UPDATE agent_configuration SET dream_mode = 'technical', dream_source = 'notes' WHERE actor_id = 5`,
			`INSERT INTO actors (id, name, created_by, expertise) VALUES (10, 'dreamer', 2, '["dream-technical"]')`,
			`INSERT INTO agent_configuration (actor_id, virtual, provider, model, api_key) VALUES (10, true, 'p', 'm', 'k')`,
			`INSERT INTO documents (namespace, slug, title, content, kind, updated_at)
			    VALUES ('victim', 'notes/day', 'Day', 'what happened', 'note', now() - interval '1 hour')`)
		job := &dream.Job{
			DB: fx.pool, Conns: dream.Pool{Pool: fx.pool},
			Config: mapConfig{"dream_processing_enabled": "true", "dream_interagent_delay": "0", "dream_interchunk_delay": "0"},
			Log:    &dreamLog{}, Notes: fx.notes, Agents: &deletingModel{t: t, fx: fx, during: "none"}, Trust: trustAll{},
		}
		ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
		defer cancel()
		if _, err := job.Run(ctx); err != nil {
			t.Fatalf("dream run: %v", err)
		}
		if n := countFor(t, fx.pool, `SELECT count(*) FROM documents WHERE namespace = $1 AND slug LIKE 'dreams/%'`, "victim"); n != 1 {
			t.Errorf("%d dream notes in the live namespace, want 1", n)
		}
	})
	t.Run("virtual agent transcript", func(t *testing.T) {
		fx := newBackgroundFixture(t)
		seed(t, fx.pool, `UPDATE agent_configuration SET dream_mode = 'companion' WHERE actor_id = 5`)
		va := &virtualagent.Service{DB: fx.pool, Notes: fx.notes}
		ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
		defer cancel()
		agent, err := va.LoadAgent(ctx, "victim")
		if err != nil || agent == nil {
			t.Fatalf("load agent: %v %v", agent, err)
		}
		if err := va.LogTranscript(ctx, agent, providers.TextPrompt("system"), "question", "answer", nil, "mail", virtualagent.TranscriptMeta{}); err != nil {
			t.Fatalf("transcript save: %v", err)
		}
		for _, sql := range []string{
			`SELECT count(*) FROM documents WHERE namespace = $1 AND slug LIKE 'conversations/%'`,
			`SELECT count(*) FROM namespace_usage WHERE namespace = $1`,
		} {
			if n := countFor(t, fx.pool, sql, "victim"); n != 1 {
				t.Errorf("%s: %d, want 1", sql, n)
			}
		}
	})
	t.Run("id of another actor", func(t *testing.T) {
		fx := newBackgroundFixture(t)
		ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
		defer cancel()
		_, err := fx.notes.Save(ctx, notes.SaveInput{
			Namespace: "victim", Slug: "notes/new", Title: "New", Content: "text", NamespaceActorID: 7,
		})
		status, code := apierr.StatusAndCode(err)
		if err == nil || status != http.StatusConflict || code != "NAMESPACE_DELETED" {
			t.Errorf("save with the grantee's id: %v (%d %s), want 409 NAMESPACE_DELETED", err, status, code)
		}
		victimRows(t, fx)
	})
}
