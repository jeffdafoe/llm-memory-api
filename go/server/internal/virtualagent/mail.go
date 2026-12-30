package virtualagent

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/mail"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/providers"
)

// missingConfigParts names the settings a virtual agent lacks before it can
// call its provider, in Node's order; empty means it has all three.
func missingConfigParts(a *Agent) []string {
	var missing []string
	if str(a.APIKey) == "" {
		missing = append(missing, "API key")
	}
	if str(a.Provider) == "" {
		missing = append(missing, "provider")
	}
	if str(a.Model) == "" {
		missing = append(missing, "model")
	}
	return missing
}

// unanswerableNotice is the [Error] text a virtual agent sends back when it
// will not reply at all: the sender has no access to it ("no-access"), or it
// lacks the named settings.
func unanswerableNotice(agentName, reason string, missing []string) string {
	if reason == "no-access" {
		return "[Error] You do not have access to " + agentName + ", so it will not reply. " +
			"Its owner can grant access in the dashboard (Agents → " + agentName + " → Permissions)."
	}
	pronoun := "them"
	if len(missing) == 1 {
		pronoun = "it"
	}
	return "[Error] " + agentName + " cannot reply: it has no " + strings.Join(missing, ", ") + " set. " +
		"Its owner can add " + pronoun + " in the dashboard (Agents → " + agentName + ")."
}

// UnanswerableNotice is unanswerableNotice, for mail and chat.
func (s *Service) UnanswerableNotice(agentName, reason string, missing []string) string {
	return unanswerableNotice(agentName, reason, missing)
}

// formatDuration is formatDuration: "45 seconds", "5 minutes", "1 hour(s)
// 10 minutes". Minutes round up.
func formatDuration(totalSeconds float64) string {
	if totalSeconds < 60 {
		return jsutil.NumberString(totalSeconds) + " seconds"
	}
	hours := math.Floor(totalSeconds / 3600)
	minutes := math.Ceil(math.Mod(totalSeconds, 3600) / 60)
	switch {
	case hours > 0 && minutes > 0:
		return jsutil.NumberString(hours) + " hour(s) " + jsutil.NumberString(minutes) + " minutes"
	case hours > 0:
		return jsutil.NumberString(hours) + " hour(s)"
	}
	return jsutil.NumberString(minutes) + " minutes"
}

// replySubject is the subject with "Re: " in front, unless it has it.
func replySubject(subject string) string {
	if strings.HasPrefix(subject, "Re: ") {
		return subject
	}
	return "Re: " + subject
}

// buildMailSystemPrompt is the mail prompt, in the typed blocks of the chat
// prompts (LLM-1285), so the soul, the impressions of the sender and the
// recalled notes are framed as data under the bootstrap and the agent's
// instructions. The static part is the global bootstrap, the agent's
// instructions, its soul, its impressions of the sender (after
// people_context_preamble, when set) and who it is; the dynamic part is the
// recalled notes and the reply instruction.
func (s *Service) buildMailSystemPrompt(a *Agent, ragContext, soul, peopleContext string) (providers.SystemPrompt, error) {
	bootstrap, err := s.globalBootstrap()
	if err != nil {
		return providers.SystemPrompt{}, err
	}
	if peopleContext != "" {
		preamble, err := s.Config.Get("people_context_preamble")
		if err != nil {
			return providers.SystemPrompt{}, err
		}
		if preamble != "" {
			peopleContext = preamble + "\n\n" + peopleContext
		}
	}
	identity := `You are "` + a.Name + `". You have received a mail message and should compose a reply.`
	if str(a.Personality) != "" {
		identity += "\nYour personality: " + *a.Personality
	}
	static := joinBlocks(
		wrapBlock("Bootstrap", "global-operating-directives", directiveBootstrap, bootstrap),
		wrapBlock("Instructions", "operating-rules", directiveInstructions, str(a.StartupInstructions)),
		wrapBlock("Self", "voice-identity", directiveSelf, soul),
		wrapBlock("Impressions", "private-relationship-notes", directiveImpressions, peopleContext),
		identity,
	)
	dynamic := joinBlocks(
		wrapBlock("Recall", "relevant-memories", directiveRecall, ragContext),
		"Compose a thoughtful reply. Write only the reply body — no subject line or headers.",
	)
	return providers.StructuredPrompt(static, dynamic), nil
}

// buildMailUserMessage is the incoming mail as the user message.
func buildMailUserMessage(fromAgent, subject, body string) string {
	return "From: " + fromAgent + "\nSubject: " + subject + "\n\n" + body
}

