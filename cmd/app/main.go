// Command app is the Rida desktop application.
package main

import (
	"log/slog"
	"os"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"

	"github.com/suberahq/rida/frontend"
	"github.com/suberahq/rida/internal/backup"
	"github.com/suberahq/rida/internal/core"
	_ "github.com/suberahq/rida/internal/driver/all"
	"github.com/suberahq/rida/internal/policy"
	"github.com/suberahq/rida/internal/store"
)

// EventQueryProgress carries core.Progress to the UI.
const EventQueryProgress = "query:progress"

func init() {
	application.RegisterEvent[core.Progress](EventQueryProgress)
	application.RegisterEvent[store.HistoryEntry](EventHistoryAdded)
	application.RegisterEvent[ImportDropped](EventImportDropped)
	application.RegisterEvent[TestProgress](EventConnectionTest)
	application.RegisterEvent[int](EventCloseBlocked)
	application.RegisterEvent[ChatState](EventAskChat)
	application.RegisterEvent[bool](EventFullscreen)
	application.RegisterEvent[BackupProgress](EventBackupProgress)
	application.RegisterEvent[RestoreProgress](EventRestoreProgress)
	application.RegisterEvent[int](EventAgents)
	application.RegisterEvent[WriteRequest](EventAgentRequest)
	application.RegisterEvent[string](EventAgentOpen)
	application.RegisterEvent[string](EventSavedChanged)
}

// EventFullscreen tells the page the window went full screen (true) or
// back (false): on macOS the header then needs no room for the window
// buttons.
const EventFullscreen = "window:fullscreen"

// EventImportDropped carries a file dropped on the import page, read.
const EventImportDropped = "import:dropped"

// ImportDropped is a file dropped on the import page: read, or why not.
type ImportDropped struct {
	File  *ImportFile `json:"file"`
	Error string      `json:"error"`
}

// importDropTarget is the id of the import page's drop area.
const importDropTarget = "import-drop"

