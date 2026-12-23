package chat

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
)

const keepScene = `"scene_id":"11111111-2222-3333-4444-555555555555","within_ms":10000`

func TestKeepCacheValidation(t *testing.T) {
	rt := &Routes{}
	tools := `"tools_offered":[{"name":"say"}]`
	for _, c := range []struct {
		body, agent string
		status      int
		msg         string
	}{
		{``, "salem-engine", 400, "Required fields: to_agent, scene_id, within_ms, tools_offered"},
		{`{"to_agent":"va",` + keepScene + `,` + tools + `}`, "agent-a", 403, "keep-cache is only supported for sim engine chat"},
		{`{"from_agent":"salem-engine","to_agent":"va",` + keepScene + `,` + tools + `}`, "agent-a", 403, "from_agent does not match authenticated agent"},
		{`{` + keepScene + `,` + tools + `}`, "salem-engine", 400, "Required field: to_agent"},
		{`{"to_agent":"va",` + tools + `}`, "salem-engine", 400, "scene_id must be a UUID string"},
		{`{"to_agent":"va","scene_id":"11111111-2222-3333-4444-555555555555",` + tools + `}`, "salem-engine", 400, "within_ms must be an integer from 0 to 300000"},
		{`{"to_agent":"va","scene_id":"11111111-2222-3333-4444-555555555555","within_ms":300001,` + tools + `}`, "salem-engine", 400, "within_ms must be an integer from 0 to 300000"},
		{`{"to_agent":"va",` + keepScene + `}`, "salem-engine", 400, "tools_offered must be a non-empty array"},
		{`{"to_agent":"va",` + keepScene + `,"tools_offered":[]}`, "salem-engine", 400, "tools_offered must be a non-empty array"},
		{`{"to_agent":"va",` + keepScene + `,` + tools + `,"stable_context":5}`, "salem-engine", 400, "stable_context must be a string"},
		{`{"to_agent":"va",` + keepScene + `,` + tools + `,"sim_actor_id":5}`, "salem-engine", 400, "sim_actor_id must be a string up to 100 chars"},
	} {
		rec := httptest.NewRecorder()
		if err := rt.keepCache(rec, request(c.body, c.agent)); err != nil {
			t.Errorf("%s: err %v", c.body, err)
			continue
		}
		if rec.Code != c.status || !strings.Contains(rec.Body.String(), c.msg) {
			t.Errorf("%s: %d %s, want %d %s", c.body, rec.Code, rec.Body, c.status, c.msg)
		}
	}
}

// The route asks the virtual agent with the scene's own history, writes no
// chat row (the mock allows no other query) and answers what came back.
func TestKeepCacheRoute(t *testing.T) {
	body := `{"to_agent":"salem-magistrate",` + keepScene + `,"tools_offered":[{"name":"say"}],"stable_context":"The matter.","sim_actor_name":"the magistrates"}`
	for _, c := range []struct {
		name   string
		kept   CacheKept
		err    error
		access bool
		status int
		want   string
	}{
		{"kept", CacheKept{Kept: true, ReadTokens: 343655, WrittenTokens: 2}, nil, true, 200, `{"kept":true,"read_tokens":343655,"written_tokens":2}`},
		{"no cache", CacheKept{Reason: NotKeptNoCache}, nil, true, 200, `{"kept":false,"reason":"no_cache","read_tokens":0,"written_tokens":0}`},
		{"over budget", CacheKept{}, &OverBudgetError{Message: "cap"}, true, 402, `{"error":{"code":"OVER_BUDGET","message":"cap"}}`},
		{"busy", CacheKept{}, &RateLimitedError{Message: "slow down"}, true, 429, `{"error":{"code":"RATE_LIMITED","message":"slow down"}}`},
		{"provider down", CacheKept{}, errors.New("down"), true, 502, `{"error":{"code":"REPLY_FAILED","message":"down"}}`},
		{"no access", CacheKept{}, nil, false, 0, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, mock, agents, _ := newService(t)
			agents.kept, agents.err = c.kept, c.err
			expectActor(mock, "salem-engine", 10)
			expectActor(mock, "salem-magistrate", 11)
			expectAccess(mock, 10, 11, c.access)
			rec := httptest.NewRecorder()
			err := (&Routes{Service: s}).keepCache(rec, request(body, "salem-engine"))
			if !c.access {
				if status(err) != 403 || len(agents.keeps) != 0 {
					t.Errorf("err %v, %d calls", err, len(agents.keeps))
				}
				return
			}
			if err != nil || rec.Code != c.status || rec.Body.String() != c.want {
				t.Errorf("%v %d %s, want %d %s", err, rec.Code, rec.Body, c.status, c.want)
			}
			if len(agents.keeps) != 1 {
				t.Fatalf("%d calls", len(agents.keeps))
			}
			if !agents.wanted() {
				t.Error("the model call is refused within its time")
			}
			in := agents.keeps[0]
			if in.VirtualAgent != "salem-magistrate" || in.FromAgent != "salem-engine" || in.FromActorID != 10 || *in.HistoryScope != "scene" ||
				*in.SceneID == "" || *in.StableContext != "The matter." || string(in.ToolsOffered) != `[{"name":"say"}]` || *in.SimActorName != "the magistrates" {
				t.Errorf("asked with %+v", in)
			}
		})
	}
}

// The model call is wanted until the time in the request is over, and only
// while the engine still waits for the answer.
func TestKeepCacheIsWanted(t *testing.T) {
	for _, c := range []struct {
		name, within string
		hangUp       bool
		want         bool
	}{
		{"in time", "60000", false, true},
		{"the time is over", "0", false, false},
		{"the engine hung up", "60000", true, false},
	} {
		s, mock, agents, _ := newService(t)
		expectActor(mock, "salem-engine", 10)
		expectActor(mock, "salem-magistrate", 11)
		expectAccess(mock, 10, 11, true)
		r := request(`{"to_agent":"salem-magistrate","scene_id":"11111111-2222-3333-4444-555555555555","within_ms":`+c.within+`,"tools_offered":[{"name":"say"}]}`, "salem-engine")
		ctx, hangUp := context.WithCancel(r.Context())
		if err := (&Routes{Service: s}).keepCache(httptest.NewRecorder(), r.WithContext(ctx)); err != nil {
			t.Fatal(err)
		}
		if c.hangUp {
			hangUp()
		}
		if got := agents.wanted(); got != c.want {
			t.Errorf("%s: wanted %v, want %v", c.name, got, c.want)
		}
		hangUp()
	}
}
