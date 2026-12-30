package notes

import (
	"context"
	"time"
)

// TreeNote is a note as the admin's note tree shows it: a name and a date.
type TreeNote struct {
	Slug      string `json:"slug"`
	UpdatedAt Time   `json:"updated_at"`
}

// Tree returns the live notes of namespace, newest first, at most limit of
// them, and whether there are more. Its rows are small (no title, snippet
// or content hash), so a caller can ask for a whole namespace, which the
// listing's ListMaxLimit does not allow.
//
// folder, when not empty, keeps the notes whose slug starts with exactly
// that text. Unlike the listing's prefix, it is not a LIKE pattern and
// upper and lower case differ: the admin deletes what this returns, so
// "a_b/" must not take in "axb/", nor "Old/" the notes of "old/".
func (s *Service) Tree(ctx context.Context, namespace, folder string, limit int) ([]TreeNote, bool, error) {
	// One row past the limit tells a cut list from one of exactly limit.
	rows, err := s.DB.Query(ctx, `
            SELECT slug, updated_at
            FROM documents
            WHERE namespace = $1 AND deleted_at IS NULL AND starts_with(slug, $2)
            ORDER BY updated_at DESC, slug ASC
            LIMIT $3`, namespace, folder, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	found := []TreeNote{}
	more := false
	for rows.Next() {
		if len(found) == limit {
			more = true
			break
		}
		var n TreeNote
		var updated *time.Time
		if err := rows.Scan(&n.Slug, &updated); err != nil {
			return nil, false, err
		}
		n.UpdatedAt = jsTime(updated)
		found = append(found, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	return found, more, nil
}
