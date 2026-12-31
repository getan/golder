// Package mygoui is the Golder desktop window, drawn with MyGo's native UI.
// It consumes appsession.Controller and holds no agent logic of its own: the
// view renders a snapshot, applies ordered events, and calls typed commands.
package mygoui

import (
	"context"
	"errors"
	"fmt"
	"log"
	"runtime"
	"strings"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
	"github.com/egoist/mygo/ui/markdown"

	"github.com/getan/golder/gui/appsession"
	"github.com/getan/golder/gui/terminalaccess"
	"github.com/getan/golder/internal/computersetup"
	"github.com/getan/golder/internal/computeruse"
	"github.com/getan/golder/internal/extensions"
	"github.com/getan/golder/internal/hostdeps"
	"github.com/getan/golder/internal/manager"
	"github.com/getan/golder/internal/remotecontrol"
)

// App is the window's state. Everything here is read and written on MyGo's
// main thread, except the controller event pump, which enters through
// Window.Update.
type App struct {
	ctrl *appsession.Controller
	hub  *appsession.SessionHub
	win  *mygo.Window

	mdTheme *markdown.Theme
	mdBase  ui.Theme

	items                 []appsession.Item
	index                 map[string]int
	list                  *transcriptWindow
	transcriptRows        []transcriptRow
	transcriptRowsItems   int
	transcriptRowsPending int
	transcriptRowsDirty   bool
	latestTodoKey         string

	thinkingOpen            map[string]bool
	toolOpen                map[string]bool
	thinkingAuto            map[string]bool
	toolAuto                map[string]bool
	toolPinned              map[string]bool
	toolOutputCache         map[string]toolOutputCacheEntry
	approvalOpen            map[string]bool
	approvalReveal          string
	exploreCache            map[string]explorePresentationCache
	transcriptStart         int
	transcriptHistoryPinned bool
	unseenHintUntil         time.Time
	unseenHintNotified      bool
	todoHintUntil           time.Time
	todoHintNotifiedAt      time.Time

	draft               string
	attachments         []appsession.UserAttachment
	clipboardImage      func() []byte
	pastedImageSequence uint64
	drafts              map[string]sessionDraft
	history             promptHistory
	historyNav          promptHistoryCursor
	historyCaretText    string
	historyCaretPending bool
	queueEditID         string
	queueEditText       string
	focusComposer       bool
	snapshotSeq         uint64

	status            appsession.Status
	swarmView         manager.WorkspaceView
	swarmPanelOpen    bool
	swarmBusy         bool
	swarmWakeBusy     bool
	swarmPollCancel   context.CancelFunc
	swarmPollSeq      uint64
	project           string
	selectedProject   string
	projects          []appsession.ProjectFolder
	sessions          []appsession.SessionSummary
	sidebarData       sidebarSnapshot
	sessionsCancel    context.CancelFunc
	sessionsAgain     bool
	pending           []appsession.ApprovalView
	showArchived      bool
	sidebarClosed     bool
	sidebarSize       float32
	rightSplit        float32
	rightStackSplit   float32
	rightPreferred    rightPanel
	titleActionsUsed  map[string]bool
	updateBusy        bool
	updatePhase       string
	updateTag         string
	updateError       string
	updatePackage     guiDownload
	updatePath        string
	updateProgress    int
	updateReceived    int64
	updateDialogOpen  bool
	updateQuitConfirm bool
	updateAfterCheck  bool
	updateCancel      context.CancelFunc
	updateSeq         uint64
	renameOpen        bool
	renameID          string
	renameDraft       string
	deleteOpen        bool
	deleteID          string
	deleteTitle       string

	updateMonitorCancel context.CancelFunc

	banner    string
	bannerErr bool

	remoteOpen        bool
	remoteBusy        bool
	remoteErr         string
	remoteServer      *remotecontrol.SecureServer
	remoteCtrl        *appsession.Controller
	remoteQR          *ui.Bitmap
	remotePair        *remotecontrol.PairRequest
	remoteRelease     func()
	remoteStartCancel context.CancelFunc
	remoteStartSeq    uint64
	browserResumeBusy string
	browserResumeNote string
	browserResumeSeq  uint64

	modelOpen         bool
	modelQuery        string
	models            []appsession.ModelOption
	modelsErr         string
	modelsReady       bool
	modelRequest      uint64
	providerSelection string
	providers         []string

	permOpen bool

	settingsOpen   bool
	settingsTab    int
	settings       appsession.ProviderSettings
	settingsEdit   appsession.ProviderSettingsEdit
	settingsModels []string
	settingsErr    string
	settingsNote   string
	deps           []hostdeps.Status
	depsAt         time.Time
	settingsBusy   bool
	proxySettings  appsession.ProxySettings
	proxyErr       string
	proxyNote      string
	searchSettings appsession.SearchSettings
	searchErr      string
	searchNote     string
	ttySessions    []appsession.TTYSummary
	display        appsession.DisplaySettings
	displayErr     string
	displayNote    string

	extension                  appsession.LarkExtensionSettings
	extensionDocx              appsession.DocxExtensionSettings
	marketPackages             []extensions.PackageView
	marketSelected             string
	docxProgress               string
	extensionSources           []appsession.ExtensionSourceView
	extensionEdit              appsession.LarkExtensionEdit
	extensionDomains           map[string]bool
	extensionBusy              bool
	extensionCLIInstall        *officialCLIInstallState
	extensionErr               string
	extensionNote              string
	extensionAuthURL           string
	extensionAuthCode          string
	extensionAuthQR            *ui.Bitmap
	extensionLarkVerified      bool
	extensionProjectVerified   bool
	extensionLarkStatus        string
	extensionLarkMissingScopes []string
	extensionProjectStatus     string
	extensionStatusStarted     bool
	extensionStatusCancel      context.CancelFunc
	extensionStatusSeq         uint64
	extensionConfirm           string
	extensionSourceConfirm     string
	extensionCancel            context.CancelFunc
	mcpAdd                     *mcpAddForm // transient operator-only input
	mcpOAuth                   *guiMCPAuthorization
	mcpRemove                  *mcpRemoveState
	mcpApproval                *mcpRemoveState
	mcpToolsID                 string

	paletteOpen  bool
	paletteQuery string
	paletteSel   int
	actions      []appsession.Action

	terminalOpen         bool
	terminalSeq          uint64
	terminals            map[terminalScope]*terminalProject
	terminalAccess       *terminalaccess.Registry
	terminalAgentSeq     uint64
	terminalAgents       map[*appsession.Controller]*terminalAgent
	terminalGrantPane    *terminalPane
	terminalGrantAgent   *terminalAgent
	terminalGrantRead    bool
	terminalGrantOpen    bool
	terminalClosePane    *terminalPane
	terminalCloseOpen    bool
	terminalRenamePane   *terminalPane
	terminalRenameDraft  string
	terminalRenameOpen   bool
	terminalExitOpen     bool
	terminalExitApproved bool
	terminalShuttingDown bool
	terminalShutdownDone bool
	fileDialog           fileDialogState

	changesOpen    bool
	changesView    appsession.ChangeView
	changes        appsession.Changes
	changesErr     string
	changesLoading bool
	fileDiff       appsession.FileDiff
	diffLoading    bool
	diffRequest    uint64
	// changesRequest discards a status load that a session switch made stale.
	changesRequest uint64
	diffCancel     context.CancelFunc
	diffSel        int
	diff           *editor.DiffState
	gitStates      map[string]*gitPanelState

	filesOpen        bool
	fileEntries      map[string][]appsession.ProjectFileEntry
	fileLoading      map[string]bool
	fileDirectory    string
	fileRoot         string
	fileStates       map[string]fileExplorerSnapshot
	fileShowHidden   bool
	fileGeneration   uint64
	fileSelected     string
	filePreview      appsession.ProjectFilePreview
	filePretty       bool
	filePreviewBusy  bool
	fileEditor       *editor.State
	fileSavedVersion uint64
	fileSaving       bool
	filesErr         string

	browsers            []appsession.BrowserPreview
	browserOpen         bool
	browserPanelOpen    bool
	browserCloseConfirm bool
	browserSession      *browserSessionView
	browserState        *browserWindowState
	browserCancel       context.CancelFunc

	computerOpen             bool
	computerPickerOpen       bool
	computerBusy             bool
	computerError            string
	computerPermission       computeruse.PermissionState
	computerPermissionNote   string
	computerSetup            *computersetup.Setup
	computerSession          *computeruse.Session
	computerSuggested        string
	computerRequestPicker    bool
	computerFrame            *ui.Bitmap
	computerFrameInfo        computeruse.Frame // metadata only; PNG lives in the local preview
	computerFrameChangedAt   time.Time
	computerTextDraft        string
	computerInputBusy        bool
	computerInputStop        context.CancelFunc
	computerInputSeq         uint64
	computerPreviewSeq       uint64
	computerCandidate        *ui.Bitmap
	computerCandidateID      string
	computerCandidateTarget  string
	computerCandidateSession string
	computerCandidateControl bool
	computerPreviewFailed    bool
	computerSkipPreview      bool
	computerPreviewStop      context.CancelFunc
	computerSetupStop        context.CancelFunc
	computerSetupSeq         uint64
}

