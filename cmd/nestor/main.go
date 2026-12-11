// Command nestor runs the Nestor personal assistant.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"
	// The runtime image has no zoneinfo files, so the time zone database is compiled in.
	_ "time/tzdata"

	"github.com/epierre/nestor/internal/agent"
	"github.com/epierre/nestor/internal/appconv"
	"github.com/epierre/nestor/internal/approval"
	"github.com/epierre/nestor/internal/briefings"
	"github.com/epierre/nestor/internal/channel"
	"github.com/epierre/nestor/internal/channel/telegram"
	"github.com/epierre/nestor/internal/config"
	"github.com/epierre/nestor/internal/credentials"
	"github.com/epierre/nestor/internal/httpapi"
	"github.com/epierre/nestor/internal/httpauth"
	"github.com/epierre/nestor/internal/identity"
	"github.com/epierre/nestor/internal/mail"
	"github.com/epierre/nestor/internal/maildelegation"
	"github.com/epierre/nestor/internal/mailindex/extract"
	"github.com/epierre/nestor/internal/mailintake"
	"github.com/epierre/nestor/internal/mcp"
	"github.com/epierre/nestor/internal/model"
	"github.com/epierre/nestor/internal/obs"
	"github.com/epierre/nestor/internal/people"
	"github.com/epierre/nestor/internal/prompt"
	"github.com/epierre/nestor/internal/reminders"
	"github.com/epierre/nestor/internal/skills"
	"github.com/epierre/nestor/internal/store"
	"github.com/epierre/nestor/internal/store/postgres"
	"github.com/epierre/nestor/internal/tasks"
	"github.com/epierre/nestor/internal/tools"
	"github.com/epierre/nestor/internal/websearch"
	"github.com/epierre/nestor/web"
)

const platformTelegram = "telegram"