func main() {
	// `rida mcp` bridges an agent to the running app, and the other
	// commands run from a terminal; neither opens a window.
	if len(os.Args) > 1 && os.Args[1] == "mcp" {
		os.Exit(runMCP(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && isCLICommand(os.Args[1]) {
		os.Exit(runCLI(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
	}
	// Logs carry IDs, states and timings only: never SQL text, parameters,
	// passwords or connection strings.
	// The log viewer shows Rida's latest lines.
	activity := newActivityLog(2000)
	log := slog.New(activity.handler(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))

	dir, err := store.DefaultDir()
	if err != nil {
		log.Error("no config directory", "err", err)
		os.Exit(1)
	}
	conns, err := store.NewConnections(dir)
	if err != nil {
		log.Error("open connection store", "err", err)
		os.Exit(1)
	}

	history, err := store.NewHistory(dir, MaxHistory)
	if err != nil {
		log.Error("open query history", "err", err)
		os.Exit(1)
	}
	commits, err := store.NewCommits(dir, MaxCommits)
	if err != nil {
		log.Error("open kept commits", "err", err)
		os.Exit(1)
	}

	queriesDir, queriesShown, err := store.DefaultQueriesDir()
	if err != nil {
		log.Error("no home directory", "err", err)
		os.Exit(1)
	}
	saved := store.NewSavedQueries(queriesDir, queriesShown, dir)
	boardsDir, boardsShown, err := store.DefaultBoardsDir()
	if err != nil {
		log.Error("find the boards folder", "err", err)
		os.Exit(1)
	}
	boards := store.NewBoards(boardsDir, boardsShown)
	// Each connection keeps its saved queries and boards in a folder of
	// its own; those kept from before move there once.
	owners, err := saved.Migrate()
	if err != nil {
		log.Error("move saved queries into a folder per connection", "err", err)
	} else if moved, err := boards.Migrate(func(b store.BoardInfo) string { return boardOwner(b, owners) }); err != nil {
		log.Error("move boards into a folder per connection", "err", err)
	} else if len(owners) > 0 || moved > 0 {
		log.Info("saved queries and boards moved into a folder per connection", "queries", len(owners), "boards", moved)
	}
	migrationsDir, _ := store.DefaultMigrationsDir()
	undoDir, _ := store.DefaultUndoDir()
	backupsDir, _, _ := backup.Root()
	if backupsDir != "" {
		if n, err := backup.Migrate(backupsDir, store.ConnectionFolder); err != nil {
			log.Error("move backups into a folder per connection", "err", err)
		} else if n > 0 {
			log.Info("backups moved into a folder per connection", "backups", n)
		}
	}
	settingsFile, err := store.NewSettingsFile(dir)
	if err != nil {
		log.Error("open settings", "err", err)
		os.Exit(1)
	}
	settings := newSettingsService(settingsFile, dir, queriesShown)
	aiFile, err := store.NewAIFile(dir)
	if err != nil {
		log.Error("open AI settings", "err", err)
		os.Exit(1)
	}
	aiSettings := newAIService(aiFile, store.Keychain{})

	policiesFile, policiesShown, err := store.DefaultPoliciesFile()
	if err != nil {
		log.Error("no home directory", "err", err)
		os.Exit(1)
	}
	policyStore := store.NewPolicies(policiesFile, policiesShown)

	var app *application.App
	var policies *PolicyService
	recorder := newHistoryRecorder(history, func(e store.HistoryEntry) { app.Event.Emit(EventHistoryAdded, e) }, log)
	recorder.commits = commits
	mgr := core.NewManager(core.Options{
		OnProgress: func(p core.Progress) { app.Event.Emit(EventQueryProgress, p) },
		OnQueryEnd: recorder.record,
		Logger:     log,
		Policy:     func(sessionID string) (policy.Policy, bool) { return policies.forSession(sessionID) },
	})
	policies = &PolicyService{store: policyStore, conns: conns, history: recorder, mgr: mgr, log: log}
	ask := newAskService(mgr, aiSettings, recorder, func(c ChatState) { app.Event.Emit(EventAskChat, c) }, log)
	ask.saved, ask.boards, ask.policies = saved, boards, policies
	notesDir, notesShown, _ := store.DefaultNotesDir()
	notes := store.NewNotes(notesDir, notesShown)
	termUses := store.NewTermUses(dir)
	ask.notes, ask.uses = notes, termUses
	chats := store.NewChats(dir, store.MaxChats)
	ask.kept = chats
	bench := newBenchService(mgr, func() { app.Quit() })
	imports := &ImportService{mgr: mgr, history: recorder}
	backups := &BackupService{
		mgr: mgr, history: recorder, log: log,
		emit: func(p BackupProgress) { app.Event.Emit(EventBackupProgress, p) },
	}
	command, err := os.Executable()
	if err != nil {
		command = "rida"
	}
	agents := &AgentService{
		agents: store.NewAgents(dir), activity: store.NewAgentActivity(dir), approvals: store.NewApprovals(dir), conns: conns, secrets: store.Keychain{},
		mgr: mgr, history: recorder, policies: policies, ai: aiSettings, saved: saved, boards: boards, notes: notes, undoDir: undoDir,
		log: log, emit: func(name string, data any) { app.Event.Emit(name, data) },
		socket: MCPSocket(dir), command: command, masker: newMasker(),
	}
	// A request waiting while the window is in the background is told by
	// the system too, as Settings › Notify me says.
	notify := newNotifier(log)
	var win *application.WebviewWindow
	agents.notify = func(r WriteRequest) {
		st, err := settingsFile.Load()
		if err != nil || st.Notify == store.NotifyBadge || (win != nil && win.IsFocused()) {
			return
		}
		what := "a write"
		if r.Kind == RequestSchema {
			what = "a schema change"
		}
		body := r.Reason
		if body == "" {
			body = "It wants to make " + what + "."
		}
		notify.send(r.ID, r.AgentName+" needs approval on "+r.Connection, body, st.Notify == store.NotifyBannerSound)
	}
	notify.open = func(id string) {
		if win != nil {
			win.Show()
			win.UnMinimise()
			win.Focus()
		}
		app.Event.Emit(EventAgentOpen, id)
	}
	if err := agents.listen(); err != nil {
		log.Error("serve agents", "err", err)
	}
	settings.onBlocked = func(n int) { app.Event.Emit(EventCloseBlocked, n) }
	settings.quit = func() { app.Quit() }

	app = application.New(application.Options{
		Name:        "rida",
		Description: "AI-native database client",
		Services: []application.Service{
			application.NewService(&ConnectionService{
				mgr: mgr, conns: conns, secrets: store.Keychain{}, history: recorder, saved: saved, boards: boards, chats: chats,
				migrationsDir: migrationsDir, backupsDir: backupsDir, notes: notes, policies: policyStore, undoDir: undoDir,
				onTestStep: func(p TestProgress) { app.Event.Emit(EventConnectionTest, p) },
			}),
			application.NewService(&QueryService{mgr: mgr, history: recorder, policies: policies, undoDir: undoDir}),
			application.NewService(&HistoryService{h: history, commits: commits, history: recorder}),
			application.NewService(&SavedService{s: saved, boards: boards, history: recorder}),
			application.NewService(&BoardService{boards: boards, saved: saved, mgr: mgr, history: recorder}),
			application.NewService(&LogService{mgr: mgr, activity: activity}),
			application.NewService(imports),
			application.NewService(&CellService{}),
			application.NewService(settings),
			application.NewService(aiSettings),
			application.NewService(ask),
			application.NewService(&NotesService{
				mgr: mgr, history: recorder, notes: notes, uses: termUses, saved: saved, ai: aiSettings, log: log,
			}),
			application.NewService(&MonitorService{mgr: mgr, history: recorder, log: log}),
			application.NewService(&HealthService{mgr: mgr, history: recorder, sizes: store.NewDatabaseSizes(dir), log: log}),
			application.NewService(&ChangeService{
				mgr: mgr, history: recorder, saved: saved, conns: conns, secrets: store.Keychain{}, migrationsDir: migrationsDir, log: log,
				policies: policies,
			}),
			application.NewService(policies),
			application.NewService(agents),
			application.NewService(newAuditService(history, agents.approvals, agents)),
			application.NewService(notify),
			application.NewService(backups),
			application.NewService(&RestoreService{
				backups: backups, mgr: mgr, history: recorder, log: log,
				emit: func(p RestoreProgress) { app.Event.Emit(EventRestoreProgress, p) },
			}),
			application.NewService(bench),
		},
		Assets: application.AssetOptions{
			Handler: application.AssetFileServerFS(frontend.Assets()),
		},
		Mac: application.MacOptions{
			ApplicationShouldTerminateAfterLastWindowClosed: true,
		},
		// Changes not committed hold quitting until the window confirms.
		ShouldQuit: func() bool { return !settings.holdClose() },
	})

	win = app.Window.NewWithOptions(application.WebviewWindowOptions{
		Title: "Rida — the AI-native database client: fast, keyboard-first, and safe to hand to an agent",
		// Files can be dropped only on elements marked as drop targets: the
		// import page's.
		EnableFileDrop:   true,
		Width:            1280,
		Height:           800,
		MinWidth:         720,
		MinHeight:        480,
		BackgroundColour: application.NewRGB(24, 24, 27),
		URL:              "/",
		// On macOS Rida's header is the title bar: the window buttons sit in
		// it, and the header is where the window is dragged. Windows and
		// Linux keep the system's title bar.
		Mac: application.MacWindow{TitleBar: application.MacTitleBarHiddenInset},
	})
	win.OnWindowEvent(events.Common.WindowFullscreen, func(*application.WindowEvent) {
		app.Event.Emit(EventFullscreen, true)
	})
	win.OnWindowEvent(events.Common.WindowUnFullscreen, func(*application.WindowEvent) {
		app.Event.Emit(EventFullscreen, false)
	})
	win.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		if settings.holdClose() {
			e.Cancel()
		}
	})
	win.OnWindowEvent(events.Common.WindowFilesDropped, func(e *application.WindowEvent) {
		files := e.Context().DroppedFiles()
		target := e.Context().DropTargetDetails()
		if len(files) == 0 || target == nil || target.ElementID != importDropTarget {
			return
		}
		var out ImportDropped
		f, err := imports.Open(files[0])
		if err != nil {
			out.Error = err.Error()
		}
		out.File = f
		app.Event.Emit(EventImportDropped, out)
	})

	// The title bar follows the theme, from the start and as it changes.
	settings.onTheme = setAppearance
	app.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(*application.ApplicationEvent) {
		setAppearance(settings.theme())
	})

	if err := app.Run(); err != nil {
		log.Error("app exited", "err", err)
		os.Exit(1)
	}
}