type sessionDraft struct {
	text        string
	attachments []appsession.UserAttachment
	list        *transcriptWindow
	historyNav  promptHistoryCursor
	tail        appsession.Item
}

// New builds the app around an opened controller.
func New(ctrl *appsession.Controller) *App {
	display, displayErr := appsession.LoadDisplaySettings()
	// Install the desktop search-key lookup before any session creates a tool.
	_, _ = appsession.LoadSearchSettings()
	a := &App{
		ctrl:            ctrl,
		hub:             appsession.NewSessionHub(ctrl),
		drafts:          make(map[string]sessionDraft),
		index:           map[string]int{},
		thinkingOpen:    map[string]bool{},
		toolOpen:        map[string]bool{},
		thinkingAuto:    map[string]bool{},
		toolAuto:        map[string]bool{},
		toolPinned:      map[string]bool{},
		toolOutputCache: map[string]toolOutputCacheEntry{},
		approvalOpen:    map[string]bool{},
		exploreCache:    map[string]explorePresentationCache{},
		fileEntries:     map[string][]appsession.ProjectFileEntry{},
		fileLoading:     map[string]bool{},
		display:         display,
		sidebarSize:     sidebarWidth,
	}
	if displayErr != nil {
		a.displayErr = displayErr.Error()
	}
	a.applySnapshot(ctrl.Snapshot())
	return a
}

