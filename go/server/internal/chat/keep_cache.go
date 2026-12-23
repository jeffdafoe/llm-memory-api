package chat

import (
	"context"
	"errors"
	"net/http"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/actors"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
)

// CacheKept is the answer to POST /v1/chat/keep-cache. ReadTokens came from
// the provider's cache; WrittenTokens did not, and were paid in full.
type CacheKept struct {
	Kept          bool    `json:"kept"`
	Reason        string  `json:"reason,omitempty"`
	ReadTokens    float64 `json:"read_tokens"`
	WrittenTokens float64 `json:"written_tokens"`
}

// The reasons of a CacheKept that kept nothing.
const (
	// NotKeptNoCache: this agent's prompts are not cached, or its provider has
	// no such request. No model call was made.
	NotKeptNoCache = "no_cache"
	// NotKeptNoHistory: the scene has no turn yet. No model call was made.
	NotKeptNoHistory = "no_history"
	// NotKeptTooLate: the cache was gone, and the call paid to write it again.
	NotKeptTooLate = "too_late"
)

// KeepCache keeps the provider's cached prompt of a scene between a village
// agent and salem-engine, without a turn (LLM-1507). The sender must be
// allowed to use the agent, as for a message.
func (s *Service) KeepCache(ctx context.Context, in DirectChat) (CacheKept, error) {
	from, err := s.Actors.RequireByName(ctx, in.FromAgent)
	if err != nil {
		return CacheKept{}, err
	}
	va, err := s.Actors.RequireByName(ctx, in.VirtualAgent)
	if err != nil {
		return CacheKept{}, err
	}
	allowed, err := actors.CanAccessVirtualAgent(ctx, s.DB, from.ID, va.ID)
	if err != nil {
		return CacheKept{}, err
	}
	if !allowed {
		return CacheKept{}, apierr.WithCode(http.StatusForbidden, "FORBIDDEN", "No access to "+in.VirtualAgent)
	}
	in.VirtualAgent, in.FromActorID = va.Name, from.ID
	return s.Agents.KeepCache(ctx, in)
}

// keepCache is POST /v1/chat/keep-cache {to_agent, scene_id, tools_offered,
// stable_context, sim_actor_id, sim_actor_name}. tools_offered and
// stable_context must be those of the scene's last turn: they are part of the
// cached prompt, and only the engine has them. The history is the scene's
// alone, as history_scope "scene" is for a message.
func (rt *Routes) keepCache(w http.ResponseWriter, r *http.Request) error {
	f, ok := httpapi.BodyFields(r)
	if !ok {
		return httpapi.BadRequest(w, "Required fields: to_agent, scene_id, tools_offered")
	}
	from, done, err := httpapi.Identity(w, r, f, "from_agent", "from_agent does not match authenticated agent")
	if done || err != nil {
		return err
	}
	if from != simEngine {
		httpapi.WriteError(w, http.StatusForbidden, "FORBIDDEN", "keep-cache is only supported for sim engine chat")
		return nil
	}
	to, err := httpapi.AgentField(f, "to_agent")
	if err != nil {
		return err
	}
	if to == "" {
		return httpapi.BadRequest(w, "Required field: to_agent")
	}
	sceneID, isString := f.String("scene_id")
	if !isString || !uuidPattern.MatchString(sceneID) {
		return httpapi.BadRequest(w, "scene_id must be a UUID string")
	}
	tools := f.Raw("tools_offered")
	if list, isArray := elements(tools); !isArray || len(list) == 0 {
		return httpapi.BadRequest(w, "tools_offered must be a non-empty array")
	}
	scope := "scene"
	in := DirectChat{VirtualAgent: to, FromAgent: from, SceneID: &sceneID, HistoryScope: &scope, ToolsOffered: tools}
	if in.StableContext, done = contextField(w, f, "stable_context", from); done {
		return nil
	}
	var msg string
	if in.SimActorID, msg = trimmedOptional(f, "sim_actor_id", 100, false, "sim_actor_id must be a string up to 100 chars"); msg != "" {
		return httpapi.BadRequest(w, msg)
	}
	if in.SimActorName, msg = trimmedOptional(f, "sim_actor_name", 100, false, "sim_actor_name must be a string up to 100 chars"); msg != "" {
		return httpapi.BadRequest(w, msg)
	}
	// The call goes on if the engine hangs up: it may be paid for by then, and
	// its cost must be recorded.
	kept, err := rt.Service.KeepCache(context.WithoutCancel(r.Context()), in)
	if err != nil {
		// An error with a status of its own, such as an unknown agent.
		var refused *apierr.Error
		if errors.As(err, &refused) {
			return err
		}
		writeReplyError(w, err)
		return nil
	}
	return httpapi.WriteJSON(w, http.StatusOK, kept)
}
