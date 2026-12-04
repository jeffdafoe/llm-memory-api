package admin

import (
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/attempts"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/auth"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
)

// passwordNeededMessage is how the dashboard knows to ask for the password and
// send the request again: node/api/public/admin/password-prompt.js compares it.
const passwordNeededMessage = "Enter your current password to confirm this"

// requirePassword answers an error unless the body's current_password is the
// caller's dashboard password. It guards what would outlive a stolen session.
func (c *Common) requirePassword(w http.ResponseWriter, r *http.Request, f httpapi.Fields) (bool, error) {
	if !f.Truthy("current_password") {
		return false, passwordNeeded(w)
	}
	current, err := f.RequireString("current_password")
	if err != nil {
		return false, err
	}
	_, ok, err := c.checkOwnPassword(w, r, current)
	return ok, err
}

func passwordNeeded(w http.ResponseWriter) error {
	httpapi.WriteError(w, http.StatusBadRequest, "PASSWORD_REQUIRED", passwordNeededMessage)
	return nil
}

// requirePasswordFor is requirePassword when the target is a superadmin, whose
// credentials would give the caller a second way in.
func (c *Common) requirePasswordFor(w http.ResponseWriter, r *http.Request, f httpapi.Fields, target int) (bool, error) {
	super, err := c.Admin.IsSuperadmin(r.Context(), target)
	if err != nil || !super {
		return err == nil, err
	}
	return c.requirePassword(w, r, f)
}

// checkOwnPassword checks the caller's dashboard password and answers an error
// when it is wrong. A wrong one counts as a wrong guess at the login. oauthSalt
// is the account's when the password was checked (savePassword).
func (c *Common) checkOwnPassword(w http.ResponseWriter, r *http.Request, current string) (oauthSalt string, ok bool, err error) {
	userID := User(r).ID
	address := httpapi.ClientAddress(r)
	try, retryAfter := c.Logins.Begin(r.Context(), attempts.Password, User(r).Username, address)
	if try == nil {
		c.LogAdmin("current_password_limited", logger.Fields{{Key: "user_id", Value: userID}, {Key: "address", Value: address}})
		httpapi.WriteRateLimited(w, retryAfter)
		return "", false, nil
	}
	defer try.Release()
	var hash, salt *string
	err = c.DB.QueryRow(r.Context(), "SELECT password_hash, password_salt, COALESCE(oauth_salt, '') FROM actors WHERE id = $1", userID).Scan(&hash, &salt, &oauthSalt)
	found := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", false, err
	}
	valid := false
	if found && hash != nil && *hash != "" {
		if salt == nil {
			return "", false, auth.ErrNullSalt
		}
		valid = auth.VerifyPassword(current, *salt, *hash)
	}
	// 400, not 401: the dashboard logs the user out on any 401.
	if !valid {
		try.Failed()
		httpapi.WriteError(w, http.StatusBadRequest, "INVALID_CREDENTIALS", "Current password is incorrect")
		return "", false, nil
	}
	return oauthSalt, true, nil
}