// Run opens the window and runs the app until the last window closes.
func (a *App) Run() error {
	// Windows shows no menu bar: File › Exit was the only item that did anything
	// there, and it duplicates the close button, which already runs the guarded
	// shutdown. Text editing does not depend on it — the editor keymap and the
	// rich text input handle their own editing keys. macOS keeps its menu bar,
	// where the app menu is the only way to quit.
	if runtime.GOOS == "windows" {
		mygo.App.SetMenu(nil)
	} else {
		mygo.App.SetMenu(mygo.NewMenu(desktopMenuItems(runtime.GOOS, func() {
			if a.win != nil {
				a.win.Close()
			}
		})))
	}
	mygo.App.OnActivate(func(bool) {
		if a.win == nil {
			return
		}
		if runtime.GOOS == "darwin" {
			mygo.App.Show()
		}
		revealMainWindow(a.win)
	})
	mygo.App.WhenReady(func() {
		a.win = mygo.NewWindow(mygo.WindowOptions{
			Title:     "Golder",
			Width:     1180,
			Height:    780,
			MinWidth:  860,
			MinHeight: 560,
			StateKey:  "golder-gui-main",
			Content:   ui.View(a.view),
		})
		a.win.OnClose(func(event *mygo.CloseEvent) {
			if a.deferCloseForFileDialog() {
				event.PreventDefault()
				return
			}
			if !a.terminalExitApproved && a.hasRunningTerminals() {
				event.PreventDefault()
				a.terminalExitOpen = true
				a.win.Invalidate()
				return
			}
			if !a.terminalShutdownDone {
				event.PreventDefault()
				a.stopGUIUpdateMonitor()
				a.cancelGUIUpdate()
				a.beginTerminalShutdown()
			}
		})
		a.win.OnClosed(func() {
			if a.sessionsCancel != nil {
				a.sessionsCancel()
				a.sessionsCancel = nil
			}
			a.stopGUIUpdateMonitor()
			a.cancelGUIUpdate()
			a.stopRemoteControl()
			authBusy := a.mcpOAuth != nil && a.mcpOAuth.cancel != nil || a.extensionCancel != nil
			if a.mcpOAuth != nil && a.mcpOAuth.cancel != nil {
				a.mcpOAuth.cancel()
			}
			if a.extensionCancel != nil {
				a.extensionCancel()
			}
			a.cancelOfficialCLIInstall()
			if a.diffCancel != nil {
				a.diffCancel()
				a.diffCancel = nil
			}
			a.resetBrowserSession()
			a.stopComputer()
			a.closeTerminals()
			if authBusy {
				// Authorization teardown may need the UI thread to destroy its
				// private web view. Do not block that thread waiting for the hub.
				go func() { _ = a.hub.Close() }()
			} else {
				_ = a.hub.Close()
			}
		})
		a.registerTerminalAgent(a.ctrl)
		go a.pump()
		a.refreshProjects()
		a.refreshSessions()
		a.refreshChanges()
		a.startModelRefresh()
		a.startBrowserSession()
		a.startGUIUpdateMonitor()
	})
	return mygo.App.Run()
}

type mainWindowDisplay interface {
	IsMinimized() bool
	Restore()
	IsVisible() bool
	Show()
	Focus()
}

// revealMainWindow brings the existing main window back after a Dock/taskbar
// activation without a visible window (minimized, hidden, or behind others).
func revealMainWindow(win mainWindowDisplay) {
	if win == nil {
		return
	}
	if win.IsMinimized() {
		win.Restore()
	}
	if !win.IsVisible() {
		win.Show()
	}
	win.Focus()
}

