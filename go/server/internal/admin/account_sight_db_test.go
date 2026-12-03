package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// An account with no grants (12 "newcomer") next to others: 2 "admin" is a
// superadmin, 5 and 7 are accounts it was given no sight of, 13
// "findable" opted in to being found and 14 "helper" is its own agent.
func newSightFixture(t *testing.T) *fenceFixture {
	t.Helper()
	fx := newFenceFixture(t)
	seed(t, fx.pool,
		`INSERT INTO actors (id, name) VALUES (12, 'newcomer'), (13, 'findable'), (14, 'helper')`,
		`UPDATE actors SET visible_to_others = true WHERE id = 13`,
		`UPDATE actors SET created_by = 12 WHERE id = 14`,
		`INSERT INTO documents (namespace, slug, title, content) VALUES ('newcomer', 'notes/a', 'A', 'a'), ('helper', 'notes/a', 'A', 'a'), ('victim', 'notes/a', 'A', 'a')`,
		// The notes above may have made usage rows of their own.
		`DELETE FROM namespace_usage`,
		`INSERT INTO namespace_usage (namespace, note_count, total_bytes) VALUES ('newcomer', 1, 1), ('helper', 1, 1), ('victim', 1, 1), ('shared', 2, 20)`)
	return fx
}

// The routes that list namespaces answer an account that was given no sight
// of others with its own namespace alone, one with a read grant also with
// that namespace, and a superadmin with all.
func TestNamespaceListsNeedSightDB(t *testing.T) {
	fx := newSightFixture(t)
	seed(t, fx.pool, `INSERT INTO namespace_permissions (actor_id, namespace, can_read) VALUES (14, 'shared', true), (14, 'victim', false)`)
	ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
	defer cancel()
	content := func(h func(*ContentRoutes) func(http.ResponseWriter, *http.Request) error, body string) func(int, string) routeAnswer {
		return func(id int, name string) routeAnswer {
			return adminAnswerAs(ctx, fx, fx.content.Namespaces, id, name, h, body)
		}
	}
	usage := func(c *ContentRoutes) func(http.ResponseWriter, *http.Request) error { return c.notesUsage }
	namespaces := func(c *ContentRoutes) func(http.ResponseWriter, *http.Request) error { return c.notesNamespaces }
	actorsNamespaces := func(*ContentRoutes) func(http.ResponseWriter, *http.Request) error { return fx.rt.actorsNamespaces }
	all := []string{"helper", "newcomer", "shared", "victim"}
	own, granted := []string{"newcomer"}, []string{"helper", "shared"}
	cases := []struct {
		name string
		run  func(int, string) routeAnswer
		// The answers for newcomer, helper (which reads "shared") and the
		// superadmin.
		newcomer, helper, admin []string
	}{
		{"notes usage", content(usage, `{}`), own, granted, all},
		{"notes usage of victim", content(usage, `{"namespace":"victim"}`), nil, nil, []string{"victim"}},
		{"notes usage of shared", content(usage, `{"namespace":"shared"}`), nil, []string{"shared"}, []string{"shared"}},
		{"notes usage of newcomer", content(usage, `{"namespace":"newcomer"}`), own, nil, own},
		{"notes namespaces", content(namespaces, `{}`), own, granted, all},
		{"actors namespaces", content(actorsNamespaces, `{}`), own, granted, all},
	}
	for _, c := range cases {
		for _, as := range []struct {
			id   int
			name string
			want []string
		}{{12, "newcomer", c.newcomer}, {14, "helper", c.helper}, {2, "admin", c.admin}} {
			a := c.run(as.id, as.name)
			if got := listedNamespaces(t, a); a.status != http.StatusOK || !slices.Equal(got, as.want) {
				t.Errorf("%s as %s: %d %v, want %v", c.name, as.name, a.status, got, as.want)
			}
		}
	}
}

// listedNamespaces is the sorted namespaces of an answer: its one list, of
// names or of rows with a namespace.
func listedNamespaces(t *testing.T, a routeAnswer) []string {
	t.Helper()
	var body map[string][]any
	if err := json.Unmarshal([]byte(a.text), &body); err != nil {
		t.Fatalf("%d %s: %v", a.status, a.text, err)
	}
	var list []string
	for _, entries := range body {
		for _, e := range entries {
			if row, ok := e.(map[string]any); ok {
				e = row["namespace"]
			}
			list = append(list, e.(string))
		}
	}
	slices.Sort(list)
	return list
}

// A share names an actor the caller may see or that opted in to being
// found. Any other is the 404 of a missing one, and no share is written, so
// the share lists never show its name.
func TestShareGranteeNeedsSightDB(t *testing.T) {
	fx := newSightFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
	defer cancel()
	create := func(c *ContentRoutes) func(http.ResponseWriter, *http.Request) error { return c.sharesCreate }
	list := func(c *ContentRoutes) func(http.ResponseWriter, *http.Request) error { return c.sharesList }
	cases := []struct {
		id      int
		name    string
		grantee string
		status  int
	}{
		{12, "newcomer", `5`, 404},
		{12, "newcomer", `"5"`, 404},
		{12, "newcomer", `2`, 404},
		{12, "newcomer", `999`, 404},
		{12, "newcomer", `99999999999`, 400},
		{12, "newcomer", `"x"`, 400},
		{12, "newcomer", `[5]`, 400},
		{12, "newcomer", `13`, 200},
		{12, "newcomer", `14`, 200},
		{12, "newcomer", `null`, 200},
		{2, "admin", `5`, 200},
		{2, "admin", `999`, 404},
	}
	for _, c := range cases {
		a := adminAnswerAs(ctx, fx, fx.content.Namespaces, c.id, c.name, create,
			`{"owner_namespace":"`+c.name+`","slug_pattern":"notes/","grantee_actor_id":`+c.grantee+`}`)
		if a.status != c.status {
			t.Errorf("%s shares with %s: %d %s, want %d", c.name, c.grantee, a.status, a.text, c.status)
		}
		if a.status == 404 && a.text != errorBody("NOT_FOUND", "Actor not found") {
			t.Errorf("%s shares with %s: %s", c.name, c.grantee, a.text)
		}
	}
	a := adminAnswerAs(ctx, fx, fx.content.Namespaces, 12, "newcomer", list, `{"owner_namespace":"newcomer"}`)
	if a.status != 200 || !strings.Contains(a.text, `"findable"`) || !strings.Contains(a.text, `"helper"`) || strings.Contains(a.text, `"victim"`) || strings.Contains(a.text, `"admin"`) {
		t.Errorf("shares list: %d %s", a.status, a.text)
	}
}
