// Package server assembles the HTTP handler: the shared services, the
// middleware chain and the routes.
package server

import (
	"context"
	"net/http"
	"os"
	"strings"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/actors"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/admin"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/agent"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/attempts"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/auth"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/chat"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/config"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/db"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/discussion"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/dream"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/enrichment"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/events"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/logger"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/mail"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/mcp"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/notes"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/oauth"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/permissions"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/privacy"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/providers"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/registration"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/releasekeys"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/simapi"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/syserrors"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/system"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/virtualagent"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/visibility"
)

// Services are the long-lived pieces routes share.
type Services struct {
	DB          db.DB
	Config      *config.Store
	Actors      *actors.Cache
	Log         *logger.Logger
	Events      events.Broadcaster
	Hub         *events.Hub
	Router      *httpapi.Router
	Sessions    *auth.Sessions
	APIKeys     *auth.APIKeys
	SessionAuth *auth.SessionAuth
	MCPAuth     *auth.MCPAuth
	Namespaces  *permissions.Namespaces
	Admin       *permissions.Admin
	Errors      *syserrors.Recorder
	Memory      *memory.Service
	Notes       *notes.Service
	Mail        *mail.Service
	System      *system.Handler
	Chat        *chat.Service
	Discussions *discussion.Service
	Providers   *providers.Providers
	Agents      *virtualagent.Service
	Visibility  *visibility.Visibility
	MCP         *mcp.Server
	// Logins limits wrong guesses; the three logins share it.
	Logins *attempts.LoginGuard
	// Signups limits signups and access requests per client address.
	Signups *registration.Limits
	// NameChecks limits the agent names an account has reviewed.
	NameChecks *admin.NameChecks
	// Build is what POST /v1/system/version reports.
	Build Build
}