// pump delivers events from all live session controllers onto the main thread.
func (a *App) pump() {
	for {
		select {
		case <-a.hub.Done():
			return
		case ev := <-a.hub.Events():
			win := a.win
			if win != nil {
				// Drain only events already waiting. Never delay the first token
				// for a timer or drop intermediate approval and session events.
				batch := make([]appsession.SessionEvent, 1, 1+min(len(a.hub.Events()), 63))
				batch[0] = ev
				for len(batch) < cap(batch) {
					batch = append(batch, <-a.hub.Events())
				}
				win.Update(func() {
					for _, message := range batch {
						a.applySessionEvent(message)
					}
				})
			}
		}
	}
}

func (a *App) applySessionEvent(message appsession.SessionEvent) {
	ev := message.Event
	if message.Controller != a.ctrl || ev.Session != a.status.SessionID {
		if ev.Kind == appsession.EventStatus || ev.Kind == appsession.EventApproval || ev.Kind == appsession.EventApprovalDone || ev.Kind == appsession.EventRunEnd || ev.Kind == appsession.EventComputerRequest {
			a.refreshSessions()
		}
		return
	}
	if ev.Seq != 0 && ev.Seq <= a.snapshotSeq {
		if ev.Kind == appsession.EventRunEnd {
			if request := a.hub.TakeComputerRequest(message.Controller); request != "" {
				a.computerSuggested = request
				a.applyEvent(appsession.Event{Kind: appsession.EventRunEnd})
			}
		}
		return
	}
	if ev.Kind == appsession.EventRunEnd && a.computerSuggested == "" {
		a.computerSuggested = a.hub.TakeComputerRequest(message.Controller)
	}
	a.applyEvent(ev)
	if ev.Kind == appsession.EventRunEnd {
		a.hub.ClearComputerRequest(message.Controller)
	}
	if ev.Kind == appsession.EventStatus || ev.Kind == appsession.EventApproval || ev.Kind == appsession.EventApprovalDone {
		a.refreshSessions()
	}
}

func (a *App) applySnapshot(snap appsession.Snapshot) {
	previousProject := a.project
	previousSession := a.status.SessionID
	if previousSession != "" && previousSession != snap.SessionID {
		// A historical session must not inherit the open cards of the live
		// session it replaced. activateSession also clears these maps; keeping
		// the reset here covers snapshots applied by other paths.
		a.thinkingOpen = map[string]bool{}
		a.toolOpen = map[string]bool{}
		a.thinkingAuto = map[string]bool{}
		a.toolAuto = map[string]bool{}
		a.toolPinned = map[string]bool{}
		a.toolOutputCache = map[string]toolOutputCacheEntry{}
		a.approvalOpen = map[string]bool{}
		a.exploreCache = map[string]explorePresentationCache{}
		a.transcriptStart, a.transcriptHistoryPinned = 0, false
		a.resetSwarmPanel()
	}
	var tail appsession.Item
	if previousSession != "" && previousSession == snap.SessionID {
		tail = transcriptTail(a.items)
	}
	fileScopeChanged := previousSession != snap.Status.SessionID || previousProject != snap.Project
	if fileScopeChanged && previousSession != "" {
		a.rememberFileExplorer(previousSession, previousProject)
		a.rememberGitView(previousSession)
	}
	a.status = snap.Status
	if previousSession != snap.SessionID && a.status.SwarmEnabled {
		a.swarmPanelOpen = true
		a.startSwarmPolling()
	}
	a.project = snap.Project
	a.snapshotSeq = snap.Seq
	if previousSession != "" && previousSession != snap.SessionID {
		a.resetBrowserSession()
		a.resetTerminalDialogs()
	}
	if fileScopeChanged {
		a.restoreFileExplorer(a.status.SessionID, a.project)
		a.restoreGitView(a.status.SessionID)
	}
	if a.selectedProject == "" {
		a.selectedProject = snap.Project
	}
	a.items = append(a.items[:0], snap.Items...)
	a.index = make(map[string]int, len(a.items))
	a.titleActionsUsed = nil
	for i, it := range a.items {
		a.index[it.ID] = i
		a.noteTitleAction(it)
	}
	a.list.noteRestoredItems(tail, a.items, a.index)
	a.pending = append(a.pending[:0], snap.Pending...)
	a.transcriptRowsDirty = true
	if len(a.pending) > 0 {
		a.approvalReveal = a.pending[len(a.pending)-1].ID
	} else {
		a.approvalReveal = ""
	}
}

