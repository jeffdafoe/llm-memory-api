package admin

import (
	"context"
	"strings"
	"testing"
)

// save_note and edit_note store a slug without the characters sanitizing
// drops, so a note share must cover the slug that is written, not the one
// that was sent. Actor 7 ("grantee") holds no grant on "victim", only shares.
func TestMCPWriteChecksShareOfStoredSlugDB(t *testing.T) {
	save := func(slug string) string {
		return `{"namespace":"victim","title":"T","content":"new text","slug":"` + slug + `"}`
	}
	edit := func(slug string) string {
		return `{"namespace":"victim","slug":"` + slug + `","old_string":"old","new_string":"new"}`
	}
	cases := []struct {
		name, tool, args string
		// slug is the note the call would write.
		slug    string
		allowed bool
	}{
		{"save under a shared folder", "save_note", save("plain/new"), "plain/new", true},
		{"save to a name the share covers once stored", "save_note", save("pl&ain/new"), "plain/new", true},
		{"save to a name only the sent slug is shared as", "save_note", save("R&D/new"), "RD/new", false},
		{"save, non-ASCII folder", "save_note", save("café/new"), "caf/new", false},
		// Without a slug the save makes one from the title ("plain").
		{"save without a slug", "save_note", `{"namespace":"victim","title":"plain","content":"new text"}`, "plain", false},
		{"save with a slug of dropped characters", "save_note", `{"namespace":"victim","title":"plain","content":"new text","slug":"&é"}`, "plain", false},
		{"edit under a shared folder", "edit_note", edit("plain/old"), "plain/old", true},
		{"edit a name only the sent slug is shared as", "edit_note", edit("R&D/old"), "RD/old", false},
		{"edit, non-ASCII folder", "edit_note", edit("café/old"), "caf/old", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx := newFenceFixture(t)
			seed(t, fx.pool,
				`INSERT INTO documents (namespace, slug, title, content) VALUES
                    ('victim', 'plain/old', 'O', 'old text'), ('victim', 'RD/old', 'O', 'old text'), ('victim', 'caf/old', 'O', 'old text')`,
				`INSERT INTO note_permissions (owner_namespace, slug_pattern, grantee_actor_id, can_read, can_write, granted_by) VALUES
                    ('victim', 'plain/', 7, true, true, 5), ('victim', 'plain', 7, true, true, 5), ('victim', 'R&D/', 7, true, true, 5), ('victim', 'café/', 7, true, true, 5)`)
			ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
			defer cancel()
			a := mcpAnswer(ctx, fx, fx.content.Namespaces, c.tool, c.args)
			var written bool
			if err := fx.pool.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM documents WHERE namespace = 'victim' AND slug = $1 AND content LIKE 'new%')`, c.slug).Scan(&written); err != nil {
				t.Fatal(err)
			}
			if written != c.allowed || (a.status == 200) != c.allowed {
				t.Errorf("%d %s, written %v, want %v", a.status, a.text, written, c.allowed)
			}
			if !c.allowed && !strings.Contains(a.text, "does not have write access") {
				t.Errorf("refusal: %s", a.text)
			}
		})
	}
}