// incomingMail is the mail row handleDirectMail reads, with its images.
type incomingMail struct {
	Subject   string
	Body      string
	FromAgent string
	// FromActorID keys recall and learnings to the sender (LLM-1285).
	FromActorID int
	Images      []mailImage
}

// mailImage is one image attached to the mail (LLM-1040), its bytes as
// base64 (the form the provider request carries them in).
type mailImage struct {
	Filename   string
	MediaType  string
	DataBase64 string
}

// loadMailImages reads the mail's images, in the order they were attached,
// while the mail is still addressed to this agent and not unsent: an unsend
// between reading the mail and reading its images leaves none. Postgres
// base64-encodes the bytes (encode wraps lines; the newlines are dropped).
func (s *Service) loadMailImages(ctx context.Context, mailID string, actorID int) ([]mailImage, error) {
	rows, err := s.DB.Query(ctx, `SELECT a.filename, a.media_type, encode(a.data, 'base64') AS data
         FROM mail_attachment a JOIN mail m ON m.id = a.mail_id
         WHERE a.mail_id = $1 AND m.to_actor_id = $2 AND m.deleted_at IS NULL
         ORDER BY a.position`, mailID, actorID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []mailImage
	for rows.Next() {
		var img mailImage
		if err := rows.Scan(&img.Filename, &img.MediaType, &img.DataBase64); err != nil {
			return nil, err
		}
		img.DataBase64 = strings.ReplaceAll(img.DataBase64, "\n", "")
		out = append(out, img)
	}
	return out, rows.Err()
}

// imageLines names the images in the text of the user message, so the model
// can refer to each one by name, and so the logged prompt and learning
// extraction (which keep only the text) record that they were there.
func imageLines(images []mailImage) string {
	if len(images) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\nAttached images, in order:")
	for i, img := range images {
		fmt.Fprintf(&b, "\n[image %d: %s]", i+1, img.Filename)
	}
	return b.String()
}

// ackMailSQL acks the mail unless it was unsent.
const ackMailSQL = mail.AckLiveSQL

// notRetried ends the notice of a refusal that a later send can get past.
const notRetried = "This mail was not answered and will not be tried again. Please send it again later."

// refuseMail tells the sender why their mail gets no answer, then acks the
// mail. Nothing looks at a refused mail a second time, so without the ack it
// stayed unread until its sender unsent it (LLM-1660). An error means the
// notice was not sent; the mail is then not acked here.
func (s *Service) refuseMail(ctx context.Context, agent *Agent, fromAgent, mailID, subject, notice string) error {
	if _, err := s.Mail.Send(ctx, fromAgent, agent.Name, subject, notice, mailID); err != nil {
		return err
	}
	// Only logged: the sender has the notice, and returning the error would
	// send them a second one ("Delivery failed").
	if _, err := s.DB.Exec(ctx, ackMailSQL, mailID, agent.ActorID); err != nil {
		s.logVA("refused-mail-ack-failed", logger.Fields{{Key: "agent", Value: agent.Name}, {Key: "mailId", Value: mailID}, {Key: "error", Value: err.Error()}})
	}
	return nil
}

// unsentPlaceholder stands in the call log for the text of a mail that was
// unsent while the model answered it.
const unsentPlaceholder = "[mail unsent by its sender]"

// unconfirmedPlaceholder stands in the call log for the text of a mail whose
// ack failed, so it is not known whether its sender unsent it.
const unconfirmedPlaceholder = "[mail not kept: its ack could not be confirmed]"

// mailLive is whether the mail is still addressed to the agent and not
// unsent. A mail that is gone altogether is not live.
func (s *Service) mailLive(ctx context.Context, mailID string, actorID int) (bool, error) {
	var live bool
	err := s.DB.QueryRow(ctx, `SELECT deleted_at IS NULL AS live FROM mail WHERE id = $1 AND to_actor_id = $2`,
		mailID, actorID).Scan(&live)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return live, err
}

// HandleDirectMail is handleDirectMail: a virtual agent's reply to mail an
// agent sent it. The reply is threaded onto the mail and the mail acked. An
// agent short of settings, rate-limited, over its cost limit or unable to
// read the mail's images sends an [Error] notice instead, and the mail is
// acked and not tried again (refuseMail). A failed call is retried on the
// backoff, with a [Retrying] notice after the first failure; when it fails
// for good the mail is acked and a "Delivery failed" notice sent. Learning
// extraction runs in the background after the reply. No transcript is
// saved: a virtual agent's transcripts fed only its dream, which LLM-1298
// turned off outside the village, and they held every correspondent's mail.
//
// An error is returned only when the agent or the mail cannot be read; the
// rest is answered in mail. ctx must outlive a slow provider and the retry
// backoff, so the caller does not bound it.
func (s *Service) HandleDirectMail(ctx context.Context, virtualAgentName, fromAgent, mailID string) error {
	s.logVA("direct-mail-entry", logger.Fields{{Key: "agent", Value: virtualAgentName}, {Key: "from", Value: fromAgent}, {Key: "mailId", Value: mailID}})
	agent, err := s.LoadAgent(ctx, virtualAgentName)
	if err != nil {
		return err
	}
	if agent == nil || !agent.Virtual {
		return nil
	}

	// Only mail to this agent that its sender has not unsent: an unsent
	// mail is not answered (LLM-1285).
	var m incomingMail
	err = s.DB.QueryRow(ctx,
		`SELECT m.subject, m.body, fa.name AS from_agent, m.from_actor_id
         FROM mail m
         JOIN actors fa ON fa.id = m.from_actor_id
         JOIN actors ta ON ta.id = m.to_actor_id
         WHERE m.id = $1 AND m.to_actor_id = $2 AND m.deleted_at IS NULL`, mailID, agent.ActorID).Scan(&m.Subject, &m.Body, &m.FromAgent, &m.FromActorID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if m.Images, err = s.loadMailImages(ctx, mailID, agent.ActorID); err != nil {
		return err
	}

	// Checked after the mail is read, so the notice threads onto its subject.
	if missing := missingConfigParts(agent); len(missing) > 0 {
		s.logVA("direct-mail-skip", logger.Fields{{Key: "agent", Value: virtualAgentName}, {Key: "reason", Value: "missing config"}})
		if err := s.refuseMail(ctx, agent, fromAgent, mailID, replySubject(m.Subject),
			unanswerableNotice(virtualAgentName, "missing-config", missing)); err != nil {
			s.logVA("error-feedback-failed", logger.Fields{{Key: "agent", Value: virtualAgentName}, {Key: "error", Value: err.Error()}})
		}
		return nil
	}

	s.logVA("direct-mail-processing", logger.Fields{{Key: "agent", Value: virtualAgentName}, {Key: "from", Value: fromAgent}, {Key: "mailId", Value: mailID}, {Key: "subject", Value: m.Subject}})

	if err := s.answerMail(ctx, agent, fromAgent, mailID, m); err != nil {
		s.mailFailed(ctx, agent, virtualAgentName, fromAgent, mailID, err)
	}
	return nil
}

// answerMail is handleDirectMail's try block.
func (s *Service) answerMail(ctx context.Context, agent *Agent, fromAgent, mailID string, m incomingMail) error {
	provider, model := *agent.Provider, *agent.Model
	if err := checkPrice(agent); err != nil {
		return err
	}
	apiKey, err := s.Providers.DecryptAPIKey(*agent.APIKey)
	if err != nil {
		return err
	}
	conf, err := BuildProviderConf(agent)
	if err != nil {
		return err
	}

	ragContext := s.loadRAGContext(ctx, agent.Name, actorCounterpart(m.FromActorID), m.Subject+" "+m.Body)
	soul := s.loadSoul(ctx, agent)
	peopleContext := s.loadPeopleContext(ctx, agent.Name, []string{fromAgent})

	system, err := s.buildMailSystemPrompt(agent, ragContext, soul, peopleContext)
	if err != nil {
		return err
	}
	userMessage := buildMailUserMessage(m.FromAgent, m.Subject, m.Body) + imageLines(m.Images)
	subject := replySubject(m.Subject)

	// A mail with images goes to the model as one user message of the text
	// and the pictures (LLM-1040). A provider not wired for images gets no
	// call: the sender is told, rather than given a reply written without
	// seeing what was sent.
	var opts *providers.RawOpts
	if len(m.Images) > 0 {
		if !providers.SupportsImages(provider, model) {
			s.logVA("direct-mail-images-unsupported", logger.Fields{{Key: "agent", Value: agent.Name}, {Key: "provider", Value: provider}, {Key: "model", Value: model}, {Key: "mailId", Value: mailID}})
			return s.refuseMail(ctx, agent, fromAgent, mailID, subject,
				fmt.Sprintf("[Error] This mail has %d image attachment(s), and %s's model (%s %s) is not set up to read images, so it was not answered.",
					len(m.Images), agent.Name, provider, model))
		}
		images := make([]providers.Image, len(m.Images))
		for i, img := range m.Images {
			images[i] = providers.Image{MediaType: img.MediaType, DataBase64: img.DataBase64}
		}
		opts = &providers.RawOpts{Messages: []any{providers.ImageUserMessage(userMessage, images)}}
	}

	// admitWithCost checks and counts the call under one lock, takes an
	// in-flight slot, then checks the cost limit (LLM-1286). Each mail runs
	// in its own goroutine, so a burst of mail used to pass the check
	// together before any call was counted.
	adm, err := s.admitWithCost(ctx, agent, "")
	var rateLimited *RateLimitedError
	var overCost *OverCostLimitError
	switch {
	case errors.As(err, &rateLimited):
		s.logVA("direct-mail-rate-limited", logger.Fields{{Key: "agent", Value: agent.Name}, {Key: "from", Value: fromAgent}, {Key: "mailId", Value: mailID}})
		return s.refuseMail(ctx, agent, fromAgent, mailID, subject, "[Error] Rate limited — too many API calls. "+notRetried)
	case errors.As(err, &overCost):
		reason := overCost.Reason
		s.logVA("direct-mail-over-cost-limit", logger.Fields{{Key: "agent", Value: agent.Name}, {Key: "from", Value: fromAgent}, {Key: "mailId", Value: mailID}, {Key: "reason", Value: reason}})
		return s.refuseMail(ctx, agent, fromAgent, mailID, subject, "[Error] "+reason+". "+notRetried)
	case err != nil:
		return err
	}
	// Given back when the handler returns, if no attempt has done so.
	defer adm.release()

	call, err := s.Providers.CreateProvider(provider, model, apiKey, conf)
	if err != nil {
		adm.refund()
		return err
	}
	start := s.now()
	// Retries can run for over an hour, and the sender may unsend the mail
	// meanwhile (LLM-1285). Each try, once past the rate, in-flight and cost
	// checks (LLM-1286), first checks the mail is still live; an unsent one
	// ends the retries with no call and no reply. The successful attempt's
	// slot is held until its usage is written.
	unsent := false
	attempts, held := gatedAttempts(s, agent.Name, adm, s.costGate(agent, ""), func(ctx context.Context) (*providers.Result, error) {
		live, err := s.mailLive(ctx, mailID, agent.ActorID)
		if err != nil {
			return nil, err
		}
		if !live {
			unsent = true
			return nil, nil
		}
		return WithActivity(ctx, s, agent.Name, func() (*providers.Result, error) {
			return call(ctx, system, userMessage, opts)
		})
	})
	result, err := retryWithBackoff(ctx, s, agent.Name, attempts, func(err error, info RetryInfo) error {
		// The mail may have been unsent while the failed try was out.
		if live, liveErr := s.mailLive(ctx, mailID, agent.ActorID); liveErr != nil || !live {
			return liveErr
		}
		_, sendErr := s.Mail.Send(ctx, fromAgent, agent.Name, subject,
			"[Retrying] Initial attempt failed: "+err.Error()+"\n\nRetrying "+strconv.Itoa(info.RetriesRemaining)+
				" more time(s) over the next ~"+formatDuration(info.TotalSeconds)+". You'll receive the final response or a failure notice.",
			mailID)
		return sendErr
	})
	if err != nil {
		return err
	}
	if unsent {
		// No provider call was made: the try's admission goes back, uncounted.
		if held.a != nil {
			held.a.refund()
		}
		s.logVA("direct-mail-unsent", logger.Fields{{Key: "agent", Value: agent.Name}, {Key: "from", Value: fromAgent}, {Key: "mailId", Value: mailID}})
		return nil
	}
	duration := s.now().Sub(start)
	usageID, err := s.recordUsage(ctx, agent.Name, provider, model, result.Usage, "mail", "", "")
	held.release()
	if err != nil {
		return err
	}
	// recordUsage warns when the cost is not known.
	cost, _ := callCost(provider, model, result.Usage)
	callLog := CallLog{
		ActorID: agent.ActorID, AgentName: agent.Name, Context: "mail", ContextID: mailID,
		Provider: provider, Model: model, SystemPrompt: &system, UserMessage: userMessage,
		Response: result.Text, Usage: &result.Usage, Cost: cost, Duration: duration, UsageID: &usageID,
	}

	// The call log keeps the mail and the answer only once the mail is known
	// not unsent: the ack landed, or a read found it live. Otherwise it keeps
	// the usage and cost alone.
	redacted := func(placeholder string) CallLog {
		c := callLog
		c.UserMessage, c.Response = placeholder, nil
		return c
	}
	ackTag, err := s.DB.Exec(ctx, ackMailSQL, mailID, agent.ActorID)
	if err != nil {
		s.goLogCall(redacted(unconfirmedPlaceholder))
		return err
	}
	// No row acked: the mail was acked already, or unsent during the call.
	// An unsent mail gets no reply, and no learning keeps it.
	if ackTag.RowsAffected() == 0 {
		live, err := s.mailLive(ctx, mailID, agent.ActorID)
		if err != nil {
			s.goLogCall(redacted(unconfirmedPlaceholder))
			return err
		}
		if !live {
			s.goLogCall(redacted(unsentPlaceholder))
			s.logVA("direct-mail-unsent", logger.Fields{{Key: "agent", Value: agent.Name}, {Key: "from", Value: fromAgent}, {Key: "mailId", Value: mailID}})
			return nil
		}
	}
	s.goLogCall(callLog)

	// An empty reply is refused here: mail send would reject it with its
	// generic "Required fields" message, which reads as the agent being
	// offline.
	response, err := mailResponse(result.Text)
	if err != nil {
		return err
	}
	if _, err := s.Mail.Send(ctx, fromAgent, agent.Name, subject, response, mailID); err != nil {
		return err
	}
	s.logVA("direct-mail-responded", logger.Fields{{Key: "agent", Value: agent.Name}, {Key: "to", Value: fromAgent}, {Key: "mailId", Value: mailID}, {Key: "responseLength", Value: jsutil.UTF16Len(response)}})

	goDetached(func(ctx context.Context) {
		if err := s.ExtractLearnings(ctx, agent, system, userMessage, response, "mail", "", actorCounterpart(m.FromActorID)); err != nil {
			s.logVA("learning-extraction-failed", logger.Fields{{Key: "agent", Value: agent.Name}, {Key: "error", Value: err.Error()}})
		}
	})
	return nil
}

// mailResponse is the provider's text as the reply body: an empty or blank
// text is refused, and one that is not a string has no trim.
func mailResponse(text any) (string, error) {
	if !jsutil.Truthy(text) {
		return "", errors.New("LLM returned empty response")
	}
	s, ok := text.(string)
	if !ok {
		return "", errors.New("response.trim is not a function")
	}
	if jsutil.Trim(s) == "" {
		return "", errors.New("LLM returned empty response")
	}
	return s, nil
}

// mailFailed is handleDirectMail's catch block: the failure is recorded as
// an error usage row and call (its prompts and duration are null, as they
// were out of the catch block's scope in Node), the mail is acked so it
// does not stay stuck, and the sender gets a threaded "Delivery failed".
func (s *Service) mailFailed(ctx context.Context, agent *Agent, virtualAgentName, fromAgent, mailID string, cause error) {
	provider, model := *agent.Provider, *agent.Model
	var usageID *int
	if id, err := s.recordUsage(ctx, agent.Name, provider, model, providers.Usage{}, "mail", "error", cause.Error()); err == nil {
		usageID = &id
	}
	s.goLogCall(CallLog{
		ActorID: agent.ActorID, AgentName: virtualAgentName, Context: "mail", ContextID: mailID,
		Provider: provider, Model: model, Err: cause, UsageID: usageID,
	})
	s.Log.LogError("virtual-agent", "direct-mail-error", logger.ErrorOpts{
		Agent: virtualAgentName, Context: "mail", ContextID: mailID,
		Message: cause.Error(), Detail: fmt.Sprintf("%+v", cause), StatusCode: 500,
	})
	s.DB.Exec(ctx, ackMailSQL, mailID, agent.ActorID)
	// An unsent mail gets no failure notice either (LLM-1285); nor does one
	// whose state cannot be read.
	if live, err := s.mailLive(ctx, mailID, agent.ActorID); err != nil || !live {
		return
	}
	if _, err := s.Mail.Send(ctx, fromAgent, virtualAgentName, "Delivery failed",
		virtualAgentName+" could not process your message: "+cause.Error()+". Your message has been acked — try resending later.",
		mailID); err != nil {
		s.logVA("error-feedback-failed", logger.Fields{{Key: "agent", Value: virtualAgentName}, {Key: "error", Value: err.Error()}})
	}
}
