// Command app is the Rida desktop application.
package main

import (
	"log/slog"
	"os"

	"github.com/wailsapp/wails/v3/pkg/application"

	"github.com/suberahq/rida/frontend"
	"github.com/suberahq/rida/internal/core"
	_ "github.com/suberahq/rida/internal/driver/all"
	"github.com/suberahq/rida/internal/store"
)

// EventQueryProgress carries core.Progress to the UI.
const EventQueryProgress = "query:progress"

func init() {
	application.RegisterEvent[core.Progress](EventQueryProgress)
	application.RegisterEvent[store.HistoryEntry](EventHistoryAdded)
}

func main() {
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

	queriesDir, queriesShown, err := store.DefaultQueriesDir()
	if err != nil {
		log.Error("no home directory", "err", err)
		os.Exit(1)
	}
	saved := store.NewSavedQueries(queriesDir, queriesShown, dir)

	var app *application.App
	recorder := newHistoryRecorder(history, func(e store.HistoryEntry) { app.Event.Emit(EventHistoryAdded, e) }, log)
	mgr := core.NewManager(core.Options{
		OnProgress: func(p core.Progress) { app.Event.Emit(EventQueryProgress, p) },
		OnQueryEnd: recorder.record,
		Logger:     log,
	})
	bench := newBenchService(mgr, func() { app.Quit() })

	app = application.New(application.Options{
		Name:        "rida",
		Description: "AI-native database client",
		Services: []application.Service{
			application.NewService(&ConnectionService{mgr: mgr, conns: conns, secrets: store.Keychain{}, history: recorder}),
			application.NewService(&QueryService{mgr: mgr, history: recorder}),
			application.NewService(&HistoryService{h: history}),
			application.NewService(&SavedService{s: saved}),
			application.NewService(&LogService{mgr: mgr, activity: activity}),
			application.NewService(bench),
		},
		Assets: application.AssetOptions{
			Handler: application.AssetFileServerFS(frontend.Assets()),
		},
		Mac: application.MacOptions{
			ApplicationShouldTerminateAfterLastWindowClosed: true,
		},
	})

	app.Window.NewWithOptions(application.WebviewWindowOptions{
		Title:            "Rida",
		Width:            1280,
		Height:           800,
		MinWidth:         720,
		MinHeight:        480,
		BackgroundColour: application.NewRGB(24, 24, 27),
		URL:              "/",
	})

	if err := app.Run(); err != nil {
		log.Error("app exited", "err", err)
		os.Exit(1)
	}
}
