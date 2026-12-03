package virtualagent

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/providers"
)

// moderationAgent is the virtual agent that reviews proposed actor names.
const moderationAgent = "actor-name-check"

// moderationPrompt is for a moderation agent without instructions.
const moderationPrompt = "You are a name moderation agent. Evaluate whether the proposed username is appropriate for a professional platform. Reply with exactly APPROVED or REJECTED followed by a brief reason."

// moderationTimeout bounds the review, which a signup waits for.
const moderationTimeout = 15 * time.Second

// maxActorName is the actors.name column width. A longer name cannot be
// created, so it is not worth a model call.
const maxActorName = 50

// Moderator is Node's moderateActorName: a proposed actor name goes to the
// actor-name-check virtual agent. Any failure approves the name, so a model
// that is down, slow or over its cost limit never blocks a signup.
type Moderator struct {
	Agents interface {
		LoadAgent(ctx context.Context, name string) (*Agent, error)
		Invoke(ctx context.Context, agentName string, opts InvokeOptions) (*InvokeResult, error)
	}
	DB  db.DB
	Log *logger.Logger
}

// ModerateActorName returns approved, or false with the reason.
func (m Moderator) ModerateActorName(ctx context.Context, name string) (approved bool, reason string) {
	if utf8.RuneCountInString(name) > maxActorName {
		return true, ""
	}
	ctx, cancel := context.WithTimeout(ctx, moderationTimeout)
	defer cancel()
	answer, err := m.review(ctx, name)
	if err != nil {
		m.Log.Log("actors", "moderation-error", logger.Fields{{Key: "name", Value: name}, {Key: "error", Value: err.Error()}})
		return true, ""
	}
	verdict := strings.ToUpper(answer)
	switch {
	case answer == "" || strings.HasPrefix(verdict, "APPROVED"):
		return true, ""
	case strings.HasPrefix(verdict, "REJECTED"):
		reason = strings.TrimLeft(answer[len("REJECTED"):], " \t\r\n:—-")
		if reason == "" {
			reason = "Name not allowed."
		}
		return false, reason
	}
	m.Log.Log("actors", "moderation-ambiguous", logger.Fields{{Key: "name", Value: name}, {Key: "response", Value: answer[:min(len(answer), 200)]}})
	return true, ""
}

// review is the moderation agent's answer, "" when there is no such agent or
// it has no provider, model or API key.
func (m Moderator) review(ctx context.Context, name string) (string, error) {
	agent, err := m.Agents.LoadAgent(ctx, moderationAgent)
	if err != nil {
		return "", err
	}
	if agent == nil || !agent.Virtual || str(agent.APIKey) == "" || str(agent.Provider) == "" || str(agent.Model) == "" {
		return "", nil
	}
	// On a server without this agent any account could create it and approve
	// its own names.
	var trusted bool
	err = m.DB.QueryRow(ctx, `SELECT EXISTS (
             SELECT 1 FROM actors a JOIN admin_permissions p ON p.actor_id = a.created_by
             WHERE a.id = $1 AND p.resource = '*' AND p.action = '*')`, agent.ActorID).Scan(&trusted)
	if err != nil {
		return "", err
	}
	if !trusted {
		return "", errors.New("the " + moderationAgent + " agent was not created by a superadmin")
	}
	opts := InvokeOptions{UserMessage: "Proposed username: " + name, Context: "name-check", SkipRateLimit: true}
	if strings.TrimSpace(str(agent.StartupInstructions)) == "" {
		prompt := providers.TextPrompt(moderationPrompt)
		opts.SystemPrompt = &prompt
	}
	result, err := m.Agents.Invoke(ctx, moderationAgent, opts)
	if err != nil {
		return "", err
	}
	text, _ := result.Text.(string)
	if text = strings.TrimSpace(text); text == "" {
		return "", errors.New("the model answered without text")
	}
	return text, nil
}
