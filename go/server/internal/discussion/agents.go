package discussion

import (
	"context"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/actors"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
)

// A virtual agent takes part in a discussion on its creator's access: the
// creator must be allowed to use it when the discussion is created, when the
// agent joins, and each time it answers.

func noAgentAccess(agent string) error {
	return apierr.New(http.StatusForbidden, `The discussion's creator does not have access to agent "`+agent+`"`)
}

// virtualAgents returns which of the named participants are virtual agents,
// by actor id. One that the creator may not use is refused. A name with no
// actor is left to the caller.
func (s *Service) virtualAgents(ctx context.Context, creatorID int, names []string, byName map[string]actors.Actor) (map[int]bool, error) {
	ids := make([]int, 0, len(names))
	for _, name := range names {
		if actor, ok := byName[name]; ok {
			ids = append(ids, actor.ID)
		}
	}
	rows, err := s.DB.Query(ctx, "SELECT actor_id FROM agent_configuration WHERE actor_id = ANY($1) AND virtual = TRUE", ids)
	if err != nil {
		return nil, err
	}
	virtualIDs, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		return nil, err
	}
	virtual := map[int]bool{}
	for _, id := range virtualIDs {
		virtual[id] = true
	}
	for _, name := range names {
		actor, ok := byName[name]
		if !ok || !virtual[actor.ID] || actor.ID == creatorID {
			continue
		}
		ok, err := actors.CanAccessVirtualAgent(ctx, s.DB, creatorID, actor.ID)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, noAgentAccess(name)
		}
	}
	return virtual, nil
}

// creatorMayUse reports whether the actor may take part on the access of the
// discussion's creator. Any actor that is not a virtual agent may.
func (s *Service) creatorMayUse(ctx context.Context, discussionID any, actorID int) (bool, error) {
	var creatorID int
	var virtual bool
	if err := s.DB.QueryRow(ctx,
		`SELECT d.created_by_actor_id, EXISTS(SELECT 1 FROM agent_configuration WHERE actor_id = $2 AND virtual = TRUE)
         FROM discussions d WHERE d.id = $1`, discussionID, actorID).Scan(&creatorID, &virtual); err != nil {
		return false, err
	}
	if !virtual || creatorID == actorID {
		return true, nil
	}
	return actors.CanAccessVirtualAgent(ctx, s.DB, creatorID, actorID)
}

// AgentStanding is whether a virtual agent that is about to answer is still
// in the discussion, and whether the discussion's creator may still use it.
func (s *Service) AgentStanding(ctx context.Context, discussionID ID, actorID int) (joined, allowed bool, err error) {
	refused, err := s.joinedActor(ctx, discussionID.Param(), actorID)
	if err != nil || refused != nil {
		return false, false, err
	}
	allowed, err = s.creatorMayUse(ctx, discussionID.Param(), actorID)
	return true, allowed, err
}

// AgentMayVote is whether the vote is an open one of the discussion and the
// agent has joined it.
func (s *Service) AgentMayVote(ctx context.Context, discussionID, voteID ID, actorID int) (bool, error) {
	var ok bool
	err := s.DB.QueryRow(ctx,
		`SELECT EXISTS(
            SELECT 1 FROM discussion_votes v
            JOIN discussion_participants dp ON dp.discussion_id = v.discussion_id
            WHERE v.id = $1 AND v.discussion_id = $2 AND v.status = 'open' AND dp.actor_id = $3 AND dp.status = 'joined')`,
		voteID.Param(), discussionID.Param(), actorID).Scan(&ok)
	return ok, err
}
