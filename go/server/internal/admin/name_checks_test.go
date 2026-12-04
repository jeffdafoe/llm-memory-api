package admin

import (
	"context"
	"fmt"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/testutil"
)

// refuser refuses every name and counts the calls.
type refuser struct{ countingApprover }

func (r *refuser) ModerateActorName(ctx context.Context, name string) (bool, string) {
	r.countingApprover.ModerateActorName(ctx, name)
	return false, "no"
}

// Refused names create no agent, so only the daily limit stops them.
func TestActorsCreateNameCheckLimitDB(t *testing.T) {
	pool := testutil.ScratchDB(t, testutil.RealSchema(t)...)
	seed(t, pool,
		`INSERT INTO actors (id, name) VALUES (2, 'admin'), (12, 'account'), (13, 'other')`,
		`INSERT INTO admin_permissions (actor_id, resource, action) VALUES (2, '*', '*'), (12, 'agents', 'write'), (13, 'agents', 'write')`)
	rt := dbRoutes(pool)
	rt.Config = config.NewStore()
	rt.Config.Set(nameCheckLimitKey, "3")
	start := time.Now()
	rt.NameChecks = NewNameChecks(func() time.Time { return start })
	moderator := &refuser{}
	rt.Moderator = moderator
	create := func(id int, agent string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		if err := rt.actorsCreate(rec, requestAs(`{"name":"`+agent+`"}`, id, "x")); err != nil {
			t.Errorf("%d creates %s: %v", id, agent, err)
		}
		return rec
	}

	// A name that is taken is not reviewed and uses up nothing.
	if rec := create(12, "admin"); rec.Code != 409 {
		t.Fatalf("taken name: %d %s", rec.Code, rec.Body)
	}
	// Ten creates at once: three names are reviewed.
	codes := make([]int, 10)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = create(12, fmt.Sprintf("name-%d", i)).Code
		}()
	}
	wg.Wait()
	count := map[int]int{}
	for _, code := range codes {
		count[code]++
	}
	if count[400] != 3 || count[429] != 7 || moderator.calls != 3 {
		t.Errorf("answers %v after %d reviews, want 3 of 400 and 7 of 429", count, moderator.calls)
	}
	if rec := create(12, "one-more"); rec.Code != 429 || rec.Header().Get("Retry-After") != "86400" {
		t.Errorf("at the limit: %d %v %s", rec.Code, rec.Header(), rec.Body)
	}
	// Another account has its own count, and a superadmin has none.
	if rec := create(13, "elsewhere"); rec.Code != 400 {
		t.Errorf("another account: %d %s", rec.Code, rec.Body)
	}
	for i := 0; i < 5; i++ {
		if rec := create(2, fmt.Sprintf("admin-%d", i)); rec.Code != 400 {
			t.Errorf("superadmin's name %d: %d %s", i, rec.Code, rec.Body)
		}
	}
}

func TestNameChecksWindow(t *testing.T) {
	now := time.Unix(1000000, 0)
	c := NewNameChecks(func() time.Time { return now })
	c.take(12, 2)
	now = now.Add(time.Hour)
	c.take(12, 2)
	if wait := c.take(12, 2); wait != 23*time.Hour {
		t.Errorf("third check waits %v, want until the first is a day old", wait)
	}
	// A lowered limit waits for the later ones.
	if wait := c.take(12, 1); wait != 24*time.Hour {
		t.Errorf("with a limit of 1: %v", wait)
	}
	now = now.Add(23 * time.Hour)
	if wait := c.take(12, 2); wait != 0 {
		t.Errorf("a day after the first: %v", wait)
	}
	if wait := c.take(12, 2); wait != time.Hour {
		t.Errorf("after that one: %v", wait)
	}
	now = now.Add(24 * time.Hour)
	c.take(13, 2)
	if len(c.byAccount) != 1 {
		t.Errorf("%d accounts, want 1", len(c.byAccount))
	}
}

// After a restart the last day comes back from request_log.
func TestNameChecksLoadDB(t *testing.T) {
	pool := testutil.ScratchDB(t, testutil.RealSchema(t)...)
	seed(t, pool,
		`INSERT INTO actors (id, name) VALUES (12, 'account'), (13, 'other')`,
		`INSERT INTO request_log (method, path, status, actor_id, timestamp)
		SELECT v.method, v.path, v.status, v.actor, now() - v.age::interval
		FROM (VALUES
			('POST', '/v1/admin/actors/create', 200, 12, '2 hours'),
			('POST', '/v1/admin/actors/create', 400, 12, '1 hour'),
			('POST', '/v1/admin/actors/create', 200, 12, '25 hours'),
			('POST', '/v1/admin/actors/create', 403, 12, '1 hour'),
			('POST', '/v1/admin/actors/create', 409, 12, '1 hour'),
			('POST', '/v1/admin/actors/create', 429, 12, '1 hour'),
			('OPTIONS', '/v1/admin/actors/create', 200, 12, '1 hour'),
			('POST', '/v1/admin/actors/delete', 200, 12, '1 hour'),
			('POST', '/v1/admin/actors/create', 400, 13, '1 hour'),
			('POST', '/v1/admin/actors/create', 400, NULL, '1 hour')
		) AS v (method, path, status, actor, age)`)
	c := NewNameChecks(nil)
	if err := c.Load(context.Background(), pool); err != nil {
		t.Fatal(err)
	}
	if len(c.byAccount) != 2 || len(c.byAccount[12]) != 2 || len(c.byAccount[13]) != 1 {
		t.Errorf("%v, want 2 checks of 12 and 1 of 13", c.byAccount)
	}
	if wait := c.take(12, 2); wait < 21*time.Hour || wait > 22*time.Hour {
		t.Errorf("after the restart: %v", wait)
	}
}
