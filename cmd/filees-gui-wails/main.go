package main

import (
	"context"
	"embed"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	rootversion "filees"
	"filees/internal/explorermenu"
	"filees/internal/gui/clientactivation"
	"filees/internal/gui/platform"
	"filees/internal/gui/projectionmirror"
	"filees/internal/gui/reponames"
	"filees/pkg/clientprofile"
	contract "filees/pkg/contract/v1"
	"filees/pkg/ipcclient"
	"filees/pkg/localpin"
	"filees/pkg/opjournal"
	"filees/pkg/realmbranding"
	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

// version may be overridden by the trusted build pipeline through -ldflags
// -X. Native development builds fall back to the root VERSION embedded by
// the filees package instead of carrying a second hard-coded version.
var version string

func clientVersion() string {
	if candidate := strings.TrimSpace(version); candidate != "" {
		return candidate
	}
	return rootversion.Version()
}

// The complete frontend is embedded in the client executable. There is no
// Node/Vite build step: CSS and browser modules keep the shipping client
// independent of a second build toolchain.
//
//go:embed frontend
var frontend embed.FS

// appIcon is what Windows shows on the taskbar button and in Alt-Tab.
//
// It has to be handed to Wails explicitly because nothing else supplies it.
// The window code looks for icon resource 3 inside the executable first, and a
// Go binary carries no icon resource unless one is generated and linked in;
// only then does it fall back to application.Options.Icon. With neither, the
// taskbar entry appeared with no icon at all - present, blank, and no error
// anywhere to say why.
//
// Setting the option is the whole fix, and it avoids a generated .syso and the
// build-time tool that produces one. PNG rather than the .ico beside it:
// Windows takes icon *resource* bytes here, and an .ico file is a container
// with a directory in front of the images.
//
//go:embed assets/app-icon.png
var appIcon []byte

func main() {
	flags := flag.NewFlagSet("filees-gui-wails", flag.ContinueOnError)
	socket := flags.String("socket", ipcclient.DefaultSocketPath(), "ścieżka do gniazda IPC demona")
	activationRoot := flags.String("activation-state", clientprofile.DefaultRoot(), "katalog stanu aktywacji klienta")
	showVersion := flags.Bool("version", false, "pokaż wersję i zakończ")
	devtools := flags.Bool("devtools", false, "włącz narzędzia deweloperskie WebView")
	measureViews := flags.Bool("measure-view-delivery", false, "przez dwie minuty wypisuj na stderr liczniki wysyłki panelu, bez treści")
	measureFields := flags.Bool("measure-view-fields", false, "przez dwie minuty licz zmienione pola wysłanych widoków, bez wartości")
	flags.String("explorer-add", "", "dodaj wskazany folder przez menu Eksploratora")
	flags.String("explorer-detach", "", "odłącz wskazany folder, zachowując pliki")
	flags.String("explorer-download", "", "pobierz lokalnie folder wirtualny FileES")
	flags.String("explorer-release", "", "zwolnij lokalne miejsce folderu wirtualnego FileES")
	autostart := flags.String("autostart", "", "zarządzaj autostartem: status, enable albo disable")
	chooseChannel := flags.String("choose-update-channel", "", "choose initial update channel for this configuration file")
	replaceFrom := flags.String("replace-predecessor", "", "ask to remove the other FileES variant (msi or store) before starting")
	replaceConfig := flags.String("config", "", "this variant's configuration file; only with --replace-predecessor")
	if err := flags.Parse(os.Args[1:]); err != nil {
		os.Exit(2)
	}
	explorerRequested := false
	flags.Visit(func(value *flag.Flag) {
		if value.Name == "explorer-add" || value.Name == "explorer-detach" || value.Name == "explorer-download" || value.Name == "explorer-release" {
			explorerRequested = true
		}
	})
	if explorerRequested {
		request, err := explorermenu.Parse(os.Args[1:])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		queueExplorerRequest(request)
	}
	if *showVersion {
		fmt.Fprintln(os.Stdout, clientVersion())
		return
	}
	if *chooseChannel != "" {
		if err := runInitialChannelWindow(*chooseChannel); err != nil {
			fmt.Fprintln(os.Stderr, "filees-gui: update-channel:", err)
			os.Exit(1)
		}
		return
	}
	if *replaceFrom != "" || *replaceConfig != "" {
		if *replaceFrom == "" {
			fmt.Fprintln(os.Stderr, "filees-gui: --config is only accepted with --replace-predecessor")
			os.Exit(2)
		}
		if err := runReplacePredecessorWindow(*replaceFrom, *replaceConfig); err != nil {
			fmt.Fprintln(os.Stderr, "filees-gui: replace-predecessor:", err)
			os.Exit(1)
		}
		return
	}
	// The installer's last step, and no interface: answered before the
	// single-instance lock, so enabling autostart never depends on whether a
	// client happens to be running.
	if runAutostartMode(*autostart, *socket) {
		return
	}

	// Before anything takes the single-instance lock: if this start turns out
	// to be a second one, the client already running has to be allowed to come
	// forward, and only a process that owns the foreground can allow it.
	allowForegroundHandover()

	// Also before the lock: a restart starts its
	// replacement while it is still running, and the replacement must not
	// mistake it for a second click on the shortcut.
	if err := awaitReplacedInstance(); err != nil {
		opjournal.RecordFailure("interface", "Restart klienta nie doczekał się końca poprzedniej instancji", err)
	}

	daemon := ipcclient.New(*socket, "filees-gui-wails")
	mirror, mirrorErr := projectionmirror.Open(filepath.Join(filepath.Dir(*activationRoot), "projection-mirror"))
	if mirrorErr != nil {
		log.Printf("filees-gui-wails: projection mirror unavailable: %v", mirrorErr)
		mirror = nil
	}
	profiles, profileErr := clientprofile.List(*activationRoot)
	if profileErr != nil {
		log.Printf("filees-gui-wails: offline activation projection unavailable: %v", profileErr)
	}
	offlineActivations := make([]contract.ActivationStatus, 0, len(profiles))
	activeServerIDs := make([]string, 0, len(profiles))
	for _, profile := range profiles {
		displayName := profile.DisplayName
		if strings.TrimSpace(displayName) == "" {
			displayName = profile.ServerID
		}
		offlineActivations = append(offlineActivations, contract.ActivationStatus{
			ServerID: profile.ServerID, DisplayName: displayName, Address: profile.Address,
			ClientID: profile.ClientID, SSHPort: profile.SSHPort,
		})
		activeServerIDs = append(activeServerIDs, profile.ServerID)
	}
	if mirror != nil {
		if _, err := mirror.Prune(activeServerIDs); err != nil {
			log.Printf("filees-gui-wails: projection mirror prune: %v", err)
		}
	}
	pinStore, pinErr := localpin.Open(localpin.DefaultRoot())
	if pinErr != nil {
		log.Printf("filees-gui-wails: local PIN store unavailable: %v", pinErr)
		pinStore = nil
	}
	gui := newGUIServiceWithProjection(daemon, mirror, offlineActivations)
	// Domain sentences are the daemon's, read per locale over IPC. The reader
	// is attached before any window exists so the first error already renders
	// from the catalogue rather than from a second copy compiled in here.
	gui.setDomainCatalogues(newDomainCatalogues(daemon))
	settings := newSettingsService()
	settings.virtualClient, settings.gui = daemon, gui
	repository := newRepositoryService()
	// Names shown for repositories belong to this client alone; see repo_names.go.
	repoNames, repoNamesErr := reponames.Open(filepath.Join(filepath.Dir(*activationRoot), "gui", "repo-names.json"))
	if repoNamesErr != nil {
		log.Printf("filees-gui-wails: repository names: %v", repoNamesErr)
	}
	gui.attachRepoNames(repoNames, repository.renameContext)
	gui.attachLocalAllocation(filepath.Join(filepath.Dir(*activationRoot), "gui", "local-allocation.json"))
	prompts := newPromptService()
	promptBridge := newPromptBridge(prompts)
	progress := newProgressService()
	gui.attachProgress(progress)
	pairing := newPairingService()
	// Wehikuł czasu talks to the daemon itself; refusals render through the
	// same domain catalogue as every other daemon sentence.
	timeMachine := newTimeMachineService(daemon, gui.Snapshot, gui.domainMessage, gui.localizeText)
	// "Browse on the server" (implementation notes (not distributed)) is
	// built the same way: its own window, talking to the daemon itself.
	headBrowser := newHeadBrowserService(daemon, gui.Snapshot, gui.domainMessage, gui.localizeText)
	headBrowser.confirm = prompts.Confirm
	headBrowser.beginDisplayCall = gui.beginDisplayCall
	gui.explorerFolder = func(ctx context.Context, request explorermenu.Request) {
		finish, err := gui.beginDisplayCall()
		if err != nil {
			return // Display recovery must not admit or replay a gesture.
		}
		defer finish()
		err = headBrowser.explorerFolder(request)
		if err != nil {
			_ = prompts.ShowInfo(ctx, platform.InfoRequest{Title: gui.localizeText("repository.title", "Folder FileES"), Text: err.Error()})
		}
	}
	timeMachine.beginDisplayCall = gui.beginDisplayCall
	restartRequested := make(chan struct{}, 1)

	host := application.New(application.Options{
		Name:        "FileES Wails",
		Description: "Klient FileES z interfejsem Wails",
		Icon:        appIcon,
		// One interface per login session. A second launch raises the running
		// panel instead of starting a client that shows nothing.
		SingleInstance: singleInstanceOptions(),
		Services: []application.Service{
			application.NewService(gui),
			application.NewService(settings),
			application.NewService(repository),
			application.NewService(promptBridge),
			application.NewService(newPairingBridge(pairing)),
			application.NewService(timeMachine),
			application.NewService(headBrowser),
		},
		Assets: application.AssetOptions{
			Handler:        application.BundledAssetFileServer(frontend),
			DisableLogging: true,
		},
		Mac: application.MacOptions{
			ApplicationShouldTerminateAfterLastWindowClosed: false,
		},
		Windows: application.WindowsOptions{DisableQuitOnLastWindowClosed: true},
		Linux:   application.LinuxOptions{DisableQuitOnLastWindowClosed: true},
	})
	darkTheme := systemPrefersDark(host.Env.IsDarkMode())
	themeJS := systemThemeScript(darkTheme) + systemLanguageScript(systemLanguages())
	themeBackground := systemThemeBackground(darkTheme)
	settings.attachEmitter(host.Event)
	repository.attachEmitter(host.Event)
	prompts.attachEmitter(host.Event)
	progress.attachEmitter(host.Event)
	pairing.attachEmitter(host.Event)
	timeMachine.attachEmitter(host.Event)
	headBrowser.attachEmitter(host.Event)

	mainWindow := host.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:             "filees-main",
		Title:            "FileES",
		URL:              "/",
		Width:            1180,
		Height:           780,
		MinWidth:         820,
		MinHeight:        620,
		Frameless:        true,
		JS:               themeJS,
		BackgroundColour: themeBackground,
		DevToolsEnabled:  *devtools,
		Windows: application.WindowsWindow{
			NonClientRegionSupport: true,
		},
	})
	gui.attachEmitter(&dashboardEmitter{global: host.Event, dispatch: mainWindow.DispatchWailsEvent})
	gui.trackDashboard(host, mainWindow)
	headBrowser.showProgress = func(ctx context.Context, request platform.ProgressRequest) (func(), error) {
		close, err := progress.ShowProgress(ctx, request)
		if err == nil {
			mainWindow.Show()
			mainWindow.UnMinimise()
			mainWindow.Focus()
		}
		return close, err
	}
	headBrowser.folderComplete = func(ctx context.Context, action string, completed, total int64) {
		_ = prompts.ShowInfo(ctx, folderCompletionInfo(action, completed, total))
	}
	settingsWindow := host.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:             "filees-settings",
		Title:            "Ustawienia FileES",
		URL:              "/settings.html",
		Width:            940,
		Height:           720,
		MinWidth:         760,
		MinHeight:        560,
		Frameless:        true,
		Hidden:           true,
		JS:               themeJS,
		BackgroundColour: themeBackground,
		DevToolsEnabled:  *devtools,
		Windows: application.WindowsWindow{
			NonClientRegionSupport: true,
		},
	})
	repositoryWindow := host.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:             "filees-repository",
		Title:            "Działania folderu FileES",
		URL:              "/repository.html",
		Width:            1040,
		Height:           720,
		MinWidth:         780,
		MinHeight:        560,
		Frameless:        true,
		Hidden:           true,
		JS:               themeJS,
		BackgroundColour: themeBackground,
		DevToolsEnabled:  *devtools,
		Windows: application.WindowsWindow{
			NonClientRegionSupport: true,
		},
	})
	promptWindow := host.Window.NewWithOptions(application.WebviewWindowOptions{
		Name: "filees-prompt", Title: "FileES", URL: "/prompt.html",
		Width: 640, Height: 430, MinWidth: 520, MinHeight: 340,
		Frameless: true, Hidden: true, AlwaysOnTop: true, DisableResize: true,
		JS: themeJS, BackgroundColour: themeBackground,
		DevToolsEnabled: *devtools,
		Windows:         application.WindowsWindow{NonClientRegionSupport: true},
	})
	pairingWindow := host.Window.NewWithOptions(application.WebviewWindowOptions{
		Name: "filees-pairing", Title: "Sparuj urządzenie mobilne — FileES", URL: "/pairing.html",
		Width: 520, Height: 620, MinWidth: 480, MinHeight: 560,
		Frameless: true, Hidden: true, AlwaysOnTop: true, DisableResize: true,
		JS: themeJS, BackgroundColour: themeBackground,
		DevToolsEnabled: *devtools,
		Windows:         application.WindowsWindow{NonClientRegionSupport: true},
	})
	timeMachineWindow := host.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:             "filees-timemachine",
		Title:            "Pliki w czasie — FileES",
		URL:              "/timemachine.html",
		Width:            1320,
		Height:           880,
		MinWidth:         900,
		MinHeight:        640,
		Frameless:        true,
		Hidden:           true,
		JS:               themeJS,
		BackgroundColour: themeBackground,
		DevToolsEnabled:  *devtools,
		Windows: application.WindowsWindow{
			NonClientRegionSupport: true,
		},
	})
	headBrowserWindow := host.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:             "filees-head-browser",
		Title:            "Przeglądaj na serwerze — FileES",
		URL:              "/headbrowser.html",
		Width:            1040,
		Height:           760,
		MinWidth:         720,
		MinHeight:        520,
		Frameless:        true,
		Hidden:           true,
		JS:               themeJS,
		BackgroundColour: themeBackground,
		DevToolsEnabled:  *devtools,
		Windows: application.WindowsWindow{
			NonClientRegionSupport: true,
		},
	})
	settings.attachPresentation(func() {
		settingsWindow.Show()
		settingsWindow.Center()
		settingsWindow.Focus()
	}, func() { settingsWindow.Hide() })
	settingsWindow.RegisterHook(events.Common.WindowClosing, func(event *application.WindowEvent) {
		event.Cancel()
		settings.Cancel()
	})
	repository.attachPresentation(func() {
		repositoryWindow.Show()
		repositoryWindow.Center()
		repositoryWindow.Focus()
	}, func() { repositoryWindow.Hide() })
	repositoryWindow.RegisterHook(events.Common.WindowClosing, func(event *application.WindowEvent) {
		event.Cancel()
		repository.Cancel()
	})
	prompts.attachPresentation(func() {
		promptWindow.SetSize(640, promptWindowHeight(prompts.Snapshot()))
		promptWindow.Show()
		promptWindow.Center()
		promptWindow.Focus()
	}, func() { promptWindow.Hide() })
	promptWindow.RegisterHook(events.Common.WindowClosing, func(event *application.WindowEvent) {
		event.Cancel()
		prompts.Cancel()
	})
	pairing.attachPresentation(func() {
		pairingWindow.Show()
		pairingWindow.Center()
		pairingWindow.Focus()
	}, func() { pairingWindow.Hide() })
	pairingWindow.RegisterHook(events.Common.WindowClosing, func(event *application.WindowEvent) {
		event.Cancel()
		pairing.Cancel()
	})
	timeMachine.attachPresentation(func() {
		timeMachineWindow.Show()
		timeMachineWindow.UnMinimise()
		timeMachineWindow.Focus()
	}, func() { timeMachineWindow.Hide() })
	headBrowser.attachPresentation(func() {
		headBrowserWindow.Show()
		headBrowserWindow.UnMinimise()
		headBrowserWindow.Focus()
	}, func() { headBrowserWindow.Hide() })
	headBrowserWindow.RegisterHook(events.Common.WindowClosing, func(event *application.WindowEvent) {
		// Closing only hides; a path being brought in belongs to the daemon.
		event.Cancel()
		headBrowserWindow.Hide()
	})
	timeMachineWindow.RegisterHook(events.Common.WindowClosing, func(event *application.WindowEvent) {
		// Closing only hides. An export already confirmed belongs to the daemon
		// and keeps running; reopening the window shows its state again.
		event.Cancel()
		timeMachineWindow.Hide()
	})

	nativePicker := newWailsFolderPicker(host.Dialog)
	timeMachine.attachPicker(wailsHistoryPicker(nativePicker))
	shouts := shoutAdapter{client: daemon}
	realmGrants := realmGrantAdapter{client: daemon}
	branding := realmBrandingAdapter{client: daemon, changed: func(serverID string, value realmbranding.Branding) {
		gui.rememberCurrentRealmBranding(serverID, value.LeadingColor)
	}}
	actionPlatform := newActionPlatform()
	restartGUI := func() {
		select {
		case restartRequested <- struct{}{}:
		default:
		}
		host.Quit()
	}
	headBrowser.attachPlatform(wailsHistoryPicker(nativePicker), actionPlatform.OpenFolder)
	actionController := configureActions(
		gui, daemon, reservationAdapter{client: daemon}, lockReleaseAdapter{client: daemon}, stackLifecycleAdapter{client: daemon}, updateAdapter{client: daemon}, clientactivation.New(daemon, *activationRoot).WithFailureReporter(func(step string, err error) {
			// The interface records only what the daemon cannot: that the call
			// to it did not come back. Wired here because internal/gui must not
			// reach the engine, and the operational log is an engine concern.
			opjournal.RecordFailure("activation", "Interfejs nie doczekał się odpowiedzi demona podczas aktywacji ("+step+")", err)
		}), pinStore, mobilePairingAdapter{text: gui.localizeText, client: daemon, pinStore: pinStore, prompter: prompts, presenter: pairing, servers: func() []PromptOption { return pairingServerOptions(gui.Snapshot()) }}, shouts, intentResolverAdapter{client: daemon}, shouts, realmAliasAdapter{client: daemon}, realmGrants, repositoryRealmGrantBrowserAdapter{service: repository, prompter: prompts}, branding,
		settingsBrowserRouter{server: settingsBrowserAdapter{service: settings}, repository: repositorySettingsBrowserAdapter{service: repository}},
		sessionTimeoutAdapter{client: daemon}, repositoryPublicShareBrowserAdapter{service: repository}, publicShareAdapter{client: daemon}, repositoryUploadChannelBrowserAdapter{service: repository}, uploadChannelAdapter{client: daemon}, repositoryQuarantineBrowserAdapter{service: repository}, quarantineAdapter{client: daemon}, timeMachineBrowserAdapter{service: timeMachine}, repositoryShelfBrowserAdapter{service: repository}, shelfAdapter{client: daemon}, repositoryCreateAdapter{client: daemon}, repositoryAttachAdapter{client: daemon}, repositoryLocateAdapter{client: daemon}, repositoryRelocateAdapter{client: daemon}, repositoryDetachAdapter{client: daemon}, repositoryLifecycleRepairAdapter{client: daemon}, repositoryDumpLoadAdapter{client: daemon}, serverDetachAdapter{client: daemon}, realmRemovalAdapter{client: daemon}, recoveryDownloadAdapter{client: daemon}, recoveryDismissAdapter{client: daemon}, unportableRenameAdapter{client: daemon}, consentPromptAdapter{prompter: prompts}, actionPlatform, nativePicker, nativePicker, prompts,
		restartGUI,
		host.Quit,
	)

	// ApplicationStarted precedes WebView2 controller creation. Explorer's
	// first gesture can open a prompt immediately, so wait for that window.
	var explorerRuntimeOnce sync.Once
	mainProgressReady := make(chan struct{})
	var mainProgressReadyOnce sync.Once
	promptWindow.OnWindowEvent(events.Common.WindowRuntimeReady, func(_ *application.WindowEvent) {
		explorerRuntimeOnce.Do(func() {
			go func() {
				// Folder actions also raise the main window's progress overlay.
				// Do not start a cold Explorer gesture before its WebView exists.
				select {
				case <-mainProgressReady:
					gui.runExplorerRequests(host.Context())
				case <-host.Context().Done():
				}
			}()
			go gui.runAnchorConsents(host.Context(), daemon, prompts, actionPlatform)
		})
	})
	host.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(_ *application.ApplicationEvent) {
		if *measureViews || *measureFields {
			gui.startDeliveryMeter(host.Context(), os.Stderr, *measureFields)
		}
		go gui.run(host.Context())
		if actionController != nil {
			go actionController.Run(host.Context())
			go watchDisplayHealth(host.Context(), *activationRoot, gui, actionPlatform, func() bool {
				// A visible secondary window may contain unsent form data or a
				// direct service call. Never erase it during automatic recovery.
				for _, window := range []*application.WebviewWindow{settingsWindow, repositoryWindow, promptWindow, pairingWindow, timeMachineWindow, headBrowserWindow} {
					if window.IsVisible() {
						return false
					}
				}
				if !gui.actionAdmission.TryLock() {
					return false
				}
				defer gui.actionAdmission.Unlock()
				if len(progress.Snapshot().Items) != 0 {
					return false
				}
				ctx, cancel := context.WithTimeout(host.Context(), time.Second)
				defer cancel()
				if !actionController.PauseIfIdle(ctx) {
					return false
				}
				gui.recoveringDisplay = true
				return true
			}, restartGUI)
		}
	})
	host.Event.OnApplicationEvent(events.Common.ThemeChanged, func(event *application.ApplicationEvent) {
		dark := systemPrefersDark(event.Context().IsDarkMode())
		applySystemTheme(dark, mainWindow, settingsWindow, repositoryWindow, promptWindow, pairingWindow, timeMachineWindow)
	})
	// The small icon waits for the window itself, not for the application.
	//
	// It was applied at ApplicationStarted first, and the journal said exactly
	// what happened: "the window has no native handle yet". The application has
	// started before any window is realised, so WM_SETICON had nowhere to go and
	// Alt-Tab kept the default glyph. WindowRuntimeReady is the first moment the
	// handle is real.
	//
	// Recorded rather than printed if it still fails: the interface's stderr
	// goes nowhere in a desktop install, which is how an activation once stalled
	// for twenty minutes with the reason known and written to nothing.
	var smallIconOnce sync.Once
	mainWindow.RegisterHook(events.Common.WindowRuntimeReady, func(_ *application.WindowEvent) {
		mainProgressReadyOnce.Do(func() { close(mainProgressReady) })
		smallIconOnce.Do(func() {
			if err := applySmallWindowIcon(mainWindow, appIcon); err != nil {
				opjournal.RecordFailure("interface", "Okno nie dostało małej ikony (Alt-Tab, pasek tytułu)", err)
			}
		})
		// A second launch may arrive while the native window exists but its
		// WebView2 controller does not. Do not focus it before RuntimeReady.
		setMainPanelRaiser(func() {
			mainWindow.Show()
			mainWindow.UnMinimise()
			mainWindow.Focus()
		})
	})
	configureWailsTray(host, mainWindow, gui, actionPlatform, func(language nativeLanguage) {
		settingsWindow.SetTitle(language.text("window.settings"))
		repositoryWindow.SetTitle(language.text("window.repository"))
		pairingWindow.SetTitle(language.text("window.pairing"))
		timeMachineWindow.SetTitle(language.text("window.timeMachine"))
	})

	if err := host.Run(); err != nil {
		if dir, dirErr := opjournal.Dir(); dirErr == nil {
			recordDisplayHealth(dir, "host_run_failed", err.Error())
		}
		log.Fatal(err)
	}
	select {
	case <-restartRequested:
		if err := restartCurrentProcess(explorermenu.WithoutRequest(os.Args)); err != nil {
			if dir, dirErr := opjournal.Dir(); dirErr == nil {
				recordDisplayHealth(dir, "restart_failed", err.Error())
			}
			log.Printf("filees-gui-wails: restart: %v", err)
		}
	default:
	}
}

func systemPrefersDark(wailsDark bool) bool {
	if wailsDark || runtime.GOOS != "linux" {
		return wailsDark
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, "gsettings", "get", "org.gnome.desktop.interface", "color-scheme").Output()
	return err == nil && linuxColorSchemeIsDark(string(output))
}

func linuxColorSchemeIsDark(value string) bool {
	return strings.EqualFold(strings.Trim(strings.TrimSpace(value), "'\""), "prefer-dark")
}

func systemThemeScript(dark bool) string {
	theme := "light"
	if dark {
		theme = "dark"
	}
	return fmt.Sprintf(`window.fileesApplySystemTheme?window.fileesApplySystemTheme(%q):document.documentElement.dataset.systemTheme=%q;`, theme, theme)
}

func systemThemeBackground(dark bool) application.RGBA {
	if dark {
		return application.NewRGB(0x07, 0x10, 0x1d)
	}
	return application.NewRGB(0xed, 0xf2, 0xf6)
}

func applySystemTheme(dark bool, windows ...*application.WebviewWindow) {
	script := systemThemeScript(dark)
	background := systemThemeBackground(dark)
	for _, window := range windows {
		window.SetBackgroundColour(background)
		window.ExecJS(script)
	}
}