func (a *App) applyEvent(ev appsession.Event) {
	switch ev.Kind {
	case appsession.EventItemAdded:
		if ev.Item == nil {
			return
		}
		a.noteTitleAction(*ev.Item)
		if _, ok := a.index[ev.Item.ID]; ok {
			a.replaceItem(*ev.Item)
			return
		}
		a.list.noteAddedItem(*ev.Item)
		a.index[ev.Item.ID] = len(a.items)
		a.items = append(a.items, *ev.Item)
	case appsession.EventItemUpdated:
		if ev.Item != nil {
			a.noteTitleAction(*ev.Item)
			a.replaceItem(*ev.Item)
		}
	case appsession.EventApproval:
		if ev.Approval != nil {
			if a.toolPinned == nil {
				a.toolPinned = map[string]bool{}
			}
			if a.toolOpen == nil {
				a.toolOpen = map[string]bool{}
			}
			a.transcriptRowsDirty = true
			for i := range a.pending {
				if a.pending[i].ID == ev.Approval.ID {
					a.pending[i] = *ev.Approval
					return
				}
			}
			a.pending = append(a.pending, *ev.Approval)
			a.approvalOpen[ev.Approval.ID] = true
			a.approvalReveal = ev.Approval.ID
			if key := toolPresentationKey(ev.Approval.RunID, ev.Approval.ToolCallID, ev.Approval.Origin); key != "" {
				a.toolOpen[key] = true
				a.toolPinned[key] = true
			}
		}
	case appsession.EventApprovalDone:
		a.removeApproval(ev.ID)
	case appsession.EventComputerRequest:
		if ev.Session == a.status.SessionID {
			a.computerSuggested = ev.ID
		}
	case appsession.EventStatus:
		if ev.Status != nil {
			if a.status.SessionID != "" && a.status.SessionID != ev.Status.SessionID {
				a.titleActionsUsed = nil
				a.stopComputer()
				a.resetBrowserSession()
				a.resetTerminalDialogs()
				a.resetSwarmPanel()
			}
			a.status = *ev.Status
			if a.browserSession == nil {
				a.startBrowserSession()
			}
			a.updateTitle()
		}
	case appsession.EventRunEnd:
		a.collapseFinishedToolCards()
		a.banner, a.bannerErr = "", false
		if ev.Error != "" {
			a.banner, a.bannerErr = ev.Error, true
			a.computerSuggested = ""
			if a.ctrl != nil {
				a.ctrl.ResetComputerRequest()
				a.resumeQueued()
			}
		} else if a.computerSuggested != "" {
			if a.computerSession != nil && a.computerSession.Status().Active {
				a.banner = "Computer Use is already active; stop it before selecting another window."
				a.computerSuggested = ""
				if a.ctrl != nil {
					a.ctrl.ResetComputerRequest()
					a.resumeQueued()
				}
			} else {
				a.computerRequestPicker = true
				a.computerPickerOpen = true
				a.loadComputerTargets()
			}
		}
		a.refreshSessions()
		a.refreshChanges()
	}
}

func (a *App) replaceItem(it appsession.Item) {
	if i, ok := a.index[it.ID]; ok {
		previous := a.items[i]
		a.list.noteUpdatedItem(previous, it)
		a.noteExpandedTranscriptUpdate(previous, it)
		if previous.Kind != it.Kind || it.Kind == appsession.ItemNote || (previous.Tool == nil) != (it.Tool == nil) || previous.Tool != nil && it.Tool != nil &&
			(previous.Tool.ID != it.Tool.ID || previous.Tool.Name != it.Tool.Name || previous.Tool.SkillName() != it.Tool.SkillName()) {
			a.transcriptRowsDirty = true
		}
		// The live tail is already bottom-aligned by TrackScroll. Read its
		// new height on the next token, and settle once when it completes.
		if a.list != nil && !(a.list.follow && it.Kind == appsession.ItemAssistant && i == len(a.items)-1 && !it.Done) {
			a.list.remeasure = true
		}
		a.items[i] = it
		return
	}
	a.list.noteAddedItem(it)
	a.index[it.ID] = len(a.items)
	a.items = append(a.items, it)
}

// collapseFinishedToolCards makes a completed run compact in one step. Cards
// remain expandable by clicking; collapsing only at the run boundary avoids
// fighting the user while commands are still producing output.
func (a *App) collapseFinishedToolCards() {
	for _, it := range a.items {
		switch {
		case it.Kind == appsession.ItemThinking && it.Done:
			a.thinkingOpen[it.ID] = false
			delete(a.thinkingAuto, it.ID)
		case it.Kind == appsession.ItemTool && it.Tool != nil && it.Done && it.Tool.Name != "todo":
			if !a.toolPinned[it.ID] {
				a.toolOpen[it.ID] = false
				delete(a.toolAuto, it.ID)
			}
		}
	}
	for _, row := range a.projectedTranscriptRows() {
		if len(row.members) == 0 {
			continue
		}
		done := true
		for _, member := range row.members {
			item, ok := a.transcriptRowItem(member)
			if !ok || item.Tool == nil || !item.Done {
				done = false
				break
			}
		}
		if done {
			a.toolOpen["explore:"+row.key] = false
		}
	}
	if a.list != nil {
		a.list.remeasure = true
	}
}

func (a *App) removeApproval(id string) {
	for i, p := range a.pending {
		if p.ID == id {
			a.pending = append(a.pending[:i], a.pending[i+1:]...)
			a.transcriptRowsDirty = true
			delete(a.approvalOpen, id)
			return
		}
	}
}

