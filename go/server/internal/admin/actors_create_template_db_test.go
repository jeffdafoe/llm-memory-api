package admin

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/actors"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/mail"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// Naming a welcome template on actors/create copies it into the new agent,
// so it needs templates:read as well as the route's agents:write
// (LLM-1308). Account 12 holds only agents:write; 14 holds templates:read
// too. Template 31 is a welcome template, 32 a welcome-note template.
func TestActorsCreateTemplateNeedsTemplatesReadDB(t *testing.T) {
	pool := testutil.ScratchDB(t, testutil.RealSchema(t)...)
	seed(t, pool,
		`INSERT INTO actors (id, name) VALUES (2, 'admin'), (12, 'writer'), (14, 'reader')`,
		`UPDATE actors SET created_by = id`,
		`INSERT INTO admin_permissions (actor_id, resource, action) VALUES
		    (2, '*', '*'), (12, 'agents', 'write'), (14, 'agents', 'write'), (14, 'templates', 'read')`,
		`INSERT INTO templates (id, name, kind, content) VALUES
		    (31, 'secret-welcome', 'welcome', 'secret welcome text'),
		    (32, 'secret-note', 'welcome-note', 'secret note text')`,
		`SELECT setval(pg_get_serial_sequence('actors', 'id'), 100)`)
	rt := dbRoutes(pool)
	rt.Config = config.NewStore()
	rt.NameChecks = NewNameChecks(nil)
	rt.Moderator = &countingApprover{}
	cache := actors.NewCache(pool)
	rt.Mail = &mail.Service{DB: pool, Actors: cache, Log: logger.New(pool, cache, "")}
	create := func(id int, name, body string) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		if err := rt.actorsCreate(rec, requestAs(body, id, name)); err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		return rec
	}
	count := func(sql string, args ...any) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	const refusal = `{"error":{"code":"FORBIDDEN","message":"Applying a welcome template requires templates:read"}}`

	// Without templates:read either template id is refused before the
	// actor exists, and the template's text lands nowhere.
	for _, body := range []string{
		`{"name":"via-welcome","welcome_template_id":31}`,
		`{"name":"via-note","welcome_note_template_id":32}`,
	} {
		rec := create(12, "writer", body)
		if rec.Code != 403 || rec.Body.String() != refusal {
			t.Errorf("%s: %d %s, want 403 %s", body, rec.Code, rec.Body, refusal)
		}
	}
	if n := count(`SELECT count(*) FROM actors WHERE name IN ('via-welcome', 'via-note')`); n != 0 {
		t.Errorf("refused creates made %d actors", n)
	}
	if n := count(`SELECT count(*) FROM agent_configuration WHERE startup_instructions LIKE '%secret%'`) +
		count(`SELECT count(*) FROM mail WHERE body LIKE '%secret%'`) +
		count(`SELECT count(*) FROM documents WHERE content LIKE '%secret%'`); n != 0 {
		t.Errorf("a refused create copied the template %d times", n)
	}

	// Without a template, or for a virtual agent (which gets none), the
	// same account still creates.
	for _, body := range []string{`{"name":"plain"}`, `{"name":"virtual-one","virtual":true,"welcome_template_id":31}`} {
		if rec := create(12, "writer", body); rec.Code != 200 {
			t.Errorf("%s: %d %s", body, rec.Code, rec.Body)
		}
	}

	// With templates:read the welcome template is applied.
	if rec := create(14, "reader", `{"name":"welcomed","welcome_template_id":31}`); rec.Code != 200 {
		t.Fatalf("with templates:read: %d %s", rec.Code, rec.Body)
	}
	if n := count(`SELECT count(*) FROM agent_configuration ac JOIN actors a ON a.id = ac.actor_id
	    WHERE a.name = 'welcomed' AND ac.startup_instructions = 'secret welcome text'`); n != 1 {
		t.Errorf("the template was not applied with templates:read")
	}
}
