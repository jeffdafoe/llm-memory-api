package registration

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/actors"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/frontmatter"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/mail"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/notes"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// The default welcome templates (LLM-1657), as seed.sql gives them to a
// fresh install and as the migration gives them to an existing one.

func migrationFile(t *testing.T, name string) string {
	t.Helper()
	// go test runs in the package's directory.
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "migrations", name))
	if err != nil {
		t.Fatal(err)
	}
	// A checkout on Windows can have CRLF line ends; the deploy has LF.
	return strings.ReplaceAll(string(raw), "\r\n", "\n")
}

// seedTemplates is the INSERT statements of seed.sql that make the templates.
func seedTemplates(t *testing.T) string {
	t.Helper()
	seed := migrationFile(t, "seed.sql")
	start := strings.Index(seed, "INSERT INTO public.templates")
	last := strings.LastIndex(seed, "INSERT INTO public.templates")
	if start < 0 {
		t.Fatal("seed.sql has no templates")
	}
	end := strings.Index(seed[last:], "');\n")
	if end < 0 {
		t.Fatal("the last template of seed.sql has no end")
	}
	return seed[start : last+end+len("');\n")]
}

// freshInstall is schema with the templates of seed.sql loaded where an
// install loads them: after the baseline (schema.sql, the first part) and
// before the migrations. So a seed row that needs a migration fails here.
func freshInstall(t *testing.T, schema []string) []string {
	t.Helper()
	return slices.Insert(slices.Clone(schema), 1, seedTemplates(t))
}

// templateTexts is every template's content by "name/kind".
func templateTexts(t *testing.T, pool *pgxpool.Pool) map[string]string {
	t.Helper()
	rows, err := pool.Query(context.Background(), "SELECT name || '/' || kind, content FROM templates")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	texts := map[string]string{}
	for rows.Next() {
		var key, content string
		if err := rows.Scan(&key, &content); err != nil {
			t.Fatal(err)
		}
		texts[key] = content
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return texts
}

func execSQL(t *testing.T, pool *pgxpool.Pool, sql string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql); err != nil {
		t.Fatal(err)
	}
}

const (
	welcomeUp   = "LLM-1657-welcome-save-first_up.sql"
	welcomeDown = "LLM-1657-welcome-save-first_down.sql"
)

// The migration turns the text it replaces into exactly the seed's, so a
// fresh install and an upgraded one hand out the same instructions. It is
// safe on a database that has the new text, and it leaves an edited template
// alone.
func TestWelcomeMigrationMatchesTheSeedDB(t *testing.T) {
	pool := testutil.ScratchDB(t, freshInstall(t, testutil.RealSchema(t))...)
	seeded := templateTexts(t, pool)
	if len(seeded) != 3 {
		t.Fatalf("a fresh install has %d templates, want 3", len(seeded))
	}
	same := func(step string, want map[string]string) {
		t.Helper()
		got := templateTexts(t, pool)
		if len(got) != len(want) {
			t.Errorf("%s: %d templates, want %d", step, len(got), len(want))
		}
		for key, text := range want {
			if got[key] != text {
				t.Errorf("%s: %s differs", step, key)
			}
		}
	}

	execSQL(t, pool, migrationFile(t, welcomeUp))
	same("up a second time", seeded)

	execSQL(t, pool, migrationFile(t, welcomeDown))
	old := templateTexts(t, pool)
	if _, found := old["default/welcome-reference"]; found || !strings.Contains(old["default/welcome"], "## Quick start") {
		t.Fatalf("down did not restore the old templates: %d templates", len(old))
	}
	execSQL(t, pool, migrationFile(t, welcomeUp))
	same("up on the old text", seeded)

	execSQL(t, pool, migrationFile(t, welcomeDown))
	execSQL(t, pool, `UPDATE templates SET content = content || ' edited' WHERE name = 'default' AND kind = 'welcome'`)
	edited := templateTexts(t, pool)
	execSQL(t, pool, migrationFile(t, welcomeUp))
	same("up on an edited template", edited)
}

type zeroEmbedder struct{}

func (zeroEmbedder) Embed(_ context.Context, texts []string) ([][]float64, error) {
	vectors := make([][]float64, len(texts))
	for i := range vectors {
		vectors[i] = []float64{0}
	}
	return vectors, nil
}

// A signup gets the instructions and both notes, with its own name filled
// in, and the instructions name the notes by the slugs they are saved at.
func TestSignupGetsInstructionsAndNotesDB(t *testing.T) {
	pool := testutil.ScratchDB(t, append(freshInstall(t, testutil.TextEmbeddings(t, testutil.RealSchema(t))),
		`INSERT INTO actors (id, name) VALUES (1, 'system'); SELECT setval(pg_get_serial_sequence('actors', 'id'), 100)`)...)
	store := config.NewStore()
	store.Set("open_registration", "true")
	store.Set("minimum_password_length", "10")
	store.Set("realm_host_map", "{}")
	store.Set("note_maximum_size", "512000")
	cache := actors.NewCache(pool)
	log := logger.New(pool, cache, "")
	rt := &Routes{
		DB: pool, Config: store, Actors: cache, Log: log, Moderator: approve{},
		Mail:  &mail.Service{DB: pool, Actors: cache, Log: log},
		Notes: &notes.Service{DB: pool, Config: store, Actors: cache, Memory: &memory.Service{DB: pool, Embedder: zeroEmbedder{}}},
	}
	mux := httpapi.NewRawMux("", http.HandlerFunc(httpapi.NotFound))
	rt.Register(mux)
	req := httptest.NewRequest(http.MethodPost, "/api/register", strings.NewReader(registerBody("")))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	httpapi.WithState(httpapi.ParseJSONBody(mux)).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("signup: %d %s", rec.Code, rec.Body)
	}

	texts := templateTexts(t, pool)
	filled := func(kind string) string {
		_, body := frontmatter.Parse(texts["default/"+kind])
		return strings.ReplaceAll(body, "{agent}", "newcomer")
	}
	read := func(sql string) string {
		t.Helper()
		var text string
		if err := pool.QueryRow(context.Background(), sql).Scan(&text); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return text
	}
	instructions := read(`SELECT startup_instructions FROM agent_configuration WHERE actor_id = (SELECT id FROM actors WHERE name = 'newcomer')`)
	if instructions != filled("welcome") {
		t.Error("the instructions are not the welcome template")
	}
	if got := read(`SELECT content FROM documents WHERE namespace = 'newcomer' AND slug = 'instructions/reference'`); got != filled("welcome-reference") {
		t.Error("the reference note is not the welcome-reference template")
	}
	if !strings.Contains(instructions, "`instructions/reference`") {
		t.Error("the instructions do not name the reference note")
	}
	if n := countRows(t, pool, `SELECT count(*) FROM documents WHERE namespace = 'newcomer'`); n != 2 {
		t.Errorf("%d notes after signup, want the getting-started and reference notes", n)
	}

	// The point of LLM-1657: saving comes before any status or mail call.
	save := strings.Index(instructions, "save_note(")
	if save < 0 {
		t.Fatal("the instructions do not show save_note")
	}
	for _, later := range []string{"activity_start", "mail_check"} {
		if at := strings.Index(instructions, later); at >= 0 && at < save {
			t.Errorf("%s comes before the first save_note (%d, %d)", later, at, save)
		}
	}
}
