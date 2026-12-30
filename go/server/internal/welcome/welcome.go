// Package welcome holds what the public signup and /admin/actors/create both
// do for a new agent that gets a welcome template.
package welcome

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/frontmatter"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/notes"
)

// SaveReferences saves every welcome-reference template as a note in the new
// agent's namespace. The welcome instructions stay short because they point
// at these notes, so an agent that gets the instructions needs them too.
// A template that cannot be saved does not stop the next one; the errors come
// back together.
//
// actorID is the new agent's: an actor delete that commits before a save
// refuses it (notes.SaveInput.NamespaceActorID).
func SaveReferences(ctx context.Context, conn db.DB, store *notes.Service, agentName string, actorID int) error {
	contents, err := referenceTemplates(ctx, conn)
	if err != nil {
		return err
	}
	var failed []error
	for _, content := range contents {
		header, body := frontmatter.Parse(content)
		slug := header.Get("slug", "instructions/reference")
		_, err := store.Save(ctx, notes.SaveInput{
			Namespace:        agentName,
			Title:            strings.ReplaceAll(header.Get("title", "Reference"), "{agent}", agentName),
			Content:          strings.ReplaceAll(body, "{agent}", agentName),
			Slug:             slug,
			CreatedBy:        strconv.Itoa(actorID),
			NamespaceActorID: actorID,
		})
		if err != nil {
			failed = append(failed, fmt.Errorf("%s: %w", slug, err))
		}
	}
	// Join of no errors is nil.
	return errors.Join(failed...)
}

// referenceTemplates reads all the rows before the first save, because a save
// takes a connection of its own from the pool.
func referenceTemplates(ctx context.Context, conn db.DB) ([]string, error) {
	rows, err := conn.Query(ctx, "SELECT content FROM templates WHERE kind = 'welcome-reference' ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var contents []string
	for rows.Next() {
		var content string
		if err := rows.Scan(&content); err != nil {
			return nil, err
		}
		contents = append(contents, content)
	}
	return contents, rows.Err()
}
