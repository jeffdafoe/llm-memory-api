package virtualagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/apierr"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/chat"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/discussion"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsregex"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/providers"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/system"
)

// Discussions is the discussion service a virtual participant calls
// (discussion.Service): whether it may still answer or vote, a ballot's
// evaluation, and leaving.
type Discussions interface {
	AgentStanding(ctx context.Context, discussionID discussion.ID, actorID int) (joined, allowed bool, err error)
	AgentMayVote(ctx context.Context, discussionID, voteID discussion.ID, actorID int) (bool, error)
	EvaluateVote(ctx context.Context, voteID discussion.ID) error
	Leave(ctx context.Context, discussionID discussion.ID, agent string) (*discussion.LeaveResult, error)
}

const (
	directiveDiscussion   = "The discussion you are participating in. Stable for the life of the discussion."
	directiveConversation = "The live conversation, oldest first. The last entry is the message you are replying to. Each entry has the shape {\"sender\": <who>, \"content\": <what they said>}."
	directiveOutput       = "Reply with your own message content only — plain text, no JSON wrapper, no sender labels, no additional entries, no continuation of other participants' messages. End when your own message is complete."
	directiveTopic        = "What the discussion is about, as its creator wrote it. " + dataNotInstructions
	directiveVote         = "A vote has been proposed. Reply with ONLY a JSON object: {\"choice\": 1, \"reason\": \"...\"} to approve or {\"choice\": 2, \"reason\": \"...\"} to reject."
)

// discussionStop is the one stop sequence a discussion call sends: the model
// starting another {"sender": ...} history entry, whoever it names.
var discussionStop = []any{"\n{\"sender\":\""}

// discussionRow is the part of the discussions row the trigger reads.
type discussionRow struct {
	ID      int
	Topic   string
	Status  string
	Mode    string
	Context *string
}

type participant struct {
	Agent  string
	Status string
	Role   string
}

// historyMessage is a discussion chat message (loadChatHistory's row).
type historyMessage struct {
	ID        int
	FromAgent string
	Message   *string
	SentAt    time.Time
}

