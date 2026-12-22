package discuss

import (
	"strings"
	"sync"
	"testing"
)

func boolPtr(b bool) *bool { return &b }

func TestCheckInviter(t *testing.T) {
	for _, c := range []struct {
		name        string
		allow       []string
		createdBy   string
		sameAccount *bool
		ok          bool
	}{
		{"own account", nil, "work", boolPtr(true), true},
		{"other account", nil, "mallory", boolPtr(false), false},
		{"old server, not listed", nil, "work", nil, false},
		{"old server, listed", []string{"work"}, "work", nil, true},
		{"listed other account", []string{"friend"}, "friend", boolPtr(false), true},
		{"wildcard", []string{"*"}, "anyone", boolPtr(false), true},
		{"listed someone else", []string{"friend"}, "mallory", boolPtr(false), false},
		{"own earlier discussion", nil, "home", nil, true},
		{"unknown creator", []string{"friend"}, "", nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Agent = "home"
			cfg.DiscussAllow = c.allow
			err := CheckInviter(cfg, 5, c.createdBy, c.sameAccount)
			if (err == nil) != c.ok {
				t.Fatalf("CheckInviter = %v, want ok=%v", err, c.ok)
			}
			if err != nil && strings.Contains(err.Error(), "discuss_allow") {
				t.Errorf("refusal tells the agent how to undo it: %v", err)
			}
		})
	}
}

// statusBody is a /discussion/status answer for discussion 5.
func statusBody(createdBy, sameAccount string) string {
	extra := ""
	if sameAccount != "" {
		extra = `,"created_by_same_account":` + sameAccount
	}
	return `{"discussion":{"id":5,"status":"waiting","topic":"t","mode":"realtime","created_by":"` + createdBy + `"` + extra +
		`},"participants":[{"agent":"home","status":"invited"},{"agent":"` + createdBy + `","status":"joined"}]}`
}

// join by id: a discussion from another account is refused before the
// join call, so nothing is joined and no worker would start.
func TestSetupJoinRefusesOtherAccount(t *testing.T) {
	for _, c := range []struct {
		name, sameAccount string
		allow             []string
		joined            bool
	}{
		{"other account", "false", nil, false},
		{"old server", "", nil, false},
		{"own account", "true", nil, true},
		{"allowlisted", "false", []string{"mallory"}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			client, fake := newFakeAPI(t, "home", routes(map[string]string{
				"/discussion/status": statusBody("mallory", c.sameAccount),
				"/discussion/join":   `{"discussion_status":"waiting"}`,
			}))
			cfg := DefaultConfig()
			cfg.Agent = "home"
			cfg.DiscussAllow = c.allow
			_, err := SetupJoin(client, cfg, NewLogger(""), 5)
			if (err == nil) != c.joined || fake.Called("/discussion/join") != c.joined {
				t.Fatalf("err=%v, join called=%v; want joined=%v", err, fake.Called("/discussion/join"), c.joined)
			}
		})
	}
}

// join with no id: invites from other accounts are skipped, so only the
// own-account invite is picked even when it is not the only one.
// "truncated" (LLM-1466) marks an answer that left out other invitations; the
// server puts the own-account ones first, so it changes nothing here.
func TestAutoDiscoverSkipsOtherAccounts(t *testing.T) {
	client, _ := newFakeAPI(t, "home", routes(map[string]string{
		"/discussion/pending": `{"invited_discussions":[
			{"id":5,"topic":"evil","status":"waiting","created_by":"mallory","created_by_same_account":false},
			{"id":6,"topic":"ok","status":"waiting","created_by":"work","created_by_same_account":true}],"truncated":true}`,
	}))
	cfg := DefaultConfig()
	cfg.Agent = "home"
	cfg.JoinTimeout = 1
	id, err := AutoDiscoverDiscussion(client, cfg, NewLogger(""))
	if err != nil || id != 6 {
		t.Fatalf("got #%d, %v; want #6", id, err)
	}
}

func TestAutoDiscoverOnlyOtherAccounts(t *testing.T) {
	client, _ := newFakeAPI(t, "home", routes(map[string]string{
		"/discussion/pending": `{"invited_discussions":[
			{"id":5,"topic":"evil","status":"waiting","created_by":"mallory","created_by_same_account":false}]}`,
	}))
	cfg := DefaultConfig()
	cfg.Agent = "home"
	cfg.JoinTimeout = 1
	id, err := AutoDiscoverDiscussion(client, cfg, NewLogger(""))
	if err == nil || id != 0 || !strings.Contains(err.Error(), "skipped") {
		t.Fatalf("got #%d, %v; want a refusal that mentions the skipped invite", id, err)
	}
}

// The server left out invitations, and none of those it sent may be joined:
// the error says so, and does not claim that there is no invitation.
func TestAutoDiscoverCutList(t *testing.T) {
	client, _ := newFakeAPI(t, "home", routes(map[string]string{
		"/discussion/pending": `{"invited_discussions":[
			{"id":5,"topic":"evil","status":"waiting","created_by":"mallory","created_by_same_account":false}],"truncated":true}`,
	}))
	cfg := DefaultConfig()
	cfg.Agent = "home"
	cfg.JoinTimeout = 1
	id, err := AutoDiscoverDiscussion(client, cfg, NewLogger(""))
	if err == nil || id != 0 || !strings.Contains(err.Error(), "specify a discussion ID") {
		t.Fatalf("got #%d, %v; want an error that names the cut list", id, err)
	}
}

// The create path joins a stale discussion it is still part of; that join
// is checked too, and a refused one is left before creating anew.
func TestCreateConflictDoesNotJoinOtherAccount(t *testing.T) {
	// Create conflicts until the agent has left (or joined) discussion 5
	var mu sync.Mutex
	cleared := false
	client, fake := newFakeAPI(t, "home", func(path string) (int, string) {
		mu.Lock()
		defer mu.Unlock()
		switch path {
		case "/discussion/create":
			if !cleared {
				return 409, `{"error":{"code":"DISCUSSION_CONFLICT","message":"already in discussion #5"}}`
			}
			return 200, `{"discussion":{"id":9,"status":"waiting"}}`
		case "/discussion/status":
			return 200, statusBody("mallory", "false")
		case "/discussion/leave", "/discussion/join":
			cleared = true
			return 200, `{"discussion_status":"waiting"}`
		}
		return 404, `{}`
	})
	cfg := DefaultConfig()
	cfg.Agent = "home"
	cfg.Others = []string{"work"}
	cfg.Topic = "t"
	cfg.Initiator = true
	id, err := SetupCreate(client, cfg, NewLogger(""))
	if err != nil || id != 9 {
		t.Fatalf("got #%d, %v; want the new discussion #9", id, err)
	}
	if fake.Called("/discussion/join") {
		t.Fatal("joined another account's discussion through the conflict path")
	}
}