func (a *App) updateTitle() {
	if a.win == nil {
		return
	}
	name := strings.TrimSpace(a.status.Title)
	if name == "" || name == "New session" {
		name = "Golder"
	}
	if a.status.Running {
		name += " — working…"
	}
	a.win.SetTitle(name)
}

// submit sends one prompt and its operator-selected local attachments.
func (a *App) submit(text string) bool {
	if strings.TrimSpace(text) == "" && len(a.attachments) == 0 {
		return false
	}
	if a.localBrowserConfirmation(strings.TrimSpace(text)) {
		return true
	}
	if strings.HasPrefix(strings.TrimSpace(text), "/") {
		if len(a.attachments) != 0 {
			a.banner, a.bannerErr = "Remove attachments before running a slash command.", true
			return false
		}
		if a.ctrl.IsRunning() {
			a.banner, a.bannerErr = "Stop the current run before running a slash command.", true
			return false
		}
		line := strings.TrimSpace(text)
		name, args := line, ""
		if i := strings.IndexAny(line, " \t\n"); i >= 0 {
			name, args = line[:i], strings.TrimSpace(line[i+1:])
		}
		result, err := a.ctrl.RunAction(context.Background(), name, args)
		if err != nil {
			a.banner, a.bannerErr = err.Error(), true
			return false
		}
		a.history.record(&a.historyNav, text, a.status.SessionID, a.project)
		a.banner, a.bannerErr = result.Message, false
		return true
	}
	if err := a.ctrl.SubmitAttachments(context.Background(), text, a.attachments); err != nil {
		a.banner, a.bannerErr = err.Error(), true
		return false
	}
	if a.list != nil {
		a.list.jumpToBottom()
	}
	a.history.record(&a.historyNav, text, a.status.SessionID, a.project)
	a.attachments = nil
	a.banner, a.bannerErr = "", false
	return true
}

func (a *App) resumeQueued() {
	if a.ctrl == nil {
		return
	}
	if len(a.ctrl.StatusSnapshot().QueuedMessages) == 0 {
		return
	}
	if err := a.ctrl.StartQueued(context.Background()); err != nil && !errors.Is(err, appsession.ErrBusy) {
		a.banner, a.bannerErr = err.Error(), true
	}
}

func (a *App) respond(id string, answer appsession.Answer) {
	if err := a.ctrl.RespondApproval(id, answer); err != nil {
		a.banner, a.bannerErr = err.Error(), true
	}
}