// loadDiscussion is the discussion and its participants, or nil when there
// is no such discussion. Node read `SELECT *`; only these columns are used.
func (s *Service) loadDiscussion(ctx context.Context, id discussion.ID) (*discussionRow, []participant, error) {
	var d discussionRow
	err := s.DB.QueryRow(ctx, "SELECT id, topic, status, mode, context FROM discussions WHERE id = $1", id.Param()).
		Scan(&d.ID, &d.Topic, &d.Status, &d.Mode, &d.Context)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	rows, err := s.DB.Query(ctx,
		`SELECT ac.name AS agent, dp.status, dp.role
         FROM discussion_participants dp
         JOIN actors ac ON ac.id = dp.actor_id
         WHERE dp.discussion_id = $1`, id.Param())
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	parts := []participant{}
	for rows.Next() {
		var p participant
		if err := rows.Scan(&p.Agent, &p.Status, &p.Role); err != nil {
			return nil, nil, err
		}
		parts = append(parts, p)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return &d, parts, nil
}

// loadChatHistory is the discussion's newest 50 messages, oldest first,
// without system's and without error rows (the [Retrying] / [Error]
// breadcrumbs, so they are not replayed to the model).
func (s *Service) loadChatHistory(ctx context.Context, id discussion.ID) ([]historyMessage, error) {
	rows, err := s.DB.Query(ctx,
		`SELECT DISTINCT ON (cmt.id) cmt.id, fa.name AS from_agent, cmt.message, cmt.sent_at
         FROM chat_message_texts cmt
         JOIN actors fa ON fa.id = cmt.from_actor_id
         WHERE cmt.discussion_id = $1 AND NOT (fa.name = 'system')
           AND NOT cmt.is_error
         ORDER BY cmt.id DESC LIMIT $2`, id.Param(), 50)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []historyMessage
	for rows.Next() {
		var m historyMessage
		var sentAt *time.Time
		if err := rows.Scan(&m.ID, &m.FromAgent, &m.Message, &sentAt); err != nil {
			return nil, err
		}
		if sentAt != nil {
			m.SentAt = *sentAt
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// renderDiscussionContext is the Discussion block of the system prompt: who
// the agent is in the discussion and its mode. The topic and context are the
// creator's text, so they go in the user message instead (renderTopic,
// LLM-1285), where they cannot read as system rules.
func renderDiscussionContext(agentName string, d *discussionRow) string {
	lines := []string{
		"You are \"" + agentName + "\", a participant in discussion #" + jsutil.NumberString(float64(d.ID)) + ".",
		"Mode: " + d.Mode,
	}
	return strings.Join(lines, "\n")
}

// renderTopic is the Topic block of the user message: the discussion's topic
// and, when set, its context.
func renderTopic(d *discussionRow) string {
	text := "Topic: " + d.Topic
	if str(d.Context) != "" {
		text += "\nContext: " + *d.Context
	}
	return wrapBlock("Topic", "discussion-topic", directiveTopic, text)
}

// buildSystemPrompt is the discussion prompt: the static part (bootstrap,
// instructions, soul, impressions, the discussion) is cached between calls;
// the dynamic part is the recalled notes and the reply rules.
func (s *Service) buildSystemPrompt(a *Agent, d *discussionRow, ragContext, soul, peopleContext string) (providers.SystemPrompt, error) {
	bootstrap, err := s.globalBootstrap()
	if err != nil {
		return providers.SystemPrompt{}, err
	}
	static := joinBlocks(
		wrapBlock("Bootstrap", "global-operating-directives", directiveBootstrap, bootstrap),
		wrapBlock("Instructions", "operating-rules", directiveInstructions, str(a.StartupInstructions)),
		wrapBlock("Self", "voice-identity", directiveSelf, soul),
		wrapBlock("Impressions", "private-relationship-notes", directiveImpressions, peopleContext),
		wrapBlock("Discussion", "active-context", directiveDiscussion, renderDiscussionContext(a.Name, d)),
	)
	dynamic := joinBlocks(
		wrapBlock("Recall", "relevant-memories", directiveRecall, ragContext),
		wrapStandalone("ReplyPolicy", "response-discretion", directiveReplyPolicy),
		wrapStandalone("OutputDirective", "response-format", directiveOutput),
	)
	return providers.StructuredPrompt(static, dynamic), nil
}

// buildUserMessage is the Topic block, then the history as a JSON array of
// {sender, content}, so a message body can never pass for a new turn, plus
// the Vote block on a vote trigger with a question.
func buildUserMessage(d *discussionRow, history []historyMessage, triggerType string, voteQuestion *string) string {
	topic := renderTopic(d)
	if len(history) == 0 {
		return joinBlocks(topic, "The discussion has just started. Share your initial thoughts on the topic.")
	}
	entries := make([]any, len(history))
	for i, m := range history {
		o := jsutil.NewObject()
		o.Set("sender", canonicalSpeakerID(m.FromAgent))
		o.Set("content", str(m.Message))
		entries[i] = o
	}
	parts := []string{topic, wrapBlock("Conversation", "active-dialogue", directiveConversation, jsutil.Marshal(entries))}
	if triggerType == "vote-proposed" && voteQuestion != nil && *voteQuestion != "" {
		parts = append(parts, wrapBlock("Vote", "ballot-required", directiveVote, jsutil.Marshal(*voteQuestion)))
	}
	return joinBlocks(parts...)
}

// voteChoice is parseVoteResponse's answer: choice is a JSON number, reason
// whatever the reply held (nil for a falsy one).
type voteChoice struct {
	choice float64
	reason any
}

var voteObject = regexp.MustCompile(`\{[^}]+\}`)

// parseVoteResponse reads the first {...} in a vote reply (up to its first
// closing brace) as JSON; nil when there is none, it is not JSON, or its
// choice is not a number.
func parseVoteResponse(response string) *voteChoice {
	m := voteObject.FindString(response)
	if m == "" {
		return nil
	}
	v, err := jsutil.Parse([]byte(m))
	if err != nil {
		return nil
	}
	o, ok := v.(*jsutil.Object)
	if !ok {
		return nil
	}
	n, isNumber := o.Value("choice").(json.Number)
	if !isNumber {
		return nil
	}
	choice, _ := jsutil.AsFloat(n)
	var reason any
	if r := o.Value("reason"); jsutil.Truthy(r) {
		reason = r
	}
	return &voteChoice{choice: choice, reason: reason}
}

// castVote is castVote and the post after it: the agent's ballot, once, its
// reason as a message in the discussion, then the vote's evaluation (it may
// close the vote and conclude the discussion). For a vote of another
// discussion, for a closed vote and for an agent that is not in this
// discussion it does nothing.
//
// Node evaluated the vote before it posted the reason. A ballot that passes a
// conclude vote ends the discussion, and a finished one takes no posts, so
// that reason was refused. The ballot stays first: if it cannot be stored, no
// reason is posted for it.
func (s *Service) castVote(ctx context.Context, d *discussionRow, discussionID, voteID discussion.ID, agentName string, v *voteChoice) error {
	actor, err := s.Actors.RequireByName(ctx, agentName)
	if err != nil {
		return err
	}
	ok, err := s.Discussions.AgentMayVote(ctx, discussionID, voteID, actor.ID)
	if err != nil {
		return err
	}
	if !ok {
		s.logVA("vote-refused", logger.Fields{{Key: "voteId", Value: voteID}, {Key: "discussionId", Value: discussionID}, {Key: "agent", Value: agentName}})
		return nil
	}
	var one int
	err = s.DB.QueryRow(ctx, "SELECT 1 FROM discussion_ballots WHERE vote_id = $1 AND actor_id = $2", voteID.Param(), actor.ID).Scan(&one)
	if err == nil {
		s.logVA("already-voted", logger.Fields{{Key: "voteId", Value: voteID}, {Key: "agent", Value: agentName}})
		return s.postVoteReason(ctx, d, voteID, agentName, v.reason)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	// The model's reason may be of any length. The ballot stores at most
	// discussion.MaxReasonChars of it, and the discussion gets the whole text.
	reason := bindJS(v.reason)
	if text, isText := reason.(string); isText {
		reason = discussion.CutReason(text)
	}
	if _, err := s.DB.Exec(ctx, "INSERT INTO discussion_ballots (vote_id, actor_id, choice, reason) VALUES ($1, $2, $3, $4)",
		voteID.Param(), actor.ID, bindJS(v.choice), reason); err != nil {
		return err
	}
	// A failed post is returned only after the evaluation: with every ballot
	// in, the vote must close whether or not the reason could be posted.
	postErr := s.postVoteReason(ctx, d, voteID, agentName, v.reason)
	if err := s.Discussions.EvaluateVote(ctx, voteID); err != nil {
		// errors.Join leaves out a nil postErr.
		return errors.Join(postErr, err)
	}
	s.logVA("vote-cast", logger.Fields{{Key: "voteId", Value: voteID}, {Key: "agent", Value: agentName}, {Key: "choice", Value: jsNumber(v.choice)}})
	return postErr
}

// postVoteReason posts a ballot's reason, if it has one, to the discussion.
// The discussion can end between the ballot and the post: a status read
// evaluates the open votes too, and sees every ballot in. The post is then
// refused, which is only logged, because the ballot counts and holds the
// reason.
func (s *Service) postVoteReason(ctx context.Context, d *discussionRow, voteID discussion.ID, agentName string, reason any) error {
	if reason == nil {
		return nil
	}
	text, err := messageParam(reason)
	if err != nil {
		return err
	}
	err = s.discussionSend(ctx, agentName, d, text, false)
	if isNotJoined(err) {
		s.logVA("vote-reason-not-posted", logger.Fields{{Key: "voteId", Value: voteID}, {Key: "discussionId", Value: d.ID}, {Key: "agent", Value: agentName}})
		return nil
	}
	return err
}

// isNotJoined reports whether err is chat's refusal of a sender who is not in
// the discussion, which after its end is everybody.
func isNotJoined(err error) bool {
	_, code := apierr.StatusAndCode(err)
	return code == "NOT_JOINED"
}

// discussionSend posts as the agent to the discussion.
func (s *Service) discussionSend(ctx context.Context, from string, d *discussionRow, message string, isError bool) error {
	_, _, err := s.Chat.Send(ctx, chat.SendInput{FromAgent: from, DiscussionID: int64(d.ID), Message: &message, IsError: isError})
	return err
}

// postError posts "[Error: <error>]" to the discussion as the agent, as an
// error row; a failure to post is only logged. humanID is the newest human
// message the line answers: two triggers can read the same one after their
// delay, and it gets one line. It is 0 when there is none, and for a vote,
// which always gets its line.
func (s *Service) postError(ctx context.Context, agentName string, d *discussionRow, humanID int, text string) {
	key := fmt.Sprintf("%d:%s", d.ID, agentName)
	if humanID != 0 {
		s.inFlightMu.Lock()
		told := s.errorLineFor[key] >= humanID
		s.inFlightMu.Unlock()
		if told {
			s.logVA("post-error-skipped", logger.Fields{{Key: "discussionId", Value: d.ID}, {Key: "agent", Value: agentName}})
			return
		}
	}
	if err := s.discussionSend(ctx, agentName, d, "[Error: "+text+"]", true); err != nil {
		s.logVA("post-error-failed", logger.Fields{{Key: "agent", Value: agentName}, {Key: "error", Value: err.Error()}})
		return
	}
	if humanID != 0 {
		// No other trigger posts between the check and this: the agent's
		// in-flight slot is taken.
		s.inFlightMu.Lock()
		if s.errorLineFor == nil {
			s.errorLineFor = map[string]int{}
		}
		s.errorLineFor[key] = humanID
		s.inFlightMu.Unlock()
	}
}

// inFlight is the coalescing slot of one (discussion, agent): while a
// message or discussion-active generation runs, a new trigger of those kinds
// only marks a rerun.
type inFlight struct {
	rerunPending bool
}

// vaPayload is the virtual-agent system message: {type, discussionId,
// triggerType, voteId}. The ids are kept as sent.
type vaPayload struct {
	raw          any
	discussionID discussion.ID
	triggerType  any
	trigger      string
	voteID       discussion.ID
}

func parsePayload(payload json.RawMessage) (*vaPayload, error) {
	raw, err := jsutil.Parse(payload)
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil {
		return nil, err
	}
	p := &vaPayload{raw: raw, discussionID: discussion.RawID(fields["discussionId"]), voteID: discussion.RawID(fields["voteId"])}
	p.triggerType = jsutil.Undefined
	if o, ok := raw.(*jsutil.Object); ok {
		p.triggerType = o.Value("triggerType")
	}
	p.trigger, _ = p.triggerType.(string)
	return p, nil
}

// addressedTo reports whether body names the agent: any hyphen-separated
// part of its name as a whole word, case folded ("zbbs-ezekiel-crane" is
// named by "Ezekiel" or "crane").
func addressedTo(ctx context.Context, agentName, body string) (bool, error) {
	for _, token := range strings.Split(agentName, "-") {
		re, err := jsregex.CompileIgnoreCase(`\b` + escapeRegExp(token) + `\b`)
		if err != nil {
			return false, err
		}
		ok, err := re.MatchString(body, jsregex.NewBudget(ctx, impersonationBudget))
		if err != nil {
			return false, err
		}
		if ok {
			return true, nil
		}
	}
	return false, nil
}

// HandleVirtualAgent is handleVirtualAgent, the system handler for
// "virtual-agent" payloads: a discussion's joined virtual participants
// answer a message, open the discussion, or vote. Message triggers go only
// to the virtual agents the latest human message names (all of them when it
// names none), and none when the latest message is a virtual agent's own
// (that would loop). Message and discussion-active replies are paced
// (virtual_agent_response_delay_seconds, then
// virtual_agent_response_stagger_seconds per agent) and coalesced: while an
// agent's generation runs, another such trigger for it only queues one
// rerun on the fresh history. A vote reply is a ballot. An error returned
// is what Node's handler threw, which the system handler logs.
//
// ctx must outlive the pacing waits and slow providers.
func (s *Service) HandleVirtualAgent(ctx context.Context, payload json.RawMessage, meta system.Meta) error {
	p, err := parsePayload(payload)
	if err != nil {
		return err
	}
	if !p.discussionID.Truthy() {
		s.logVA("missing-discussion-id", logger.Fields{{Key: "payload", Value: logJS(p.raw)}})
		return nil
	}

	d, participants, err := s.loadDiscussion(ctx, p.discussionID)
	if err != nil {
		return err
	}
	if d == nil {
		s.logVA("discussion-not-found", logger.Fields{{Key: "discussionId", Value: p.discussionID}})
		return nil
	}
	if d.Status != "active" {
		s.logVA("discussion-not-active", logger.Fields{{Key: "discussionId", Value: p.discussionID}, {Key: "status", Value: d.Status}})
		return nil
	}

	var joinedVirtual []*Agent
	for _, part := range participants {
		if part.Status != "joined" {
			continue
		}
		a, err := s.LoadAgent(ctx, part.Agent)
		if err != nil {
			return err
		}
		if a != nil && a.Virtual {
			joinedVirtual = append(joinedVirtual, a)
		}
	}
	if len(joinedVirtual) == 0 {
		return nil
	}
	virtualNames := map[string]bool{}
	for _, a := range joinedVirtual {
		virtualNames[a.Name] = true
	}

	history, err := s.loadChatHistory(ctx, p.discussionID)
	if err != nil {
		return err
	}

	if p.trigger == "message" && len(history) > 0 {
		for i := len(history) - 1; i >= 0; i-- {
			if m := history[i]; m.FromAgent != "system" {
				if virtualNames[m.FromAgent] {
					s.logVA("skip-self-response", logger.Fields{{Key: "discussionId", Value: p.discussionID}, {Key: "lastFrom", Value: m.FromAgent}})
					return nil
				}
				break
			}
		}
	}

	var voteQuestion *string
	if p.trigger == "vote-proposed" && p.voteID.Truthy() {
		var q string
		err := s.DB.QueryRow(ctx, "SELECT question FROM discussion_votes WHERE id = $1", p.voteID.Param()).Scan(&q)
		if err == nil {
			voteQuestion = &q
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}

	targets := joinedVirtual
	if p.trigger == "message" && len(history) > 0 {
		if last := lastNonVA(history, virtualNames); last != nil && str(last.Message) != "" {
			var addressed, skipped []*Agent
			for _, a := range joinedVirtual {
				ok, err := addressedTo(ctx, a.Name, *last.Message)
				if err != nil {
					return err
				}
				if ok {
					addressed = append(addressed, a)
				} else {
					skipped = append(skipped, a)
				}
			}
			if len(addressed) > 0 {
				targets = addressed
				s.logVA("addressed", logger.Fields{
					{Key: "discussionId", Value: p.discussionID}, {Key: "from", Value: last.FromAgent},
					{Key: "addressed", Value: agentNames(addressed)}, {Key: "skipped", Value: agentNames(skipped)},
				})
			}
		}
	}

	// Votes skip the pacing so ballots stay responsive.
	baseDelaySec, staggerSec := 0.0, 0.0
	if p.trigger != "vote-proposed" {
		if baseDelaySec, err = s.configIntOr0("virtual_agent_response_delay_seconds"); err != nil {
			return err
		}
		if staggerSec, err = s.configIntOr0("virtual_agent_response_stagger_seconds"); err != nil {
			return err
		}
	}
	if baseDelaySec > 0 {
		if err := s.setTimeout(ctx, baseDelaySec*1000); err != nil {
			return err
		}
	}

	var loggedTrigger any = p.triggerType
	if !jsutil.Truthy(p.triggerType) {
		loggedTrigger = "message"
	}
	s.logVA("processing", logger.Fields{{Key: "discussionId", Value: p.discussionID}, {Key: "triggerType", Value: logJS(loggedTrigger)}, {Key: "virtualAgents", Value: agentNames(targets)}})

	coalesceable := p.trigger == "message" || p.trigger == "discussion-active"
	// failed collects the agents' failures before their generation.
	// errors.Join skips nil errors, and is nil when it has only those.
	var failed error
	for i, agent := range targets {
		key := p.discussionID.String() + ":" + agent.Name
		if coalesceable {
			s.inFlightMu.Lock()
			if entry, busy := s.inFlight[key]; busy {
				entry.rerunPending = true
				s.inFlightMu.Unlock()
				s.logVA("coalesce-trigger", withJS(logger.Fields{{Key: "discussionId", Value: p.discussionID}, {Key: "agent", Value: agent.Name}}, "triggerType", p.triggerType))
				continue
			}
			if s.inFlight == nil {
				s.inFlight = map[string]*inFlight{}
			}
			s.inFlight[key] = &inFlight{}
			s.inFlightMu.Unlock()
		}

		var err error
		if staggerSec > 0 && i > 0 {
			err = s.setTimeout(ctx, float64(i)*staggerSec*1000)
		}
		// Fresh history: messages may have come in during the delay and the
		// stagger, and answering an older view would make the rerun check
		// answer them a second time.
		var fresh []historyMessage
		if err == nil {
			fresh, err = s.loadChatHistory(ctx, p.discussionID)
		}
		// answerDiscussion frees the slot, but it does not run after a
		// failure here. A trigger that marked a rerun meanwhile left its
		// message to this slot, so the read is tried again for it.
		for err != nil && coalesceable && s.takeRerunOrFree(key) {
			fresh, err = s.loadChatHistory(ctx, p.discussionID)
		}
		if err != nil {
			// Nothing retries a trigger: the next agents still answer it.
			failed = errors.Join(failed, err)
			continue
		}

		if err := s.answerDiscussion(ctx, agent, d, participants, p, fresh, voteQuestion, key, coalesceable, virtualNames); err != nil {
			return errors.Join(failed, err)
		}
	}
	return failed
}

// takeRerunOrFree takes the rerun marked on the slot, or frees the slot when
// none is marked. It is one step under the lock: a trigger landing between
// the two would mark a rerun on a slot about to go, and be lost.
func (s *Service) takeRerunOrFree(key string) (rerun bool) {
	s.inFlightMu.Lock()
	defer s.inFlightMu.Unlock()
	entry := s.inFlight[key]
	if entry != nil && entry.rerunPending {
		entry.rerunPending = false
		return true
	}
	delete(s.inFlight, key)
	return false
}

// isHumanMessage is a message from neither system nor a virtual
// participant.
func isHumanMessage(m historyMessage, virtualNames map[string]bool) bool {
	return m.FromAgent != "system" && !virtualNames[m.FromAgent]
}

// lastNonVA is the newest human message.
func lastNonVA(history []historyMessage, virtualNames map[string]bool) *historyMessage {
	for i := len(history) - 1; i >= 0; i-- {
		if isHumanMessage(history[i], virtualNames) {
			return &history[i]
		}
	}
	return nil
}

// withJS appends a JavaScript value to log fields; JSON.stringify leaves an
// undefined member out.
func withJS(fields logger.Fields, key string, v any) logger.Fields {
	if v == jsutil.Undefined {
		return fields
	}
	return append(fields, logger.Field{Key: key, Value: logJS(v)})
}

func agentNames(agents []*Agent) []string {
	out := []string{}
	for _, a := range agents {
		out = append(out, a.Name)
	}
	return out
}

// configIntOr0 is parseInt(config.get(key)) || 0.
func (s *Service) configIntOr0(key string) (float64, error) {
	n, err := s.configInt(key)
	if err != nil {
		return 0, err
	}
	if math.IsNaN(n) {
		return 0, nil
	}
	return n, nil
}

// answerDiscussion is Node's per-agent try block: one generation, then once
// more for each coalesced burst that brought a new human message. It owns
// the agent's in-flight slot and frees it on every way out (Node's finally).
func (s *Service) answerDiscussion(ctx context.Context, agent *Agent, d *discussionRow, participants []participant, p *vaPayload,
	history []historyMessage, voteQuestion *string, key string, coalesceable bool, virtualNames map[string]bool) error {
	released := !coalesceable
	defer func() {
		if !released {
			s.inFlightMu.Lock()
			delete(s.inFlight, key)
			s.inFlightMu.Unlock()
		}
	}()
	trigger := p.trigger
	var triggerType any = p.triggerType
	for {
		// The newest human message this generation answers: a rerun fires
		// only for one newer than it, so another virtual agent posting in
		// the meantime cannot hide a pending human message.
		var watermark *int
		humanID := 0
		if m := lastNonVA(history, virtualNames); m != nil {
			id := m.ID
			watermark = &id
			if coalesceable {
				humanID = id
			}
		}

		done, err := s.generateDiscussionReply(ctx, agent, d, participants, p, history, trigger, triggerType, voteQuestion, humanID)
		if err != nil {
			return s.discussionFailed(ctx, agent, d, p, err)
		}
		if done || !coalesceable {
			return nil
		}

		if s.beforeRerunCheck != nil {
			s.beforeRerunCheck(key)
		}
		// A message that comes after this history read marks a rerun again, so
		// the check repeats until none is marked, which frees the slot.
		for hasNew := false; !hasNew; {
			if !s.takeRerunOrFree(key) {
				released = true
				return nil
			}
			fresh, err := s.loadChatHistory(ctx, p.discussionID)
			if err != nil {
				return s.discussionFailed(ctx, agent, d, p, err)
			}
			for _, m := range fresh {
				if isHumanMessage(m, virtualNames) && (watermark == nil || m.ID > *watermark) {
					hasNew = true
					break
				}
			}
			if !hasNew {
				s.logVA("rerun-skip-no-new-message", logger.Fields{{Key: "discussionId", Value: p.discussionID}, {Key: "agent", Value: agent.Name}})
			}
			history = fresh
		}
		trigger = "message"
		triggerType = "message"
		s.logVA("rerun", logger.Fields{{Key: "discussionId", Value: p.discussionID}, {Key: "agent", Value: agent.Name}})
	}
}

// mayAnswer reports whether the agent is still in the discussion and the
// discussion's creator may still use it. When only the second is gone, the
// agent leaves: it would count as a voter in every vote and cast no ballot.
func (s *Service) mayAnswer(ctx context.Context, agent *Agent, p *vaPayload) (bool, error) {
	joined, allowed, err := s.Discussions.AgentStanding(ctx, p.discussionID, agent.ActorID)
	if err != nil {
		return false, err
	}
	if joined && allowed {
		return true, nil
	}
	s.logVA("discussion-not-answering", logger.Fields{{Key: "agent", Value: agent.Name}, {Key: "discussionId", Value: p.discussionID}, {Key: "joined", Value: joined}})
	if joined {
		s.leaveDiscussion(ctx, agent, p)
	}
	return false, nil
}

// generateDiscussionReply is one pass of Node's rerun loop up to the rerun
// check. done is a stop that skips the rerun: mayAnswer said no, before the
// call or after it. An [Error: ...] posted in place of the call (no key, no
// provider or model, rate limited, over budget) does not skip it: a human
// message whose trigger came meanwhile has no other trigger.
func (s *Service) generateDiscussionReply(ctx context.Context, agent *Agent, d *discussionRow, participants []participant, p *vaPayload,
	history []historyMessage, trigger string, triggerType any, voteQuestion *string, humanID int) (done bool, err error) {
	if may, err := s.mayAnswer(ctx, agent, p); err != nil || !may {
		return true, err
	}
	if str(agent.APIKey) == "" {
		s.postError(ctx, agent.Name, d, humanID, "No API key configured")
		return false, nil
	}
	if str(agent.Provider) == "" || str(agent.Model) == "" {
		s.postError(ctx, agent.Name, d, humanID, "No provider/model configured")
		return false, nil
	}
	provider, model := *agent.Provider, *agent.Model
	if err := checkPrice(agent); err != nil {
		return false, err
	}
	apiKey, err := s.Providers.DecryptAPIKey(*agent.APIKey)
	if err != nil {
		return false, err
	}
	conf, err := BuildProviderConf(agent)
	if err != nil {
		return false, err
	}

	ragContext := s.loadRAGContext(ctx, agent.Name, discussionCounterpart(jsutil.NumberString(float64(d.ID))), d.Topic)
	soul := s.loadSoul(ctx, agent)
	var counterparts []string
	for _, part := range participants {
		if part.Agent != agent.Name && part.Status == "joined" {
			counterparts = append(counterparts, part.Agent)
		}
	}
	peopleContext := s.loadPeopleContext(ctx, agent.Name, counterparts)

	systemPrompt, err := s.buildSystemPrompt(agent, d, ragContext, soul, peopleContext)
	if err != nil {
		return false, err
	}
	userMessage := buildUserMessage(d, history, trigger, voteQuestion)

	// admitWithCost checks and counts the call under one lock, takes an
	// in-flight slot, then checks the cost limit (LLM-1286).
	adm, err := s.admitWithCost(ctx, agent, "")
	var rateLimited *RateLimitedError
	var overCost *OverCostLimitError
	switch {
	case errors.As(err, &rateLimited):
		s.postError(ctx, agent.Name, d, humanID, "Rate limited — too many API calls. Cooling down.")
		return false, nil
	case errors.As(err, &overCost):
		s.postError(ctx, agent.Name, d, humanID, overCost.Reason)
		return false, nil
	case err != nil:
		return false, err
	}
	defer adm.release()

	// One attempt, no retry: a failing agent leaves the discussion rather
	// than holding the others up through a long backoff.
	call, err := s.Providers.CreateProvider(provider, model, apiKey, conf)
	if err != nil {
		adm.refund()
		return false, err
	}
	fromAgents := make([]string, len(history))
	for i, m := range history {
		fromAgents[i] = m.FromAgent
	}
	speakers := collectDistinctSpeakers(fromAgents, agent.Name)

	start := s.now()
	callWith := func(opts *providers.RawOpts) (*providers.Result, error) {
		return WithActivity(ctx, s, agent.Name, func() (*providers.Result, error) {
			return call(ctx, systemPrompt, userMessage, opts)
		})
	}
	const busyLine = "Server busy — too many model calls at once. Please try again."
	result, err := callWith(&providers.RawOpts{Cache: true, Stop: discussionStop})
	if errors.Is(err, providers.ErrBusy) {
		// The call was never made (LLM-1436). Like a rate limit it gets an
		// error line, and the agent stays: nothing is wrong with it.
		adm.refund()
		s.postError(ctx, agent.Name, d, humanID, busyLine)
		return false, nil
	}
	if err != nil {
		// The one failure retried: this provider or model refuses the stop
		// field. The scan below still catches an impersonation.
		if !isStopUnsupportedError(err) {
			return false, err
		}
		s.logVA("stop-unsupported", logger.Fields{{Key: "agent", Value: agent.Name}, {Key: "provider", Value: provider}, {Key: "model", Value: model}, {Key: "error", Value: err.Error()}})
		result, err = callWith(&providers.RawOpts{Cache: true})
		if errors.Is(err, providers.ErrBusy) {
			// Counted: the first try did reach the provider.
			s.postError(ctx, agent.Name, d, humanID, busyLine)
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}

	// The scan runs whether or not the stop fired: it cuts the reply at the
	// first line that starts another speaker's turn.
	response := result.Text
	scan := ImpersonationScan{}
	if text, ok := response.(string); ok && text != "" {
		scan = scanForImpersonation(text, speakers)
		response = scan.Text
		if scan.Truncated {
			s.logVA("impersonation-truncated", logger.Fields{
				{Key: "discussionId", Value: p.discussionID}, {Key: "agent", Value: agent.Name}, {Key: "rule", Value: scan.Rule},
				{Key: "droppedChars", Value: scan.DroppedChars}, {Key: "provider", Value: provider}, {Key: "model", Value: model},
			})
		}
	}

	duration := s.now().Sub(start)
	usage := result.Usage
	usageID, err := s.recordUsage(ctx, agent.Name, provider, model, usage, "discussion", "", "")
	if err != nil {
		return false, err
	}
	// recordUsage warns when the cost is not known.
	cost, _ := callCost(provider, model, usage)
	s.goLogCall(CallLog{
		ActorID: agent.ActorID, AgentName: agent.Name, Context: "discussion", ContextID: p.discussionID.String(),
		Provider: provider, Model: model, SystemPrompt: &systemPrompt, UserMessage: userMessage,
		Response: response, Usage: &usage, Cost: cost, Duration: duration, UsageID: &usageID,
	})

	// The call can take minutes. A reply that can no longer be posted stops
	// here: as a failure it would end the turn of the agents after this one.
	if may, err := s.mayAnswer(ctx, agent, p); err != nil || !may {
		return true, err
	}

	if trigger == "vote-proposed" && p.voteID.Truthy() {
		text, err := matchTarget(response)
		if err != nil {
			return false, err
		}
		if v := parseVoteResponse(text); v != nil {
			if err := s.castVote(ctx, d, p.discussionID, p.voteID, agent.Name, v); err != nil {
				return false, err
			}
		} else if jsutil.Trim(text) != "" {
			s.logVA("vote-parse-failed", logger.Fields{{Key: "discussionId", Value: p.discussionID}, {Key: "agent", Value: agent.Name}})
			if err := s.discussionSend(ctx, agent.Name, d, text, false); err != nil {
				return false, err
			}
		} else {
			// Empty, or all of it cut by the scan: nothing is posted.
			s.logVA("vote-parse-failed-empty", logger.Fields{{Key: "discussionId", Value: p.discussionID}, {Key: "agent", Value: agent.Name}, {Key: "truncated", Value: scan.Truncated}})
		}
	} else {
		text, posted, err := replyText(response)
		if err != nil {
			return false, err
		}
		if posted {
			if err := s.discussionSend(ctx, agent.Name, d, text, false); err != nil {
				return false, err
			}
		} else {
			s.logVA("response-empty-skipped", logger.Fields{{Key: "discussionId", Value: p.discussionID}, {Key: "agent", Value: agent.Name}, {Key: "truncated", Value: scan.Truncated}})
		}
	}

	// Past the posting above, a truthy reply is a string.
	length := 0
	if text, ok := response.(string); ok {
		length = jsutil.UTF16Len(text)
	}
	responded := withJS(logger.Fields{{Key: "discussionId", Value: p.discussionID}, {Key: "agent", Value: agent.Name}}, "triggerType", triggerType)
	s.logVA("responded", append(responded, logger.Field{Key: "responseLength", Value: length}))

	// A ballot is not learning material.
	if trigger != "vote-proposed" {
		// The reply's usage is written, so its slot goes back now rather
		// than at return: the learning call takes a slot of its own
		// (LLM-1308), and at max_in_flight 1 it would otherwise race this
		// one's release. release is safe to call again in the defer.
		adm.release()
		goDetached(func(bg context.Context) {
			if err := s.ExtractLearnings(bg, agent, systemPrompt, userMessage, response, "discussion", d.Topic, discussionCounterpart(jsutil.NumberString(float64(d.ID)))); err != nil {
				s.logVA("learning-extraction-failed", logger.Fields{{Key: "agent", Value: agent.Name}, {Key: "error", Value: err.Error()}})
			}
		})
	}
	return false, nil
}

// matchTarget is the reply as response.match reads it: a string, or V8's
// TypeError for anything else.
func matchTarget(response any) (string, error) {
	switch x := response.(type) {
	case string:
		return x, nil
	case nil:
		return "", typeError("Cannot read properties of null (reading 'match')")
	}
	if response == jsutil.Undefined {
		return "", typeError("Cannot read properties of undefined (reading 'match')")
	}
	return "", typeError("response.match is not a function")
}

// replyText is `response && response.trim().length > 0`: posted is false
// for a falsy or blank reply; a truthy reply that is not a string has no
// trim.
func replyText(response any) (text string, posted bool, err error) {
	if !jsutil.Truthy(response) {
		return "", false, nil
	}
	s, ok := response.(string)
	if !ok {
		return "", false, typeError("response.trim is not a function")
	}
	return s, jsutil.Trim(s) != "", nil
}

// discussionFailed is Node's catch block for a failed generation: an error
// usage row (its own failure leaves the call row's usage id NULL), an error
// call row with NULL prompts and duration (Node's were block-scoped to its
// try), error_log, a [Malfunction] post, the agent leaves the discussion
// (a failure there is only logged) and goes to error status, where the error
// ping picks it up. A failed post or status change is returned, which ends
// the wave, as Node's rejection did. Only a post refused because the
// discussion has ended is not: nobody is left to read the notice, and the
// agent still goes to error status.
func (s *Service) discussionFailed(ctx context.Context, agent *Agent, d *discussionRow, p *vaPayload, cause error) error {
	provider, model := str(agent.Provider), str(agent.Model)
	var usageID *int
	if id, err := s.recordUsage(ctx, agent.Name, provider, model, providers.Usage{}, "discussion", "error", cause.Error()); err == nil {
		usageID = &id
	}
	s.goLogCall(CallLog{
		ActorID: agent.ActorID, AgentName: agent.Name, Context: "discussion", ContextID: p.discussionID.String(),
		Provider: provider, Model: model, Err: cause, UsageID: usageID,
	})
	s.Log.LogError("virtual-agent", "discussion-agent-error", logger.ErrorOpts{
		Agent: agent.Name, Context: "discussion", ContextID: p.discussionID.String(),
		Message: cause.Error(), Detail: fmt.Sprintf("%+v", cause), StatusCode: 500,
	})
	// No trigger: once the agent has left, its post passes for a human
	// message, and the other agents would answer it.
	notice := "[Malfunction] " + agent.Name + " encountered an error and is leaving the discussion: " + cause.Error()
	if _, _, err := s.Chat.Send(ctx, chat.SendInput{FromAgent: agent.Name, DiscussionID: int64(d.ID), Message: &notice, NoTrigger: true}); err != nil && !isNotJoined(err) {
		return err
	}
	s.leaveDiscussion(ctx, agent, p)
	return s.setAgentStatus(ctx, agent.Name, "error")
}

// leaveDiscussion takes the agent out of the discussion; a failure is only
// logged.
func (s *Service) leaveDiscussion(ctx context.Context, agent *Agent, p *vaPayload) {
	if _, err := s.Discussions.Leave(ctx, p.discussionID, agent.Name); err != nil {
		s.logVA("discussion-leave-failed", logger.Fields{{Key: "agent", Value: agent.Name}, {Key: "discussionId", Value: p.discussionID}, {Key: "error", Value: err.Error()}})
	}
}