// NewServices wires the shared services over one database and config store.
// logDir is where activity.log goes; empty turns file logging off.
func NewServices(conn db.DB, store *config.Store, logDir string, build Build) *Services {
	actorCache := actors.NewCache(conn)
	log := logger.New(conn, actorCache, logDir)
	recorder := &syserrors.Recorder{DB: conn, Actors: actorCache, Errorf: log.Errorf}
	// The token check needs the session cache built below; it is set once
	// the services exist.
	hub := events.NewHub(nil, log.Errorf)
	bc := events.Broadcaster(hub)
	sessions := &auth.Sessions{DB: conn}
	keys := &auth.APIKeys{DB: conn}
	mem := &memory.Service{DB: conn, Config: store, Embedder: &memory.OpenAI{}, Errors: recorder, Log: log}
	llm := &providers.Providers{Config: store, Log: log, BaseURL: os.Getenv("BASE_URL")}
	notesService := &notes.Service{
		DB: conn, Config: store, Actors: actorCache, Memory: mem, Errors: recorder, Events: bc,
	}
	// Mail and the virtual agents call each other: a mail to a virtual
	// agent triggers its reply, which is sent as mail.
	mailService := &mail.Service{DB: conn, Config: store, Actors: actorCache, Log: log}
	vaService := &virtualagent.Service{
		DB: conn, Config: store, Actors: actorCache, Log: log, Events: bc, Providers: llm,
		Notes: notesService, Memory: mem, Mail: mailService,
	}
	mailService.Agents = vaService
	// Enrichment classifies each saved note through a virtual agent, which
	// itself saves notes through the notes service.
	notesService.Enricher = &enrichment.Enricher{DB: conn, Config: store, Agents: vaService, Log: log}
	sysHandler := &system.Handler{Log: log}
	// A discussion's virtual participants answer through the system
	// handler's "virtual-agent" messages.
	sysHandler.Register("virtual-agent", vaService.HandleVirtualAgent)
	nameChecks := admin.NewNameChecks(nil) // before the variable admin hides the package
	admin := &permissions.Admin{DB: conn, Errorf: log.Errorf}
	notifier := &system.Notifier{DB: conn, Actors: actorCache, Handler: sysHandler}
	recorder.Notifier = notifier
	// Chat calls the virtual agents the same way: a chat message to one is
	// answered through HandleDirectChat, which sends its reply as chat.
	chatService := &chat.Service{
		DB: conn, Config: store, Actors: actorCache, Log: log, Events: bc, Agents: vaService,
		Notifier: notifier, Superadmin: admin.IsSuperadmin,
	}
	vaService.Chat = chatService
	discussions := &discussion.Service{DB: conn, Config: store, Actors: actorCache, Log: log, Notifier: notifier}
	vaService.Discussions = discussions
	namespaces := &permissions.Namespaces{DB: conn}
	vis := &visibility.Visibility{DB: conn, Admin: admin}
	s := &Services{
		DB:       conn,
		Config:   store,
		Actors:   actorCache,
		Log:      log,
		Events:   bc,
		Hub:      hub,
		Router:   &httpapi.Router{Log: log},
		Sessions: sessions,
		APIKeys:  keys,
		SessionAuth: &auth.SessionAuth{
			Sessions: sessions,
			APIKeys:  keys,
			Errorf:   log.Errorf,

			Superadmin: admin.IsSuperadmin,
		},
		MCPAuth:     auth.NewMCPAuth(conn, store, keys, bc),
		Namespaces:  namespaces,
		Admin:       admin,
		Errors:      recorder,
		Memory:      mem,
		Notes:       notesService,
		Mail:        mailService,
		System:      sysHandler,
		Chat:        chatService,
		Discussions: discussions,
		Providers:   llm,
		Agents:      vaService,
		Visibility:  vis,
		Logins:      attempts.NewLoginGuard(nil),
		Signups:     registration.NewLimits(nil),
		NameChecks:  nameChecks,
		Build:       build,
		MCP: &mcp.Server{
			DB: conn, Config: store, Log: log, Events: bc, Namespaces: namespaces, Admin: admin,
			Shares: &permissions.NoteShares{DB: conn}, Notes: notesService, Memory: mem,
			Chat: chatService, Mail: mailService, Visibility: vis, Discussions: discussions,
		},
	}
	s.Logins.OnBurst = loginAlert(conn, log, mailService)
	// OpenRouter host ranking (LLM-1229): the measured cost per host survives
	// a restart. No RankAlert handler: the ranker's own rank-demote log line
	// is the only notice of a failing host (LLM-1271).
	llm.RankSeed = rankSeed(conn)
	hub.Validate = adminTokenValidator(sessions, log.Errorf)
	hub.LiveSessions = sessions.Live
	rule := &feedRule{
		actors: actorCache, visibility: vis, namespaces: namespaces,
		shares: &permissions.NoteShares{DB: conn}, admin: admin, errorf: log.Errorf,
	}
	hub.Allow = rule.allow
	// In the background, so a logout does not wait for the check.
	s.SessionAuth.Forgotten = func() { go hub.DropEnded() }
	return s
}

// adminTokenValidator is events.js's validateAdminToken: the web session of
// the token, looked up (and slid) as validateSessionToken does. A lookup
// error is written to stderr and refuses the token.
func adminTokenValidator(sessions *auth.Sessions, errorf func(string, ...any)) events.TokenValidator {
	return func(ctx context.Context, token string) (events.Viewer, bool) {
		row, err := sessions.Validate(ctx, token, auth.SessionKindWeb)
		if err != nil {
			errorf("WebSocket auth error: %s", err)
			return events.Viewer{}, false
		}
		if row == nil {
			return events.Viewer{}, false
		}
		return events.Viewer{ActorID: row.ActorID, Username: row.Name, SessionID: row.ID}, true
	}
}

// LogDir is LOG_DIR, or the production default.
func LogDir() string {
	dir := os.Getenv("LOG_DIR")
	if dir == "" {
		return logger.DefaultLogDir
	}
	return dir
}