func main() {
	slog.SetDefault(slog.New(obs.NewHandler(slog.NewJSONHandler(os.Stdout, nil))))
	var err error
	switch {
	case len(os.Args) > 1 && os.Args[1] == "auth":
		slog.SetDefault(slog.New(obs.NewHandler(slog.NewJSONHandler(os.Stderr, nil))))
		err = runAuth(context.Background(), os.Args[2:], os.Getenv, os.Stdin, os.Stdout)
	case len(os.Args) > 1 && os.Args[1] == "credentials":
		err = runCredentials(context.Background(), os.Args[2:], os.Getenv, os.Stdin, os.Stdout)
	case len(os.Args) > 1 && os.Args[1] == "db":
		err = runDB(context.Background(), os.Args[2:], os.Getenv, os.Stdin, os.Stdout)
	case len(os.Args) > 1 && os.Args[1] == "mcp":
		slog.SetDefault(slog.New(obs.NewHandler(slog.NewJSONHandler(os.Stderr, nil))))
		err = runMCP(context.Background(), os.Args[2:], os.Getenv, os.Stdin, os.Stdout)
	case len(os.Args) > 1 && os.Args[1] == "skills":
		err = skillsCommand(skillsDir, os.Args[2:], os.Stdout)
	default:
		err = run()
	}
	if err != nil {
		slog.Error("nestor stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	loadedPrompt, err := loadSystemPrompt(cfg)
	if err != nil {
		return fmt.Errorf("load system prompt: %w", err)
	}
	briefingPrompts, briefingsEnabled, err := loadBriefingPrompts(cfg)
	if err != nil {
		return fmt.Errorf("load briefing prompts: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	st, err := postgres.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer st.Close()
	if err := st.SyncAllowlist(ctx, platformTelegram, allowedIdentities(cfg.AllowedTelegramUsers)); err != nil {
		return err
	}

	client := model.NewClient(cfg.LLMBaseURL, cfg.LLMAPIKey)
	bot := telegram.New(cfg.TelegramBotToken, st)
	// Stale approvals are failed at startup and then every stale-after interval, so none stays
	// approved for longer than about two intervals. The owner is told through the bot.
	go approval.RunSweeps(ctx, st, bot, cfg.ApprovalStaleAfter, cfg.ApprovalStaleAfter)
	loc, err := time.LoadLocation(cfg.Timezone)
	if err != nil {
		return fmt.Errorf("load timezone: %w", err)
	}
	var sealer *credentials.Sealer
	if cfg.CredentialsKey != nil {
		sealer, err = credentials.NewSealer(cfg.CredentialsKey)
		if err != nil {
			return fmt.Errorf("credentials sealer: %w", err)
		}
	}
	mailProvider := mail.NewIMAPSMTPProvider()
	convLocker := agent.NewConversationLocker()
	var briefingSched *briefings.Scheduler
	briefingWake := func() {
		if briefingSched != nil {
			briefingSched.Wake()
		}
	}
	var (
		sandboxClient *skills.SandboxClient
		pdfClient     *extract.PDFClient
	)
	if cfg.SandboxdURL != "" {
		sandboxClient = skills.NewSandboxClient(cfg.SandboxdURL)
		pdfClient = extract.NewPDFClient(cfg.SandboxdURL).WithCaller("nestor")
	}
	attExtractor := mail.AttachmentExtractorFunc(func(extractCtx context.Context, mimeType, filename string, raw []byte) mail.ExtractedAttachment {
		var pdfExt extract.PDFExtractor
		if pdfClient != nil {
			pdfExt = pdfClient
		}
		out := extract.Extract(extractCtx, mimeType, filename, raw, pdfExt)
		return mail.ExtractedAttachment{
			Status:    out.Status,
			Text:      out.Text,
			Truncated: out.Truncated,
		}
	})
	registry := toolRegistry(cfg.EnableDemoTools, bot, st, client, cfg.WebSearchModel, loc, sealer, mailProvider, briefingWake, briefingsEnabled, mail.WithAttachmentExtractor(attExtractor))
	active, err := st.ListActiveUsers(ctx)
	if err != nil {
		return fmt.Errorf("list users: %w", err)
	}
	loadedSkills, err := loadSkills(cfg, active, slog.Default())
	if err != nil {
		return fmt.Errorf("load skills: %w", err)
	}
	slog.Info("skills loaded", "count", len(loadedSkills))
	catalog := skills.NewCatalog(loadedSkills)
	// Registered even without skills, so a call to load_skill gets "unknown skill".
	if err := skills.RegisterTools(registry, catalog); err != nil {
		return fmt.Errorf("register skill tools: %w", err)
	}
	if err := skills.RegisterScriptTool(registry, catalog, sandboxClient); err != nil {
		return fmt.Errorf("register skill tools: %w", err)
	}
	// MCP supervisors get their own context, so that whatever ends run, they are stopped before
	// it returns rather than waited on while still running.
	mcpCtx, stopMCP := context.WithCancel(ctx)
	waitMCP, err := startMCP(mcpCtx, mcpDeps{
		Config: cfg, Registry: registry, Pins: st, Credentials: st, Notifier: bot, Users: active,
		Getenv: os.Getenv, Dial: mcp.DialHTTP, DialWithHeader: mcp.DialHTTPWithHeader,
	})
	if err != nil {
		stopMCP()
		return fmt.Errorf("start mcp servers: %w", err)
	}
	defer func() {
		stopMCP()
		waitMCP()
	}()
	if briefingsEnabled {
		briefingRunner := briefings.NewRunner(briefings.RunnerOptions{
			Store:            st,
			Model:            client,
			ModelAlias:       cfg.BriefingModel,
			SynthesisTimeout: cfg.BriefingSynthesisTimeout,
			BaseSystemPrompt: loadedPrompt.Text,
			BriefingPrompts:  briefingPrompts,
			ReadTools:        registry,
			Notifier:         bot,
			Locker:           convLocker,
			DefaultLocation:  loc,
			Now:              time.Now,
			AfternoonCollector: func(ctx context.Context, user identity.UserID, conversationID int64, run store.BriefingRun, now time.Time, loc *time.Location) (briefings.CollectedBriefing, error) {
				return briefings.CollectAfternoon(ctx, st, sealer, mailProvider, user, conversationID, run, now, loc)
			},
		})
		briefingSched = briefings.NewScheduler(briefingRunner, st, cfg.BriefingTickInterval, loc)
		briefingCtx, stopBriefings := context.WithCancel(ctx)
		var briefingWG sync.WaitGroup
		briefingWG.Add(1)
		go func() {
			defer briefingWG.Done()
			briefingSched.Run(briefingCtx)
		}()
		// Deferred after stopMCP so LIFO stops and drains the briefing scheduler BEFORE stopMCP.
		defer func() {
			stopBriefings()
			done := make(chan struct{})
			go func() {
				briefingWG.Wait()
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				slog.Warn("briefing scheduler drain timed out")
			}
		}()
	}
	gate := approval.New(st, registry, cfg.ApprovalTTL)
	bot.SetDecider(gate)
	go reminders.Run(ctx, st, bot, reminderTick)
	opts := agentOptions(cfg, loadedPrompt.Text, registry, loc)
	opts.Skills = catalog
	opts.Approvals = gate
	opts.Cards = bot
	opts.Notices = bot
	opts.ConversationLock = convLocker
	assistant := agent.New(client, st, opts)
	appRunner := appconv.NewRunner(appconv.Options{
		Agent:      assistant,
		Store:      st,
		Model:      client,
		TitleModel: cfg.TitleModel,
		DMContext:  bot.ContextWithDMChat,
		Logger:     slog.Default(),
	})
	// Deferred after stopMCP and st.Close so LIFO drains active 'app' turns and auto-titles BEFORE
	// stopping MCP supervisors or closing PostgreSQL.
	defer drainAppRunner(appRunner, 15*time.Second)
	// Deferred after drainAppRunner so LIFO drains in-flight Telegram approval executions BEFORE
	// draining app turns, stopping MCP supervisors, or closing PostgreSQL.
	defer drainTelegramApprovals(bot, 30*time.Second)
	if sealer != nil {
		delegationDeps := maildelegation.ReceptionistDeps{
			Store:    st,
			Sealer:   sealer,
			Provider: mailProvider,
			Calendar: &maildelegation.MCPCalendarAdapter{Registry: registry},
			Notifier: bot,
			Loc:      loc,
			Now:      time.Now,
		}
		_ = registry.Register(maildelegation.NewProposeMeetingTool(delegationDeps))
		delegationHandler := maildelegation.NewHandler(
			delegationDeps, client, cfg.LLMModel, cfg.HistoryLimit, cfg.MaxLoopIterations,
			gate, bot, slog.Default(),
		)
		intakeWorker := &mailintake.Worker{
			Store:      st,
			Sealer:     sealer,
			Provider:   mailProvider,
			Agent:      assistant,
			Delegation: delegationHandler,
			Notifier:   bot,
			DMContext:  bot.ContextWithDMChat,
			Log:        slog.Default(),
		}
		go mailintake.RunListenerAndSweeper(ctx, cfg.DatabaseURL, intakeWorker, st, bot, bot.ContextWithDMChat, cfg.MailIntakeSweepInterval, slog.Default())
	} else {
		go startCardRetrySweeper(ctx, sealer, st, bot, bot.ContextWithDMChat, cfg.MailIntakeSweepInterval)
	}

	var httpHandler http.Handler
	if cfg.HTTPListenAddr != "" {
		auth, err := httpauth.NewAuthenticator(httpauth.Options{
			Store:             st,
			SessionTTL:        cfg.HTTPSessionTTL,
			InsecureCookie:    cfg.HTTPInsecureCookie,
			TrustProxyHeaders: cfg.HTTPTrustProxyHeaders,
			Logger:            slog.Default(),
		})
		if err != nil {
			return fmt.Errorf("init http auth: %w", err)
		}
		srv, err := httpapi.NewServer(httpapi.ServerOptions{
			Auth:          auth,
			Store:         st,
			StaticFS:      web.DistFS(),
			Conversations: appRunner,
			Logger:        slog.Default(),
		})
		if err != nil {
			return fmt.Errorf("init http api: %w", err)
		}
		httpHandler = srv
	}

	slog.Info("nestor started", "model", cfg.LLMModel, "allowed_users", len(cfg.AllowedTelegramUsers), "http_enabled", cfg.HTTPListenAddr != "")
	err = runDaemon(
		ctx,
		cfg.HTTPListenAddr,
		httpHandler,
		st.DeleteExpiredHTTPSessions,
		time.Hour,
		func(addr net.Addr) {
			slog.Info("http server listening", "addr", addr.String())
		},
		func(runCtx context.Context) error {
			return bot.Run(runCtx, assistant)
		},
	)
	slog.Info("nestor stopping")
	return err
}

func runDaemon(
	ctx context.Context,
	httpAddr string,
	httpHandler http.Handler,
	sweepSessions func(context.Context, time.Time) (int64, error),
	sweepInterval time.Duration,
	onListen func(net.Addr),
	runBot func(context.Context) error,
) error {
	if httpAddr == "" {
		return runBot(ctx)
	}
	if httpHandler == nil {
		return errors.New("http handler is required when HTTP_LISTEN_ADDR is set")
	}

	ln, err := net.Listen("tcp", httpAddr)
	if err != nil {
		return fmt.Errorf("listen http %s: %w", httpAddr, err)
	}
	if onListen != nil {
		onListen(ln.Addr())
	}

	httpSrv := &http.Server{
		Handler:           httpHandler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          slog.NewLogLogger(slog.Default().Handler(), slog.LevelWarn),
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	var sweepWG sync.WaitGroup
	if sweepSessions != nil && sweepInterval > 0 {
		sweepWG.Add(1)
		go func() {
			defer sweepWG.Done()
			ticker := time.NewTicker(sweepInterval)
			defer ticker.Stop()
			for {
				select {
				case <-runCtx.Done():
					return
				case now := <-ticker.C:
					sweepCtx, cancelSweep := context.WithTimeout(runCtx, 15*time.Second)
					if _, err := sweepSessions(sweepCtx, now.UTC()); err != nil && !errors.Is(err, context.Canceled) {
						slog.WarnContext(runCtx, "http session sweep failed", "error", err)
					}
					cancelSweep()
				}
			}
		}()
	}

	httpErrCh := make(chan error, 1)
	botErrCh := make(chan error, 1)
	go func() {
		err := httpSrv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		httpErrCh <- err
	}()
	go func() {
		botErrCh <- runBot(runCtx)
	}()

	var (
		httpErr error
		botErr  error
		httpSet bool
		botSet  bool
	)
	select {
	case <-runCtx.Done():
	case httpErr = <-httpErrCh:
		httpSet = true
	case botErr = <-botErrCh:
		botSet = true
	}

	cancelRun()
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelShutdown()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		slog.Warn("http server shutdown timed out", "error", err)
	}

	if !httpSet {
		httpErr = <-httpErrCh
	}
	if !botSet {
		botErr = <-botErrCh
	}
	sweepWG.Wait()

	return errors.Join(botErr, httpErr)
}

// chatNotifier sends a message to a chat in one attempt. The Telegram channel implements it.
type chatNotifier interface {
	Notify(ctx context.Context, chatID int64, text string) error
}

// reminderTick is how often due reminders are looked for.
const reminderTick = 30 * time.Second

// toolRegistry returns the tools the agent may call: the built-in task, reminder, web_search,
// people, user-scoped mail, and proactive-briefing tools always, and the demo tools when enabled.
func toolRegistry(enableDemo bool, notifier chatNotifier, st store.Store, client model.ModelClient, webSearchModel string, loc *time.Location, sealer *credentials.Sealer, mailProvider mail.Provider, briefingWake func(), briefingsEnabled bool, mailOpts ...mail.ToolsOption) *tools.Registry {
	reg := tools.NewRegistry()
	// Each name is registered once, so registration cannot fail.
	for _, tool := range tasks.Tools(st) {
		_ = reg.Register(tool)
	}
	for _, tool := range reminders.Tools(st, loc, time.Now) {
		_ = reg.Register(tool)
	}
	_ = reg.Register(websearch.NewTool(client, st, websearch.Options{Model: webSearchModel, Location: loc}))
	for _, tool := range people.Tools(st) {
		_ = reg.Register(tool)
	}
	for _, tool := range mail.Tools(st, sealer, mailProvider, loc, time.Now, mailOpts...) {
		_ = reg.Register(tool)
	}
	for _, tool := range briefings.Tools(st, loc, time.Now, briefingWake, briefingsEnabled) {
		_ = reg.Register(tool)
	}
	_ = tools.RegisterDemoTools(reg, enableDemo, notifySelf(notifier))
	return reg
}

// notifySelf sends the text to the chat of the request that called the tool. A call without a chat
// fails, so that nothing is sent to an unknown place.
func notifySelf(notifier chatNotifier) tools.MessageSender {
	return func(ctx context.Context, _ identity.UserID, text string) error {
		chatID, ok := channel.ChatFrom(ctx)
		if !ok {
			return errors.New("notify_self: no linked Telegram DM chat; message the Telegram bot first")
		}
		return notifier.Notify(ctx, chatID, text)
	}
}

func drainAppRunner(runner interface{ Shutdown(context.Context) error }, timeout time.Duration) {
	if runner == nil {
		return
	}
	drainCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := runner.Shutdown(drainCtx); err != nil {
		slog.Warn("app conversation runner drain timed out", "error", err)
	}
}

func drainTelegramApprovals(waiter interface{ Wait(context.Context) error }, timeout time.Duration) {
	if waiter == nil {
		return
	}
	drainCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := waiter.Wait(drainCtx); err != nil {
		slog.Warn("telegram approval execution drain timed out", "error", err)
	}
}

func startCardRetrySweeper(
	ctx context.Context,
	sealer *credentials.Sealer,
	st store.Store,
	cards approval.CardSender,
	dmCtx func(context.Context, identity.UserID) (context.Context, error),
	every time.Duration,
) {
	if sealer != nil {
		return
	}
	approval.RunCardRetries(ctx, st, cards, dmCtx, every)
}

// loadSystemPrompt validates SYSTEM_PROMPT_FILE and logs content-free provenance metadata.
func loadSystemPrompt(cfg config.Config) (prompt.Loaded, error) {
	if cfg.SystemPromptPath == "" {
		return prompt.Loaded{}, errors.New("SYSTEM_PROMPT_FILE is required")
	}
	loaded, err := prompt.LoadFile(cfg.SystemPromptPath)
	if err != nil {
		return prompt.Loaded{}, err
	}
	slog.Info("system prompt loaded", "path", cfg.SystemPromptPath, "bytes", loaded.Bytes, "sha256", loaded.SHA256)
	return loaded, nil
}

// loadBriefingPrompts validates BRIEFINGS_DIR when set and logs content-free provenance metadata.
func loadBriefingPrompts(cfg config.Config) (prompt.BriefingPrompts, bool, error) {
	if cfg.BriefingsDir == "" {
		return prompt.BriefingPrompts{}, false, nil
	}
	loaded, err := prompt.LoadBriefingPrompts(cfg.BriefingsDir)
	if err != nil {
		return prompt.BriefingPrompts{}, false, err
	}
	slog.Info("briefing prompt loaded", "kind", "morning", "path", loaded.Morning.Path, "bytes", loaded.Morning.Bytes, "sha256", loaded.Morning.SHA256)
	slog.Info("briefing prompt loaded", "kind", "afternoon", "path", loaded.Afternoon.Path, "bytes", loaded.Afternoon.Bytes, "sha256", loaded.Afternoon.SHA256)
	return loaded, true, nil
}

// agentOptions turns the configuration into agent options, offering the model the registry and
// local time zone.
func agentOptions(cfg config.Config, systemPrompt string, reg *tools.Registry, loc *time.Location) agent.Options {
	return agent.Options{
		Model:         cfg.LLMModel,
		SystemPrompt:  systemPrompt,
		HistoryLimit:  cfg.HistoryLimit,
		MaxIterations: cfg.MaxLoopIterations,
		Tools:         reg,
		Location:      loc,
	}
}

func allowedIdentities(users []config.TelegramUser) []postgres.AllowedIdentity {
	identities := make([]postgres.AllowedIdentity, 0, len(users))
	for _, user := range users {
		identities = append(identities, postgres.AllowedIdentity{
			ExternalID:  strconv.FormatInt(user.ID, 10),
			DisplayName: user.DisplayName,
		})
	}
	return identities
}