func (a *App) refreshSessions() {
	if a.sessionsCancel != nil {
		a.sessionsAgain = true
		return
	}
	ctrl, hub, win := a.ctrl, a.hub, a.win
	if ctrl == nil {
		return
	}
	load := ctrl.ListSessions
	if hub != nil {
		load = hub.ListSessions
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	if win == nil {
		defer cancel()
		a.setSessions(load(ctx))
		return
	}
	// Listing history reads headers and previews from disk. Keep at most
	// one scan in flight and one trailing refresh across a burst of events.
	a.sessionsCancel = cancel
	go func() {
		defer cancel()
		sessions, err := load(ctx)
		if ctx.Err() == context.Canceled {
			return
		}
		win.Update(func() {
			if a.sessionsCancel == nil {
				return
			}
			a.sessionsCancel = nil
			if a.ctrl == ctrl && a.hub == hub {
				a.setSessions(sessions, err)
			}
			if a.sessionsAgain {
				a.sessionsAgain = false
				a.refreshSessions()
			}
		})
	}()
}

func (a *App) setSessions(sessions []appsession.SessionSummary, err error) {
	if err != nil {
		log.Printf("golder-gui: list sessions: %v", err)
		return
	}
	a.sessions = sessions
	a.sidebarData = sidebarSnapshot{}
}

func (a *App) refreshProjects() {
	projects, selected, err := a.ctrl.ListProjects()
	if err != nil {
		log.Printf("golder-gui: list projects: %v", err)
		return
	}
	a.projects = projects
	a.sidebarData = sidebarSnapshot{}
	if selected != "" {
		a.selectedProject = selected
	} else {
		a.selectedProject = ""
	}
}

func (a *App) refreshChanges() {
	if a.ctrl == nil {
		return
	}
	if a.diffCancel != nil {
		a.diffCancel()
		a.diffCancel = nil
	}
	a.diffRequest++
	a.diffLoading = false
	a.fileDiff = appsession.FileDiff{}
	a.diff = nil
	a.changesLoading = true
	view := a.changesView
	if view != appsession.ChangesStaged {
		view = appsession.ChangesUnstaged
	}
	// Switching sessions must not wait for Git: the status list is a side panel,
	// and the six sequential Git processes behind it held the UI thread for
	// seconds on a repository of any size on Windows.
	ctrl := a.ctrl
	a.changesRequest++
	request := a.changesRequest
	load := func(ctx context.Context) (appsession.Changes, error) { return ctrl.ChangesFor(ctx, view) }
	if win := a.win; win != nil {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			loaded, err := load(ctx)
			win.Update(func() { a.applyChanges(ctrl, request, loaded, err) })
		}()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	loaded, err := load(ctx)
	a.applyChanges(ctrl, request, loaded, err)
}

// applyChanges publishes the one status load that is still current: a later
// switch or refresh bumps changesRequest, and a load that finished after the
// controller changed is dropped rather than shown under the wrong session.
func (a *App) applyChanges(ctrl *appsession.Controller, request uint64, ch appsession.Changes, err error) {
	if request != a.changesRequest || a.ctrl != ctrl {
		return
	}
	a.changesLoading = false
	if err != nil {
		a.changesErr = err.Error()
		return
	}
	a.changesErr = ""
	a.changes = ch
	if a.diffSel >= len(a.changes.Files) {
		a.diffSel = 0
	}
	if a.changesOpen && len(a.changes.Files) > 0 {
		a.selectDiffRow(a.diffSel)
	}
}

func (a *App) selectDiffRow(row int) {
	if row < 0 || row >= len(a.changes.Files) {
		return
	}
	a.diffSel = row
	a.diff = nil
	a.fileDiff = appsession.FileDiff{}
	a.changesErr = ""
	ctrl := a.ctrl
	if ctrl == nil {
		a.diffLoading = false
		return
	}
	a.diffLoading = true
	if a.diffCancel != nil {
		a.diffCancel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	a.diffCancel = cancel
	a.diffRequest++
	request := a.diffRequest
	path := a.changes.Files[row].Path
	view := a.currentChangesView()
	load := func() (appsession.FileDiff, error) { return ctrl.FileDiff(ctx, view, path) }
	win := a.win
	if win == nil {
		result, err := load()
		cancel()
		a.applyFileDiff(request, row, result, err)
		return
	}
	go func() {
		defer cancel()
		result, err := load()
		win.Update(func() { a.applyFileDiff(request, row, result, err) })
	}()
}

func (a *App) applyFileDiff(request uint64, row int, result appsession.FileDiff, loadErr error) {
	if request != a.diffRequest {
		return
	}
	a.diffCancel = nil
	a.diffLoading = false
	if row < 0 || row >= len(a.changes.Files) {
		return
	}
	if loadErr != nil {
		a.changesErr = loadErr.Error()
		return
	}
	if a.changes.Files[row].Path != result.Path {
		a.changesErr = "diff result did not match the selected file"
		return
	}
	a.fileDiff = result
	old := a.changes.Files[row]
	a.changes.Files[row].Added, a.changes.Files[row].Deleted = result.Added, result.Deleted
	a.changes.Added += result.Added - old.Added
	a.changes.Deleted += result.Deleted - old.Deleted
	if result.Patch == "" {
		return
	}
	files, err := editor.ParsePatch(result.Patch)
	if err != nil {
		a.changesErr = err.Error()
		return
	}
	if len(files) == 0 {
		return
	}
	// The review drawer is narrow: split view wastes half its width for a new
	// or deleted file, and horizontal scrolling obscures long changed lines.
	// Unified, wrapped rendering keeps both sides visible in one column.
	diff := &editor.DiffState{Layout: editor.DiffUnified, Wrap: true}
	diff.SetPatch(files[0])
	a.diff = diff
}

func (a *App) startModelRefresh() {
	ctrl, win := a.ctrl, a.win
	if ctrl == nil {
		return
	}
	a.modelRequest++
	cached, fresh := ctrl.ListModelsCached()
	a.models, a.modelsErr, a.modelsReady = cached, "", true
	if win == nil || fresh {
		return
	}
	request, providerName := a.modelRequest, ctrl.StatusSnapshot().Provider
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		models, err := ctrl.RefreshModels(ctx)
		win.Update(func() { a.applyModelResults(ctrl, request, providerName, models, err) })
	}()
}

func (a *App) applyModelResults(ctrl *appsession.Controller, request uint64, providerName string, models []appsession.ModelOption, err error) {
	if a.ctrl != ctrl || a.modelRequest != request || ctrl.StatusSnapshot().Provider != providerName {
		return
	}
	a.modelsReady = true
	if err != nil {
		a.modelsErr = err.Error()
		return
	}
	a.modelsErr = ""
	a.models = models
}

func (a *App) runAction(id, args string) {
	a.paletteOpen = false
	if id == appsession.ActionNewSession {
		a.newSession()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	res, err := a.ctrl.RunAction(ctx, id, args)
	if err != nil {
		a.banner, a.bannerErr = err.Error(), true
		return
	}
	if res.Message != "" {
		a.banner, a.bannerErr = res.Message, false
	}
}

func (a *App) setModel(providerName, id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	thinking := a.status.Thinking
	if err := a.ctrl.SelectModel(ctx, providerName, id, thinking); err != nil {
		a.banner, a.bannerErr = err.Error(), true
		return
	}
	a.banner, a.bannerErr = "", false
	a.status = a.ctrl.StatusSnapshot()
	a.startModelRefresh()
}

func (a *App) setProvider(name string) {
	if a.ctrl == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := a.ctrl.SelectProvider(ctx, name); err != nil {
		a.providerSelection = a.status.Provider
		a.modelsErr = err.Error()
		return
	}
	a.status = a.ctrl.StatusSnapshot()
	a.providerSelection = a.status.Provider
	a.modelQuery = ""
	a.banner, a.bannerErr = "", false
	a.startModelRefresh()
}

func (a *App) setPermission(mode string) {
	a.permOpen = false
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.ctrl.SetPermissionMode(ctx, mode); err != nil {
		a.banner, a.bannerErr = err.Error(), true
	}
}

func (a *App) setThinking(level string) {
	if err := a.ctrl.SetThinking(agentThinkingLevel(level)); err != nil {
		a.banner, a.bannerErr = err.Error(), true
	}
}

func (a *App) resume(id string) {
	if a.fileSaving {
		a.banner, a.bannerErr = "Wait for the file save to finish before switching sessions.", true
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	peer, err := a.hub.Resume(ctx, id)
	if err != nil {
		a.banner, a.bannerErr = err.Error(), true
		return
	}
	a.activateSession(peer)
	a.refreshSessions()
	a.refreshChanges()
}

func (a *App) newSession() {
	project := strings.TrimSpace(a.selectedProject)
	if project == "" {
		project = a.project
	}
	a.newSessionInProject(project)
}

func (a *App) newSessionInProject(project string) {
	if a.fileSaving {
		a.banner, a.bannerErr = "Wait for the file save to finish before switching sessions.", true
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	peer, err := a.hub.NewSession(ctx, project)
	if err != nil {
		a.banner, a.bannerErr = err.Error(), true
		return
	}
	a.activateSession(peer)
	a.selectedProject = a.project
	a.refreshProjects()
	a.refreshSessions()
	a.refreshChanges()
}

func (a *App) activateSession(peer *appsession.Controller) {
	if peer == nil || peer == a.ctrl {
		return
	}
	if a.drafts == nil {
		a.drafts = make(map[string]sessionDraft)
	}
	if a.status.SessionID != "" {
		if a.list != nil {
			a.list.wheel = 0
		}
		draft := sessionDraft{text: a.draft, attachments: append([]appsession.UserAttachment(nil), a.attachments...), list: a.list, historyNav: a.historyNav}
		draft.tail = transcriptTail(a.items)
		a.drafts[a.status.SessionID] = draft
	}
	if a.computerRequestPicker && a.computerSuggested != "" {
		a.hub.ParkComputerRequest(a.ctrl, a.computerSuggested)
	}
	a.parkComputerPanel()
	a.resetBrowserSession()
	a.ctrl = peer
	a.registerTerminalAgent(peer)
	a.thinkingOpen, a.toolOpen = map[string]bool{}, map[string]bool{}
	a.thinkingAuto, a.toolAuto, a.toolPinned = map[string]bool{}, map[string]bool{}, map[string]bool{}
	a.toolOutputCache = map[string]toolOutputCacheEntry{}
	a.approvalOpen = map[string]bool{}
	a.exploreCache = map[string]explorePresentationCache{}
	a.transcriptStart, a.transcriptHistoryPinned = 0, false
	a.modelRequest++
	a.models, a.modelsReady, a.modelsErr = nil, false, ""
	a.applySnapshot(peer.Snapshot())
	draft := a.drafts[a.status.SessionID]
	delete(a.drafts, a.status.SessionID)
	a.draft, a.attachments = draft.text, draft.attachments
	a.historyNav = draft.historyNav
	a.historyCaretPending = false
	a.queueEditID, a.queueEditText = "", ""
	a.list = draft.list
	a.list.noteRestoredItems(draft.tail, a.items, a.index)
	a.computerSession = peer.ComputerSession()
	a.selectedProject = a.project
	_ = peer.SelectProject(a.project)
	a.banner, a.bannerErr = "", false
	a.updateTitle()
	a.startBrowserSession()
	if request := a.hub.TakeComputerRequest(peer); request != "" {
		a.computerSuggested = request
		a.applyEvent(appsession.Event{Kind: appsession.EventRunEnd})
	}
}

// contextPercent renders the context gauge, 0 when the window is unknown.
func (a *App) contextPercent() int {
	if a.status.ContextLimit <= 0 {
		return 0
	}
	p := a.status.ContextUsed * 100 / a.status.ContextLimit
	if p < 0 {
		return 0
	}
	if p > 100 {
		return 100
	}
	return p
}

func (a *App) notify(format string, args ...any) {
	a.banner = fmt.Sprintf(format, args...)
	a.bannerErr = false
}
