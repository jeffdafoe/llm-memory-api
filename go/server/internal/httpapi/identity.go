package httpapi

import (
	"net/http"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/sanitize"
)

// OwnAccount is the caller's own account name: the authenticated agent, or
// the account a web session belongs to.
func OwnAccount(r *http.Request) string {
	st := StateOf(r)
	if st.AuthenticatedAgent == "" && st.AuthenticatedUser != nil {
		return st.AuthenticatedUser.Username
	}
	return st.AuthenticatedAgent
}

// Identity is the account a mail, chat or discussion call acts as. It is the
// caller's own account: a truthy field that does not sanitize to that name
// is 403 IDENTITY_MISMATCH, written directly as Node did (a value of another
// JSON type is never equal to it). Only a superadmin's web session may name
// another account. done means the response is written.
func Identity(w http.ResponseWriter, r *http.Request, f Fields, field, mismatch string) (name string, done bool, err error) {
	agent := OwnAccount(r)
	if StateOf(r).Superadmin {
		name, err := AgentField(f, field)
		if name == "" {
			name = agent
		}
		return name, false, err
	}
	if f.Truthy(field) {
		s, isString := f.String(field)
		if given := sanitize.AgentName(s); !isString || given != "" && given != agent {
			WriteError(w, http.StatusForbidden, "IDENTITY_MISMATCH", mismatch)
			return "", true, nil
		}
	}
	return agent, false, nil
}

// AgentField is an optional agent-name field, sanitized.
func AgentField(f Fields, field string) (string, error) {
	s, err := f.OptionalString(field)
	return sanitize.AgentName(s), err
}
