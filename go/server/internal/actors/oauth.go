package actors

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
)

// OAuthHolder is an actor as an MCP OAuth bearer token is checked against
// it (LLM-1113): its id, its name and its oauth_salt.
//
// The token is HMAC(secret, name) for a NULL salt and HMAC(secret, name +
// ":" + salt) otherwise (auth.HMACToken). Every actor created since LLM-1113
// gets a random salt from the column default; the actors that existed
// before keep NULL, so their tokens did not change. The admin delete
// removes the actor row and its salt with it, and a later account that
// registers the same name gets a new salt, so no earlier holder's token
// matches it.
//
// These reads bypass the Cache on purpose: the salt decides which account
// a token logs in as, so it is read from the database on every check.
type OAuthHolder struct {
	ID   int
	Name string
	// Salt is "" when oauth_salt is NULL.
	Salt string
}

const oauthHolderColumns = "SELECT id, name, COALESCE(oauth_salt, '') FROM actors"

// OAuthHolderByName returns the actor that holds name now, or false.
func OAuthHolderByName(ctx context.Context, conn db.DB, name string) (OAuthHolder, bool, error) {
	return scanOAuthHolder(conn.QueryRow(ctx, oauthHolderColumns+" WHERE name = $1", name))
}

// OAuthHolderByID returns the actor with id, or false when it was deleted.
func OAuthHolderByID(ctx context.Context, conn db.DB, id int) (OAuthHolder, bool, error) {
	return scanOAuthHolder(conn.QueryRow(ctx, oauthHolderColumns+" WHERE id = $1", id))
}

func scanOAuthHolder(row pgx.Row) (OAuthHolder, bool, error) {
	var h OAuthHolder
	err := row.Scan(&h.ID, &h.Name, &h.Salt)
	if errors.Is(err, pgx.ErrNoRows) {
		return OAuthHolder{}, false, nil
	}
	if err != nil {
		return OAuthHolder{}, false, err
	}
	return h, true, nil
}
