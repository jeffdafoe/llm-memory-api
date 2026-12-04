package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// countingApprover counts the names that reached the moderation.
type countingApprover struct {
	mu    sync.Mutex
	calls int
}

func (c *countingApprover) ModerateActorName(context.Context, string) (bool, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	return true, ""
}

func TestActorsCreateLimitDB(t *testing.T) {
	pool := testutil.ScratchDB(t, testutil.RealSchema(t)...)
	seed(t, pool,
		`INSERT INTO actors (id, name) VALUES (2, 'admin'), (12, 'account'), (13, 'veteran')`,
		`UPDATE actors SET created_by = id`,
		`INSERT INTO admin_permissions (actor_id, resource, action) VALUES (2, '*', '*'), (12, 'agents', 'write'), (13, 'agents', 'write')`,
		// 13 has more agents than the limit from before it.
		`INSERT INTO actors (id, name, created_by) VALUES (21, 'old-1', 13), (22, 'old-2', 13), (23, 'old-3', 13), (24, 'old-4', 13)`,
		`SELECT setval(pg_get_serial_sequence('actors', 'id'), 100)`)
	rt := dbRoutes(pool)
	rt.Config = config.NewStore()
	rt.Config.Set(agentLimitKey, "3")
	rt.NameChecks = NewNameChecks(nil)
	moderator := &countingApprover{}
	rt.Moderator = moderator
	create := func(id int, name, agent string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		if err := rt.actorsCreate(rec, requestAs(`{"name":"`+agent+`"}`, id, name)); err != nil {
			t.Errorf("%s creates %s: %v", name, agent, err)
		}
		return rec
	}

	// Ten creates at once by a normal account: three pass.
	codes := make([]int, 10)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = create(12, "account", fmt.Sprintf("agent-%d", i)).Code
		}()
	}
	wg.Wait()
	created := 0
	for _, code := range codes {
		if code == 200 {
			created++
		} else if code != 403 {
			t.Errorf("status %d", code)
		}
	}
	if created != 3 {
		t.Errorf("%d agents created, want 3 (%v)", created, codes)
	}

	// At the limit, the answer comes before the moderation.
	before := moderator.calls
	rec := create(12, "account", "one-more")
	var body struct {
		Error struct{ Code, Message string }
	}
	json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != 403 || body.Error.Code != "AGENT_LIMIT" || !strings.Contains(body.Error.Message, "can have 3 agents") {
		t.Errorf("at the limit: %d %s", rec.Code, rec.Body)
	}
	if rec := create(13, "veteran", "one-more"); rec.Code != 403 {
		t.Errorf("above the limit: %d %s", rec.Code, rec.Body)
	}
	if moderator.calls != before {
		t.Errorf("%d moderation calls at the limit", moderator.calls-before)
	}
	var kept int
	if err := pool.QueryRow(context.Background(), "SELECT COUNT(*) FROM actors WHERE created_by = 13 AND id <> 13").Scan(&kept); err != nil || kept != 4 {
		t.Errorf("the veteran has %d agents, want 4 (%v)", kept, err)
	}

	// A deleted agent makes room, and a superadmin has no limit.
	seed(t, pool, `DELETE FROM agent_permissions WHERE actor_id IN (SELECT id FROM actors WHERE created_by = 12 AND id <> 12)`,
		`DELETE FROM agent_configuration WHERE actor_id IN (SELECT id FROM actors WHERE created_by = 12 AND id <> 12)`,
		`DELETE FROM actors WHERE id = (SELECT MAX(id) FROM actors WHERE created_by = 12)`)
	if rec := create(12, "account", "replacement"); rec.Code != 200 {
		t.Errorf("after a delete: %d %s", rec.Code, rec.Body)
	}
	for i := 0; i < 5; i++ {
		if rec := create(2, "admin", fmt.Sprintf("admin-agent-%d", i)); rec.Code != 200 {
			t.Errorf("superadmin's agent %d: %d %s", i, rec.Code, rec.Body)
		}
	}
}