// Handler builds the full middleware chain, outermost first:
//
//	Recover → WithState → Admission → ParseJSONBody → RequestLog → Recover → routes
//
// Admission (LLM-1296) charges each body against a process-wide byte budget
// before any of it is read, and answers 503 when the budget is full; see
// httpapi/admission.go. A refusal is not in the request log, as a body the
// parser rejects is not; newAdmission writes a line to the activity log.
//
// The order follows server.js: the JSON parser runs before the request log, so
// a rejected body is answered and never logged, and the log sees the parsed
// body for MCP method names. The inner Recover turns a panic in auth or a
// route into the 500 before the request log records the status, so the
// request is still logged, as Express logged a request its error handler
// answered. The outer one covers the layers above the log.
func Handler(s *Services) http.Handler {
	// The admin router, mounted last on /v1 in Node: a /v1 path no earlier
	// router answered reaches it, behind requireUser.
	adminMux := admin.NewMux()
	adminCommon := &admin.Common{
		DB: s.DB, Log: s.Log, Router: s.Router, Admin: s.Admin, Actors: s.Actors, Visibility: s.Visibility,
		Logins: s.Logins,
	}
	(&admin.Routes{
		Common: adminCommon, Config: s.Config, Sessions: s.Sessions, SessionAuth: s.SessionAuth,
		Providers: s.Providers, Namespaces: s.Namespaces, Agents: s.Agents, Mail: s.Mail, Notes: s.Notes,
		Moderator: virtualagent.Moderator{Agents: s.Agents, DB: s.DB, Log: s.Log}, NameChecks: s.NameChecks,
		BaseURL: os.Getenv("BASE_URL"),
	}).Register(adminMux)
	(&admin.ContentRoutes{
		Common: adminCommon, Config: s.Config, Notes: s.Notes, Memory: s.Memory, Namespaces: s.Namespaces,
		Discussions: s.Discussions, Chat: s.Chat,
	}).Register(adminMux)
	(&admin.DreamRoutes{
		Common: adminCommon, Notes: s.Notes,
		Dream: &dream.Job{DB: s.DB, Log: s.Log, Notes: s.Notes, Agents: s.Agents, Trust: s.Admin},
	}).Register(adminMux)

	// /v1: every route behind the session middleware and the last_seen
	// heartbeat, matched on the raw path below /v1. A path no route has goes
	// to the admin router.
	v1 := httpapi.NewRawMux("/v1", admin.Handler(adminMux))
	(&memory.Routes{Service: s.Memory, Router: s.Router, Namespaces: s.Namespaces}).Register(v1)
	(&notes.Routes{Service: s.Notes, Router: s.Router, Namespaces: s.Namespaces}).Register(v1)
	(&mail.Routes{Service: s.Mail, Router: s.Router}).Register(v1)
	(&chat.Routes{Service: s.Chat, Router: s.Router}).Register(v1)
	(&discussion.Routes{Service: s.Discussions, Router: s.Router}).Register(v1)
	(&agent.Routes{
		DB: s.DB, Config: s.Config, Log: s.Log, Router: s.Router, Events: s.Events,
		Sessions: s.Sessions, SessionAuth: s.SessionAuth, Notes: s.Notes,
		Namespaces: s.Namespaces, Visibility: s.Visibility, Agents: s.Agents,
		Logins: s.Logins, Admin: s.Admin,
	}).Register(v1)
	(&syserrors.Routes{Recorder: s.Errors, Router: s.Router, Log: s.Log}).Register(v1)
	registerVersion(v1, s.Router, s.Admin, s.Build)
	// routes/sim.js is mounted after the routes above in Node; its /sim gate
	// sits in front of the mux because it applies to every method and
	// path under /sim (simapi.Routes.Mount).
	simRoutes := &simapi.Routes{
		Service: &simapi.Service{DB: s.DB, Log: s.Log, Notes: s.Notes, Agents: s.Agents, Trust: s.Admin},
		Router:  s.Router,
		Admin:   s.Admin,
	}
	v1Chain := s.SessionAuth.Middleware("/v1", auth.Heartbeat(s.DB, simRoutes.Mount(v1)))
	// routes/auth.js is mounted on /v1 before the session middleware, so
	// /v1/auth/verify needs no Authorization header; its other methods go
	// on to the middleware.
	authMux := (&admin.Verify{Sessions: s.Sessions, Admin: s.Admin, Log: s.Log}).Mux(v1Chain)

	// /mcp: HEAD is protocol discovery with no auth; every other method goes
	// through the MCP bearer check to the MCP handler.
	mcpChain := s.MCPAuth.Middleware(s.MCP)

	// Top-level routes outside /v1, with no auth: OAuth (mounted before /mcp
	// and /v1 in Node) and registration (after them; no path overlaps).
	top := httpapi.NewRawMux("", http.HandlerFunc(httpapi.NotFound))
	oauth.New(s.DB, s.Config, s.Actors, s.APIKeys, s.Log, s.Logins, os.Getenv("BASE_URL")).Register(top)
	(&registration.Routes{
		DB: s.DB, Config: s.Config, Actors: s.Actors, Log: s.Log, Mail: s.Mail, Notes: s.Notes,
		Moderator: virtualagent.Moderator{Agents: s.Agents, DB: s.DB, Log: s.Log}, Limits: s.Signups,
	}).Register(top)
	// GET /privacy, the operator's privacy policy from config (LLM-1021).
	(&privacy.Routes{Config: s.Config, Log: s.Log}).Register(top)
	// GET /release-keys, the fingerprints of the release keys (LLM-1406).
	releasekeys.Register(top)

	// The top level is decided on the raw path, as Express matches app.get
	// and app.use mounts: "/%76%31/x" is not under /v1 and "/%68ealth" is
	// not /health, though both decode to those paths. "/v1" itself is under
	// the mount.
	root := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := httpapi.RawPath(r)
		switch {
		case p == "/health" && (r.Method == http.MethodGet || r.Method == http.MethodHead):
			httpapi.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		case p == "/health" && r.Method == http.MethodOptions:
			// Express's router answers OPTIONS itself for a path with routes,
			// listing their methods.
			httpapi.WriteOptions(w, "GET, HEAD")
		case p == admin.VerifyPath:
			authMux.ServeHTTP(w, r)
		case p == "/mcp" && r.Method == http.MethodHead:
			mcp.ServeHEAD(w)
		case p == "/mcp":
			mcpChain.ServeHTTP(w, r)
		case p == "/v1" || strings.HasPrefix(p, "/v1/"):
			v1Chain.ServeHTTP(w, r)
		case top.Handles(p):
			top.ServeHTTP(w, r)
		default:
			httpapi.NotFound(w, r)
		}
	})

	requestLog := &httpapi.RequestLog{DB: s.DB}
	admission := newAdmission(s.Log)
	chain := httpapi.Recover(httpapi.WithState(admission.Middleware(httpapi.ParseJSONBody(requestLog.Middleware(httpapi.Recover(root))))))
	// server.js has an 'upgrade' listener, so Node hands every upgrade
	// request to it before Express: none is parsed, logged or routed.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if events.IsUpgrade(r) {
			s.Hub.ServeUpgrade(w, r)
			return
		}
		chain.ServeHTTP(w, r)
	})
}

// newAdmission is the server's body budget (LLM-1296). /mcp is refused with
// a JSON-RPC error, every other path with the JSON error body. Refusals are
// logged at most once a minute, with a count, so a limit set too low shows
// in the activity log.
func newAdmission(log *logger.Logger) *httpapi.Admission {
	admission := httpapi.NewAdmission()
	admission.Refuse = func(w http.ResponseWriter, r *http.Request) {
		if httpapi.RawPath(r) == "/mcp" {
			mcp.WriteBusy(w)
			return
		}
		httpapi.WriteAdmissionRefused(w)
	}
	if log != nil {
		admission.OnRefuse = func(path string, charge, inFlight int64, refused int) {
			log.Log("server", "Request bodies refused: admission budget full", logger.Fields{
				{Key: "refused", Value: refused},
				{Key: "latest_path", Value: path},
				{Key: "latest_bytes", Value: charge},
				{Key: "in_flight_bytes", Value: inFlight},
			})
		}
	}
	return admission
}
