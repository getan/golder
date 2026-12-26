package mygoui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"github.com/getan/golder/gui/appsession"
	"github.com/getan/golder/internal/extensions"
)

var larkDomainOrder = []string{"docs", "drive", "im", "sheets", "base", "calendar", "task", "wiki"}

func larkDomainSelection(saved []string) map[string]bool {
	selected := make(map[string]bool, len(larkDomainOrder))
	if len(saved) == 0 {
		for _, domain := range larkDomainOrder {
			selected[domain] = true
		}
		return selected
	}
	for _, domain := range saved {
		selected[domain] = true
	}
	// These domains were added after older configurations were saved. Select
	// them by default, without re-enabling a core service the user turned off.
	for _, domain := range []string{"calendar", "task", "wiki"} {
		selected[domain] = true
	}
	return selected
}

func (a *App) resetExtensionAuthorizationStatus() {
	a.extensionStatusSeq++
	if a.extensionStatusCancel != nil {
		a.extensionStatusCancel()
		a.extensionStatusCancel = nil
	}
	a.extensionStatusStarted = false
	a.extensionLarkStatus, a.extensionProjectStatus = "", ""
	a.extensionLarkMissingScopes = nil
}

func (a *App) extensionAuthorizationStatusEligible() bool {
	if a.extensionStatusStarted || a.extensionBusy || !a.settingsOpen || a.settingsTab != 2 ||
		!a.extension.Configured || !a.extension.Enabled || !a.extension.Trusted || !larkHelperReady(a.extension) {
		return false
	}
	switch a.larkNextAction(true) {
	case "install", "update", "install-cli", "save", "enable":
		return false
	default:
		return true
	}
}

func (a *App) ensureExtensionAuthorizationStatus() {
	if a.win == nil || a.ctrl == nil || !a.extensionAuthorizationStatusEligible() {
		return
	}
	a.extensionStatusStarted = true
	a.extensionStatusSeq++
	seq := a.extensionStatusSeq
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	a.extensionStatusCancel = cancel
	a.extensionLarkStatus, a.extensionProjectStatus = "checking", "checking"
	win, ctrl := a.win, a.ctrl
	go func() {
		defer cancel()
		status, err := ctrl.ProbeLarkAuthorization(ctx)
		win.Update(func() {
			a.applyExtensionAuthorizationStatus(seq, ctrl, status, err)
		})
	}()
}

func (a *App) applyExtensionAuthorizationStatus(seq uint64, ctrl *appsession.Controller, status extensions.LarkAuthorizationStatus, err error) {
	if a.extensionStatusSeq != seq || a.ctrl != ctrl || !a.settingsOpen || a.settingsTab != 2 {
		return
	}
	a.extensionStatusCancel = nil
	a.extensionLarkMissingScopes = nil
	if a.extensionBusy || a.larkNextAction(true) == "save" {
		a.extensionLarkStatus, a.extensionProjectStatus = "unknown", "unknown"
		return
	}
	if err != nil {
		a.extensionLarkStatus, a.extensionProjectStatus = "unknown", "unknown"
		return
	}
	a.extensionLarkStatus, a.extensionProjectStatus = status.Lark.State, status.Project.State
	a.extensionLarkMissingScopes = append([]string(nil), status.Lark.MissingUserScopes...)
}

func (a *App) loadExtensionSettings() {
	a.resetExtensionAuthorizationStatus()
	a.extensionErr = ""
	settings, err := a.ctrl.ExtensionSettings()
	if err != nil {
		a.extensionErr = err.Error()
	}
	a.extension = settings
	if docx, docxErr := a.ctrl.DocxExtensionSettings(); docxErr == nil {
		a.extensionDocx = docx
	} else {
		a.extensionErr = docxErr.Error()
	}
	if packages, packageErr := a.ctrl.MarketPackages(); packageErr == nil {
		a.marketPackages = packages
	} else {
		a.marketPackages = nil
		a.extensionErr = packageErr.Error()
	}
	a.extensionSources = a.ctrl.ExtensionSources()
	a.extensionDomains = larkDomainSelection(settings.Domains)
	a.extensionEdit = appsession.LarkExtensionEdit{
		LarkCLI: settings.LarkCLI, ProjectCLI: settings.ProjectCLI,
		AppID: settings.AppID, CredentialName: settings.CredentialName,
		Domains: append([]string(nil), settings.Domains...), ProjectHost: settings.ProjectHost,
	}
}

func isStableRelease(version string) bool {
	version = strings.TrimPrefix(strings.TrimSpace(version), "v")
	if version == "" || version == "dev" || strings.HasPrefix(version, "0.0.0") {
		return false
	}
	_, err := extensions.DocxReleaseFor(version)
	return err == nil
}

func bundledDocxHelper() (source, checksum string, err error) {
	name := "golder-docx"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	var candidates []string
	if resources, pathErr := mygo.App.Path(mygo.PathResources); pathErr == nil && resources != "" {
		candidates = append(candidates, filepath.Join(resources, "extensions", "docx", name))
	}
	if self, pathErr := os.Executable(); pathErr == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(self), name))
	}
	for _, candidate := range candidates {
		if info, statErr := os.Stat(candidate); statErr == nil && info.Mode().IsRegular() {
			raw, readErr := os.ReadFile(candidate + ".sha256")
			if readErr != nil || len(raw) > 4096 {
				return "", "", errors.New("the bundled golder-docx checksum is missing")
			}
			return candidate, string(raw), nil
		}
	}
	return "", "", errors.New("this build does not include a bundled golder-docx helper")
}

func formatDownloadBytes(value int64) string {
	if value < 0 {
		return "0 B"
	}
	const unit = 1024
	if value < unit {
		return fmt.Sprintf("%d B", value)
	}
	div, exp := int64(unit), 0
	for n := value / unit; n >= unit && exp < 4; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(value)/float64(div), "KMGTPE"[exp])
}

func docxProgressText(p extensions.DocxDownloadProgress) string {
	source := strings.TrimSpace(p.Source)
	attempts := ""
	if p.TotalAttempts > 1 {
		attempts = fmt.Sprintf(" · source %d/%d", p.Attempt, p.TotalAttempts)
	}
	switch p.Stage {
	case "checking":
		return "Checking the release asset…"
	case "checksums":
		return "Downloading the SHA-256 manifest…" + attempts
	case "downloading":
		if p.Total > 0 {
			percent := float64(p.Downloaded) * 100 / float64(p.Total)
			return fmt.Sprintf("Downloading DOCX helper… %s / %s (%.0f%%) · %s%s",
				formatDownloadBytes(p.Downloaded), formatDownloadBytes(p.Total), percent, source, attempts)
		}
		return fmt.Sprintf("Downloading DOCX helper… %s · %s%s", formatDownloadBytes(p.Downloaded), source, attempts)
	case "verifying":
		return "Verifying SHA-256 and archive bounds…"
	case "extracting":
		return "Extracting the verified helper…"
	case "installing":
		return "Installing the helper into the protected package store…"
	case "complete":
		return "Download and verification complete."
	default:
		if p.Stage == "" {
			return "Preparing the DOCX helper…"
		}
		return "DOCX helper: " + p.Stage
	}
}

func (a *App) installDocx() {
	if a.extensionBusy {
		return
	}
	a.extensionBusy, a.extensionErr, a.extensionNote = true, "", "Preparing the DOCX helper…"
	a.docxProgress = "Checking the release asset…"
	win, ctrl := a.win, a.ctrl
	ctx, cancel := context.WithCancel(context.Background())
	a.extensionCancel = cancel
	go func() {
		defer cancel()
		lastStage, lastAt := "", time.Time{}
		report := func(p extensions.DocxDownloadProgress) {
			if win == nil {
				return
			}
			now := time.Now()
			if p.Stage == lastStage && now.Sub(lastAt) < 200*time.Millisecond {
				return
			}
			lastStage, lastAt = p.Stage, now
			text := docxProgressText(p)
			win.Update(func() {
				if a.ctrl == ctrl {
					a.docxProgress = text
				}
			})
		}

		host := strings.TrimSpace(a.extensionDocx.HostVersion)
		var pkg extensions.ManagedPackage
		var err error
		var downloadErr error
		if isStableRelease(host) {
			pkg, err = ctrl.InstallDocxRelease(ctx, host, report)
			if err != nil {
				downloadErr = err
			}
		} else {
			downloadErr = errors.New("no stable Golder release is available to download the DOCX helper")
		}
		if err != nil && ctx.Err() == nil && downloadErr != nil {
			source, checksum, bundleErr := bundledDocxHelper()
			if bundleErr != nil {
				err = fmt.Errorf("download: %v; bundled fallback: %v", downloadErr, bundleErr)
			} else {
				if win != nil {
					win.Update(func() {
						if a.ctrl == ctrl {
							a.docxProgress = "Download unavailable; installing the bundled helper…"
						}
					})
				}
				pkg, err = ctrl.InstallDocxPackage(ctx, source, checksum, extensions.DocxHelperVersion())
			}
		}
		if err == nil {
			if win != nil {
				win.Update(func() {
					if a.ctrl == ctrl {
						a.docxProgress = "Enabling the reviewed DOCX source…"
					}
				})
			}
			err = ctrl.EnableDocx()
		}
		_ = pkg
		if win == nil {
			return
		}
		win.Update(func() {
			a.extensionBusy = false
			a.extensionCancel = nil
			if a.ctrl != ctrl {
				return
			}
			a.docxProgress = ""
			if err != nil {
				a.extensionErr, a.extensionNote = err.Error(), ""
				return
			}
			a.extensionNote = "DOCX helper installed and the reviewed source is enabled."
			a.loadExtensionSettings()
		})
	}()
}

func (a *App) configureDocx() {
	a.runExtensionOperation("Writing and enabling the reviewed DOCX source…", func(_ context.Context, ctrl *appsession.Controller) error {
		if err := ctrl.ConfigureInstalledDocx(); err != nil {
			return err
		}
		return ctrl.EnableDocx()
	})
}

func (a *App) setDocxEnabled(enabled bool) {
	a.runExtensionOperation(map[bool]string{true: "Approving and enabling DOCX…", false: "Disabling DOCX…"}[enabled], func(_ context.Context, ctrl *appsession.Controller) error {
		if enabled {
			return ctrl.EnableDocx()
		}
		return ctrl.DisableDocx()
	})
}

func (a *App) uninstallDocx() {
	if a.extensionConfirm != "docx-uninstall" {
		a.extensionConfirm = "docx-uninstall"
		return
	}
	a.extensionConfirm = ""
	a.runExtensionOperation("Removing the DOCX source and managed helper…", func(_ context.Context, ctrl *appsession.Controller) error {
		return ctrl.UninstallDocx()
	})
}

func (a *App) selectedLarkDomains() []string {
	var out []string
	for _, domain := range larkDomainOrder {
		if a.extensionDomains[domain] {
			out = append(out, domain)
		}
	}
	return out
}

func bundledLarkHelper() (source, checksum string, err error) {
	resources, err := mygo.App.Path(mygo.PathResources)
	if err != nil || resources == "" {
		return "", "", errors.New("cannot locate the app resources")
	}
	name := "golder-lark"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	source = filepath.Join(resources, "extensions", "lark", name)
	if info, statErr := os.Stat(source); statErr != nil || !info.Mode().IsRegular() {
		return "", "", errors.New("this development build does not include the managed golder-lark helper")
	}
	raw, err := os.ReadFile(source + ".sha256")
	if err != nil || len(raw) > 4096 {
		return "", "", errors.New("the bundled golder-lark checksum is missing")
	}
	return source, string(raw), nil
}

func (a *App) installLarkPackage() {
	if a.extensionBusy {
		return
	}
	version := strings.TrimSpace(a.extension.BundledVersion)
	if version == "" {
		a.extensionErr = "Lark helper version is unavailable; reload Settings and try again."
		return
	}
	source, checksum, err := bundledLarkHelper()
	if err != nil {
		a.extensionErr = err.Error()
		return
	}
	a.extensionBusy, a.extensionErr, a.extensionNote = true, "", "Installing verified helper…"
	win, ctrl := a.win, a.ctrl
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		err := ctrl.InstallLarkPackage(ctx, source, checksum, version)
		if win == nil {
			return
		}
		win.Update(func() {
			a.extensionBusy = false
			if a.ctrl != ctrl {
				return
			}
			if err != nil {
				a.extensionErr, a.extensionNote = err.Error(), ""
				return
			}
			a.extensionNote = "Lark helper installed. Configure the official CLIs and application next."
			a.loadExtensionSettings()
		})
	}()
}

func (a *App) updateLarkPackage() {
	if a.extensionBusy {
		return
	}
	version := strings.TrimSpace(a.extension.BundledVersion)
	if version == "" {
		a.extensionErr = "Lark helper version is unavailable; reload Settings and try again."
		return
	}
	source, checksum, err := bundledLarkHelper()
	if err != nil {
		a.extensionErr = err.Error()
		return
	}
	a.extensionBusy, a.extensionErr = true, ""
	a.extensionNote = "Installing the bundled helper and rebinding the existing Source…"
	configured := a.extension.Configured
	win, ctrl := a.win, a.ctrl
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if configured {
			err = ctrl.UpdateLarkPackage(ctx, source, checksum, version)
		} else {
			err = ctrl.InstallLarkPackage(ctx, source, checksum, version)
		}
		if win == nil {
			return
		}
		win.Update(func() {
			a.extensionBusy = false
			if a.ctrl != ctrl {
				return
			}
			if err != nil {
				a.extensionErr, a.extensionNote = err.Error(), ""
				return
			}
			if configured {
				a.extensionNote = "Helper updated and Source rebound. Login state and named credentials were preserved; review and enable the new helper."
			} else {
				a.extensionNote = "Bundled helper installed. Save configuration to create the Source."
			}
			a.loadExtensionSettings()
		})
	}()
}

func (a *App) chooseExtensionCLI(project bool) {
	win, complete, ok := a.beginFileDialog()
	if !ok {
		return
	}
	go func() {
		title := "Choose the official lark-cli executable"
		if project {
			title = "Choose the official Project/meegle executable"
		}
		paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
			Parent: win, Title: title, ButtonLabel: "Choose", Multiple: false,
			ShowHiddenFiles: true, TreatPackagesAsDirectories: true,
		})
		complete(func() {
			if err != nil {
				a.extensionErr = err.Error()
				return
			}
			if len(paths) == 0 {
				return
			}
			if project {
				a.extensionEdit.ProjectCLI = paths[0]
			} else {
				a.extensionEdit.LarkCLI = paths[0]
			}
		})
	}()
}

func (a *App) detectLarkCLIs() {
	larkCLI, projectCLI, larkFound, projectFound := a.ctrl.DetectLarkCLIs(a.extensionEdit.LarkCLI, a.extensionEdit.ProjectCLI)
	found := 0
	if larkFound {
		a.extensionEdit.LarkCLI = larkCLI
		found++
	}
	if projectFound {
		a.extensionEdit.ProjectCLI = projectCLI
		found++
	}
	if found == 0 {
		a.extensionNote = "No installed native CLIs were found. Use the install buttons; npm and Node are not required."
	} else {
		a.extensionNote = fmt.Sprintf("Detected %d installed native CLI(s). Review the paths, then save configuration.", found)
	}
}

func (a *App) configureLark() {
	if a.extensionBusy {
		return
	}
	a.extensionEdit.Domains = a.selectedLarkDomains()
	a.extensionBusy, a.extensionErr, a.extensionNote = true, "", "Saving disabled configuration…"
	edit := a.extensionEdit
	win, ctrl := a.win, a.ctrl
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		err := ctrl.ConfigureLark(ctx, edit)
		if win == nil {
			return
		}
		win.Update(func() {
			a.extensionBusy = false
			if a.ctrl != ctrl {
				return
			}
			a.extensionEdit.NewAppSecret = ""
			if err != nil {
				a.extensionErr, a.extensionNote = err.Error(), ""
				return
			}
			a.extensionLarkVerified, a.extensionProjectVerified = false, false
			a.extensionNote = "Configuration saved disabled. Review the capabilities, then enable."
			a.loadExtensionSettings()
		})
	}()
}

func (a *App) setLarkEnabled(enabled bool) {
	a.runExtensionOperation(map[bool]string{true: "Approving and enabling…", false: "Disabling…"}[enabled], func(_ context.Context, ctrl *appsession.Controller) error {
		if enabled {
			return ctrl.EnableLark()
		}
		return ctrl.DisableLark()
	})
}

func (a *App) testLark() {
	a.runExtensionOperation("Testing MCP initialization…", func(ctx context.Context, ctrl *appsession.Controller) error {
		return ctrl.TestLark(ctx)
	})
}

func (a *App) authorizeLark(service string) {
	if a.extensionBusy {
		return
	}
	if service == "project" && !projectAuthorizationConfigured(a.extension, a.extensionEdit) {
		a.extensionErr = "Save the Project CLI and host configuration, then approve and enable the updated source before authorizing."
		return
	}
	if a.hub == nil {
		a.extensionErr = "Private authorization is unavailable."
		return
	}
	release, err := a.hub.BeginPrivateAuthorization()
	if err != nil {
		a.extensionErr = err.Error()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.extensionCancel = cancel
	if service == "project" {
		a.extensionProjectVerified = false
	} else {
		a.extensionLarkVerified = false
	}
	a.extensionBusy, a.extensionErr = true, ""
	a.extensionNote = "Preparing authorization…"
	a.extensionAuthURL = ""
	a.extensionAuthCode = ""
	a.extensionAuthQR = nil
	win, ctrl := a.win, a.ctrl
	go func() {
		defer cancel()
		defer release()
		err := ctrl.AuthorizeLark(ctx, service, func(event appsession.ExtensionSetupEvent) {
			if win == nil {
				return
			}
			win.Update(func() {
				if a.ctrl != ctrl || ctx.Err() != nil || a.extensionCancel == nil {
					return
				}
				_ = a.applyExtensionSetupEvent(event)
			})
		})
		if win == nil {
			return
		}
		done := make(chan struct{})
		win.Update(func() {
			defer close(done)
			a.extensionBusy = false
			a.extensionCancel = nil
			a.extensionAuthURL = ""
			a.extensionAuthCode = ""
			a.extensionAuthQR = nil
			if a.ctrl != ctrl {
				return
			}
			eventErr := a.extensionErr
			a.loadExtensionSettings()
			refreshErr := a.extensionErr
			if err != nil {
				if eventErr != "" {
					a.extensionErr = eventErr
				} else {
					a.extensionErr = err.Error()
				}
				a.extensionNote = ""
				return
			}
			if refreshErr != "" {
				a.extensionNote = "Authorization verified, but status refresh failed."
				return
			}
			a.extensionErr = ""
			if service == "project" {
				a.extensionProjectVerified = true
			} else {
				a.extensionLarkVerified = true
			}
			a.extensionNote = "Authorization verified."
		})
		<-done // hide private authorization before allowing new agent turns
	}()
}

func projectAuthorizationConfigured(settings appsession.LarkExtensionSettings, edit appsession.LarkExtensionEdit) bool {
	saved, current := strings.TrimSpace(settings.SavedProjectCLI), strings.TrimSpace(edit.ProjectCLI)
	if saved == "" || current == "" || filepath.Clean(saved) != filepath.Clean(current) {
		return false
	}
	host := strings.TrimSpace(edit.ProjectHost)
	if host == "" {
		host = "project.feishu.cn"
	}
	return strings.EqualFold(host, strings.TrimSpace(settings.SavedProjectHost))
}

func sameLarkPath(left, right string) bool {
	left, right = strings.TrimSpace(left), strings.TrimSpace(right)
	if left == "" || right == "" {
		return left == right
	}
	return filepath.Clean(left) == filepath.Clean(right)
}

func (a *App) larkNextAction(helperReady bool) string {
	s, edit := a.extension, a.extensionEdit
	if !s.Installed {
		return "install"
	}
	if s.UpdateAvailable {
		return "update"
	}
	if strings.TrimSpace(edit.LarkCLI) == "" {
		return "install-cli"
	}
	if !s.Configured || !sameLarkPath(edit.LarkCLI, s.SavedLarkCLI) || !sameLarkPath(edit.ProjectCLI, s.SavedProjectCLI) ||
		strings.TrimSpace(edit.AppID) != strings.TrimSpace(s.AppID) || strings.TrimSpace(edit.CredentialName) != strings.TrimSpace(s.CredentialName) ||
		strings.TrimSpace(edit.NewAppSecret) != "" || larkApplicationStatus(s) != "Configured" ||
		(strings.TrimSpace(edit.ProjectCLI) != "" && !projectAuthorizationConfigured(s, edit)) {
		return "save"
	}
	if a.extensionDomains != nil {
		for _, name := range larkDomainOrder {
			saved := false
			for _, domain := range s.Domains {
				if domain == name {
					saved = true
					break
				}
			}
			if a.extensionDomains[name] != saved {
				return "save"
			}
		}
	}
	if !s.Enabled || !s.Trusted {
		return "enable"
	}
	if !helperReady {
		return ""
	}
	if a.extensionLarkStatus == "required" || (a.extensionLarkStatus == "authorized" && len(a.extensionLarkMissingScopes) > 0) {
		return "lark"
	}
	if a.extensionProjectStatus == "required" && projectAuthorizationConfigured(s, edit) {
		return "project"
	}
	if a.extensionLarkStatus == "checking" || a.extensionProjectStatus == "checking" ||
		(a.extensionLarkStatus == "authorized" && (a.extensionProjectStatus == "authorized" || !projectAuthorizationConfigured(s, edit))) {
		return ""
	}
	return "test"
}

func larkWizardButton(c *ui.Context, label string, primary, disabled bool) ui.Element {
	if primary {
		return subtlePrimaryButton(c, label, disabled)
	}
	return subtleButton(c, label, disabled)
}

func (a *App) applyExtensionSetupEvent(event appsession.ExtensionSetupEvent) string {
	switch event.Type {
	case "notice":
		a.extensionNote = event.Message
	case "authorization":
		a.extensionAuthURL = event.VerificationURL
		a.extensionAuthCode = event.UserCode
		a.extensionAuthQR = authorizationQR(event.VerificationURL)
		if a.extensionAuthQR == nil {
			a.extensionErr = "Could not display the authorization QR code."
		} else {
			a.extensionErr = ""
		}
		a.extensionNote = "Scan the QR code with your phone and complete authorization; Golder is waiting for verified login."
		return event.VerificationURL
	case "failure":
		a.extensionAuthURL = ""
		a.extensionAuthCode = ""
		a.extensionAuthQR = nil
		a.extensionNote = ""
		a.extensionErr = extensionSetupFailureText(event)
	case "complete":
		a.extensionAuthURL = ""
		a.extensionAuthCode = ""
		a.extensionAuthQR = nil
		a.extensionErr = ""
		a.extensionNote = "Authorization verified."
	}
	return ""
}

func extensionSetupFailureText(event appsession.ExtensionSetupEvent) string {
	message := strings.TrimSpace(event.Message)
	if message == "" {
		message = "Authorization failed."
	}
	if event.Code != "" && event.Phase != "" {
		message += " [" + event.Code + " · " + event.Phase + "]"
	}
	if event.Retryable {
		message += " Retry is safe."
	}
	if len(event.MissingScopes) > 0 {
		message += " Missing scopes (up to 32): " + strings.Join(event.MissingScopes, ", ")
	}
	return message
}

func (a *App) runExtensionOperation(note string, run func(context.Context, *appsession.Controller) error) {
	if a.extensionBusy {
		return
	}
	a.extensionBusy, a.extensionErr, a.extensionNote = true, "", note
	win, ctrl := a.win, a.ctrl
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		err := run(ctx, ctrl)
		if win == nil {
			return
		}
		win.Update(func() {
			a.extensionBusy = false
			if a.ctrl != ctrl {
				return
			}
			if err != nil {
				a.extensionErr, a.extensionNote = err.Error(), ""
				return
			}
			a.extensionNote = "Extension operation completed."
			a.loadExtensionSettings()
		})
	}()
}

func (a *App) installMarketPackage(id string) {
	a.runExtensionOperation("Installing and enabling "+id+"…", func(ctx context.Context, ctrl *appsession.Controller) error {
		return ctrl.InstallMarketPackage(ctx, id)
	})
}

func (a *App) uninstallMarketPackage(id string) {
	key := "market-uninstall:" + id
	if a.extensionConfirm != key {
		a.extensionConfirm = key
		return
	}
	a.extensionConfirm = ""
	a.runExtensionOperation("Removing "+id+" package, source and local state…", func(ctx context.Context, ctrl *appsession.Controller) error {
		return ctrl.UninstallMarketPackage(ctx, id)
	})
}

type marketEntry struct {
	key, name, state string
	installed        bool
}

// marketEntries merges catalog packages with custom configured sources. A
// source already represented by a catalog package must not appear twice.
func (a *App) marketEntries() []marketEntry {
	entries := make([]marketEntry, 0, len(a.marketPackages)+len(a.extensionSources))
	seen := make(map[string]bool, len(a.marketPackages))
	for _, p := range a.marketPackages {
		key := "mcp:" + p.ID
		seen[key] = true
		entries = append(entries, marketEntry{key: key, name: emptyFallback(p.Name, p.ID), state: emptyFallback(p.State, "not installed"), installed: p.Installed || p.Configured})
	}
	for _, source := range a.extensionSources {
		key := source.Kind + ":" + source.ID
		if seen[key] {
			continue
		}
		seen[key] = true
		entries = append(entries, marketEntry{key: key, name: key, state: emptyFallback(source.State, "configured"), installed: true})
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].installed != entries[j].installed {
			return entries[i].installed
		}
		return strings.ToLower(entries[i].name) < strings.ToLower(entries[j].name)
	})
	return entries
}

func (a *App) marketList(c *ui.Context) {
	t := c.Theme()
	entries := a.marketEntries()
	ui.Text(c, "Extension Market").FontSize(14).FontWeight(600)
	ui.Text(c, "Installed and configured extensions appear first. Select an extension to view and manage it.").FontSize(11).TextColor(t.TextMuted).Wrap()
	if len(entries) == 0 {
		ui.Text(c, "No extensions available. Refresh the market or add an MCP server.").FontSize(12).TextColor(t.TextMuted).Wrap()
	}
	for _, entry := range entries {
		entry := entry
		button := ui.ButtonBase(c.Key("market:"+entry.key)).FillWidth().Padding(9, 12).Radius(8).Label("Details: " + entry.name)
		if button.Hovered() || a.marketSelected == entry.key {
			button.Background(t.SurfaceHover)
		} else {
			button.Background(t.Surface)
		}
		button.Children(func() {
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, entry.name).FontSize(12).FontWeight(600).Grow(1)
				ui.Text(c, entry.state).FontSize(11).TextColor(t.TextMuted)
				if a.marketSelected == entry.key {
					ui.Text(c, "−").TextColor(t.TextMuted)
				} else {
					ui.Text(c, "+").TextColor(t.TextMuted)
				}
			})
		})
		if button.Clicked() {
			if a.marketSelected == entry.key {
				a.marketSelected = ""
			} else {
				a.marketSelected = entry.key
			}
			a.extensionConfirm, a.extensionSourceConfirm = "", ""
			a.mcpApproval, a.mcpRemove = nil, nil
			a.mcpToolsID = ""
		}
		if a.marketSelected == entry.key {
			a.marketSelectedDetails(c)
		}
	}
}

// marketPackageCards renders the selected generic package's lifecycle.
func (a *App) marketPackageCards(c *ui.Context) {
	theme := c.Theme()
	for _, p := range a.marketPackages {
		if a.marketSelected != "mcp:"+p.ID || p.ID == "lark" {
			continue
		}
		state := p.State
		if strings.TrimSpace(state) == "" {
			state = "not installed"
		}
		color := theme.TextMuted
		if state == "failed" {
			color = theme.Danger
		} else if p.Configured && p.Enabled && p.Trusted {
			color = theme.Success
		} else if p.Installed {
			color = theme.Warning
		}
		ui.Column(c).Padding(14).Gap(10).Radius(12).Background(theme.Surface).Border(1, theme.Border).Children(func() {
			ui.Row(c).AlignItems(ui.Center).Children(func() {
				ui.Column(c).Grow(1).Gap(2).Children(func() {
					ui.Text(c, p.Name).FontSize(15).FontWeight(600)
					ui.Text(c, p.Description).FontSize(11).TextColor(theme.TextMuted).Wrap()
				})
				ui.Text(c, state).FontSize(11).TextColor(color)
			})
			ui.Text(c, "Version: "+emptyFallback(p.Version, "not installed")+" · source: "+map[bool]string{true: "configured", false: "not configured"}[p.Configured]).FontSize(11).TextColor(theme.TextMuted)
			if p.LastError != "" {
				ui.Text(c, p.LastError).FontSize(11).TextColor(theme.Danger).Wrap()
			}
			if !p.Configured {
				if subtlePrimaryButton(c, "Install & enable", a.extensionBusy).Clicked() {
					a.installMarketPackage(p.ID)
				}
			} else {
				ui.Row(c).Gap(8).Wrap().Children(func() {
					if subtleButton(c, "Update & re-enable", a.extensionBusy).Clicked() {
						a.installMarketPackage(p.ID)
					}
					if p.Enabled && subtleButton(c, "Disable", a.extensionBusy).Clicked() {
						a.runExtensionOperation("Disabling "+p.ID+"…", func(_ context.Context, ctrl *appsession.Controller) error {
							return ctrl.SetExtensionEnabled("mcp", p.ID, false)
						})
					}
					label := "Uninstall completely"
					if a.extensionConfirm == "market-uninstall:"+p.ID {
						label = "Confirm uninstall"
					}
					if subtleButton(c, label, a.extensionBusy).Clicked() {
						a.uninstallMarketPackage(p.ID)
					}
				})
			}
		})
	}
}

func (a *App) resetLark() {
	if a.extensionConfirm != "reset" {
		a.extensionConfirm = "reset"
		return
	}
	a.extensionConfirm = ""
	a.extensionLarkVerified, a.extensionProjectVerified = false, false
	a.runExtensionOperation("Clearing source-scoped login state…", func(_ context.Context, ctrl *appsession.Controller) error { return ctrl.ResetLark() })
}

func (a *App) uninstallLark() {
	if a.extensionConfirm != "uninstall" {
		a.extensionConfirm = "uninstall"
		return
	}
	a.extensionConfirm = ""
	a.extensionLarkVerified, a.extensionProjectVerified = false, false
	a.runExtensionOperation("Removing source and managed helper…", func(_ context.Context, ctrl *appsession.Controller) error { return ctrl.UninstallLark() })
}

func (a *App) setGenericExtension(source appsession.ExtensionSourceView, enabled bool) {
	if a.status.Running {
		a.extensionErr = "Finish the current turn before changing an extension."
		return
	}
	key := source.Kind + ":" + source.ID
	if enabled && a.extensionSourceConfirm != key {
		if source.Kind == "mcp" {
			edit, err := a.ctrl.PrepareMCPEdit(source.ID)
			if err != nil {
				a.extensionErr = err.Error()
				return
			}
			a.mcpApproval = &mcpRemoveState{edit: edit}
		}
		a.extensionSourceConfirm = key
		a.extensionNote = "Review the executable endpoint and capabilities shown for " + key + ", then click Confirm enable."
		return
	}
	if enabled && source.Kind == "mcp" {
		// The detailed review card owns the actual confirmation button.
		a.extensionSourceConfirm, a.mcpApproval = "", nil
		return
	}
	a.extensionSourceConfirm = ""
	a.mcpApproval = nil
	a.runExtensionOperation("Updating "+source.Kind+":"+source.ID+"…", func(_ context.Context, ctrl *appsession.Controller) error {
		return ctrl.SetExtensionEnabled(source.Kind, source.ID, enabled)
	})
}

func (a *App) testGenericExtension(source appsession.ExtensionSourceView) {
	a.runExtensionOperation("Testing "+source.Kind+":"+source.ID+"…", func(ctx context.Context, ctrl *appsession.Controller) error {
		return ctrl.TestExtension(ctx, source.Kind, source.ID)
	})
}

func (a *App) extensionsSettingsView(c *ui.Context) {
	a.ensureExtensionAuthorizationStatus()
	theme := c.Theme()
	ui.Column(c).Padding(18, 20, 24, 20).Gap(14).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Children(func() {
			ui.Column(c).Grow(1).Gap(2).Children(func() {
				ui.Text(c, "Extensions").FontSize(16).FontWeight(600)
				ui.Text(c, "Install, review, authorize and diagnose extension processes without editing TOML.").FontSize(12).TextColor(theme.TextMuted)
			})
			if subtleButton(c, "+ Add MCP", a.extensionBusy || a.mcpAdd != nil && a.mcpAdd.busy).Clicked() {
				a.mcpAdd = newMCPAddForm()
			}
			if subtleButton(c, "Refresh", a.extensionBusy).Clicked() {
				a.loadExtensionSettings()
			}
		})

		if a.mcpAdd != nil {
			a.mcpAddView(c)
		}
		if a.mcpOAuth != nil {
			a.mcpAuthorizationView(c)
		}
		a.marketList(c)
		if a.marketSelected == "" {
			a.extensionStatus(c)
		}
	})
}

func (a *App) marketSelectedDetails(c *ui.Context) {
	theme := c.Theme()
	ui.Column(c).Gap(10).Children(func() {
		if a.marketSelected == "mcp:lark" {
			a.larkExtensionCard(c)
		} else {
			a.marketPackageCards(c)
			a.extensionStatus(c)
		}
		for _, source := range a.extensionSources {
			source := source
			if a.marketSelected != source.Kind+":"+source.ID || source.Kind == "mcp" && source.ID == "lark" {
				continue
			}
			ui.Row(c.Key(source.Kind+":"+source.ID)).Padding(10, 12).Gap(8).Radius(9).Background(theme.Surface).Border(1, theme.Border).AlignItems(ui.Center).Wrap().Children(func() {
				ui.Column(c).Grow(1).Gap(2).Children(func() {
					ui.Text(c, source.Kind+":"+source.ID).FontWeight(600)
					ui.Text(c, source.Type+" · "+source.State+" · "+source.Authentication).FontSize(11).TextColor(theme.TextMuted)
					ui.Text(c, source.Endpoint).FontSize(10).TextColor(theme.TextMuted).SingleLine().Ellipsis("…")
					ui.Text(c, fmt.Sprintf("Trust: %s · network: %t · private state: %t · executables: %d · tools: %d",
						map[bool]string{true: "approved", false: "needs review"}[source.Trusted], source.Network, source.StateDir, source.Executables, source.Tools)).FontSize(10).TextColor(theme.TextMuted)
				})
				if subtleButton(c, "Test", a.extensionBusy || !source.Enabled || !source.Trusted).Clicked() {
					a.testGenericExtension(source)
				}
				if source.Kind == "mcp" && strings.Contains(source.Type, "http") {
					if subtleButton(c, "Authorize", a.extensionBusy || !source.Enabled || !source.Trusted).Clicked() {
						a.startMCPAuthorization(source.ID)
					}
				}
				if source.Kind == "mcp" {
					if subtleButton(c, "Tools", a.extensionBusy).Clicked() {
						if a.mcpToolsID == source.ID {
							a.mcpToolsID = ""
						} else {
							a.mcpToolsID = source.ID
						}
					}
					if subtleButton(c, "Edit", a.extensionBusy || a.mcpAdd != nil && a.mcpAdd.busy).Clicked() {
						a.beginMCPEdit(source.ID)
					}
					removeLabel := "Remove"
					if a.mcpRemove != nil && a.mcpRemove.edit.ID == source.ID {
						removeLabel = "Confirm remove"
					}
					if subtleButton(c, removeLabel, a.extensionBusy).Clicked() {
						a.confirmMCPRemove(source.ID)
					}
				}
				label := "Enable"
				enable := !source.Enabled
				if !source.Trusted {
					enable = true
					switch {
					case a.extensionSourceConfirm == source.Kind+":"+source.ID && source.Kind == "mcp":
						label = "Cancel review"
					case a.extensionSourceConfirm == source.Kind+":"+source.ID:
						label = "Confirm enable"
					case source.Enabled:
						label = "Review & re-approve"
					default:
						label = "Approve & enable"
					}
				} else if source.Enabled {
					label = "Disable"
				} else if a.extensionSourceConfirm == source.Kind+":"+source.ID {
					label = "Confirm enable"
				}
				if subtleButton(c, label, a.extensionBusy).Clicked() {
					a.setGenericExtension(source, enable)
				}
			})
			if source.Kind == "mcp" && a.mcpToolsID == source.ID {
				a.mcpToolsView(c, source.ID)
			}
			if source.Kind == "mcp" && a.mcpApproval != nil && a.mcpApproval.edit.ID == source.ID {
				a.mcpApprovalView(c)
			}
		}
	})
}

func (a *App) docxExtensionCard(c *ui.Context) {
	theme := c.Theme()
	s := a.extensionDocx
	state := strings.TrimSpace(s.State)
	if state == "" {
		state = "not installed"
	}
	if s.Busy {
		state += " · in use now"
	}
	statusColor := theme.TextMuted
	if s.State == "failed" {
		statusColor = theme.Danger
	} else if s.Enabled && (s.State == "ready" || s.State == "on demand") {
		statusColor = theme.Success
	} else if s.UpdateAvailable || (s.Installed && !s.Configured) {
		statusColor = theme.Warning
	}
	ui.Column(c).Padding(14).Gap(12).Radius(12).Background(theme.Surface).Border(1, theme.Border).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Children(func() {
			ui.Column(c).Grow(1).Gap(2).Children(func() {
				ui.Text(c, "DOCX").FontSize(15).FontWeight(600)
				ui.Text(c, "Read, create and edit .docx files with headings, tables and images inside the workspace.").FontSize(11).TextColor(theme.TextMuted)
			})
			ui.Text(c, state).FontSize(11).TextColor(statusColor)
		})
		if s.LastAttempt != "" && s.State != "failed" {
			ui.Text(c, "Last attempt failed: "+s.LastAttempt+". This is history, not the current state; a successful call clears it.").FontSize(11).TextColor(theme.TextMuted).Wrap()
		}
		if s.LastError != "" && s.State == "failed" {
			ui.Text(c, s.LastError).FontSize(11).TextColor(theme.Danger).Wrap()
		}

		if s.Installed || s.Configured {
			ui.Text(c, "Bundled: "+emptyFallback(s.BundledVersion, "unknown")+
				" · installed: "+emptyFallback(s.InstalledVersion, "not installed")+
				" · active: "+emptyFallback(s.ActiveVersion, "not configured")).FontSize(11).TextColor(theme.TextMuted)
		}
		if s.UpdateAvailable {
			ui.Text(c, "A newer managed helper is available. Updating rewrites the fixed source and requires the normal enable review.").FontSize(11).TextColor(theme.Warning).Wrap()
			if subtlePrimaryButton(c, "Update & enable", a.extensionBusy).Clicked() {
				a.installDocx()
			}
		}

		switch {
		case !s.Installed && !s.Configured:
			ui.Text(c, "Downloads the signed helper from GitHub, retries configured GOLDER_MIRROR sources, then falls back to the bundled copy. No TOML or application credentials are required.").FontSize(11).TextColor(theme.TextMuted).Wrap()
			if subtlePrimaryButton(c, "Install & enable", a.extensionBusy).Clicked() {
				a.installDocx()
			}
		case s.Installed && !s.Configured:
			ui.Text(c, "The helper is installed but no MCP source exists yet. This writes the fixed disabled source, then enables it after the explicit button action.").FontSize(11).TextColor(theme.TextMuted).Wrap()
			if subtlePrimaryButton(c, "Configure & enable", a.extensionBusy).Clicked() {
				a.configureDocx()
			}
		case !s.Trusted:
			ui.Text(c, "The source is configured but not approved. Review its executable and capabilities, then approve it.").FontSize(11).TextColor(theme.Warning).Wrap()
			if subtlePrimaryButton(c, "Approve & enable", a.extensionBusy).Clicked() {
				a.setDocxEnabled(true)
			}
		case s.Enabled:
			if subtleButton(c, "Disable", a.extensionBusy).Clicked() {
				a.setDocxEnabled(false)
			}
		default:
			if subtlePrimaryButton(c, "Enable", a.extensionBusy).Clicked() {
				a.setDocxEnabled(true)
			}
		}

		if a.docxProgress != "" {
			ui.Text(c, a.docxProgress).FontSize(11).TextColor(theme.TextMuted).Wrap()
		}
		if a.extensionBusy && a.extensionCancel != nil && a.docxProgress != "" {
			if subtleButton(c, "Cancel download").Clicked() {
				a.extensionCancel()
				a.extensionNote = "Cancelling DOCX download…"
			}
		}
		if s.Installed || s.Configured {
			uninstallLabel := "Uninstall DOCX"
			if a.extensionConfirm == "docx-uninstall" {
				uninstallLabel = "Confirm uninstall DOCX"
			}
			if subtleButton(c, uninstallLabel, a.extensionBusy).Clicked() {
				a.uninstallDocx()
			}
		}
		a.extensionStatus(c)
	})
}

func emptyFallback(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

func (a *App) larkExtensionCard(c *ui.Context) {
	theme := c.Theme()
	bundledVersion, installedVersion, activeVersion := larkHelperVersions(a.extension)
	helperReady := larkHelperReady(a.extension)
	next := a.larkNextAction(helperReady)
	statusColor := theme.TextMuted
	if a.extension.State == "failed" {
		statusColor = theme.Danger
	} else if a.extension.Enabled && (a.extension.State == "ready" || a.extension.State == "on demand") {
		statusColor = theme.Success
	}
	stateText := a.extension.State
	if a.extension.Busy {
		stateText += " · in use now"
	}
	ui.Column(c).Padding(14).Gap(12).Radius(12).Background(theme.Surface).Border(1, theme.Border).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Children(func() {
			ui.Column(c).Grow(1).Gap(2).Children(func() {
				ui.Text(c, "Lark + Project").FontSize(15).FontWeight(600)
				ui.Text(c, a.extension.Description).FontSize(11).TextColor(theme.TextMuted)
			})
			ui.Text(c, stateText).FontSize(11).TextColor(statusColor)
		})
		if a.extension.State == "on demand" {
			text := "Ready on demand. Other idle conversations do not hold the shared login state lock."
			if a.extension.Busy {
				text = "In use now: an operation in this or another session holds the shared login state lock; a new call waits for it."
			}
			ui.Text(c, text).FontSize(11).TextColor(theme.TextMuted).Wrap()
		}
		if a.extension.LastAttempt != "" && a.extension.State != "failed" {
			ui.Text(c, "Last attempt failed: "+a.extension.LastAttempt+". This is history, not the current state; a successful call clears it.").FontSize(11).TextColor(theme.TextMuted).Wrap()
		}
		if hint := map[string]string{
			"install": "Install the bundled helper.", "update": "Update the helper.",
			"install-cli": "Detect or install lark-cli.", "save": "Review the paths and application credentials, then save.",
			"enable": "Review and enable the saved configuration.", "lark": "Authorize your Lark user.",
			"project": "Authorize your Project user.", "test": "Test the connection; authorize either service if needed.",
		}[next]; hint != "" {
			ui.Text(c, "Next: "+hint).FontSize(11).TextColor(theme.TextMuted).Wrap()
		}

		if !a.extension.Installed {
			ui.Text(c, "1. Install the signed, matching golder-lark helper. Nothing is configured or executed during discovery.").FontSize(12)
			ui.Text(c, "Bundled: "+bundledVersion).FontSize(11).TextColor(theme.TextMuted)
			installLabel := "Install"
			if a.extension.Configured {
				installLabel = "Install & rebind"
			}
			if subtlePrimaryButton(c, installLabel, a.extensionBusy).Clicked() {
				if a.extension.Configured {
					a.updateLarkPackage()
				} else {
					a.installLarkPackage()
				}
			}
			a.extensionStatus(c)
			return
		}

		ui.Text(c, "1. Package").FontWeight(600)
		ui.Text(c, "Bundled: "+bundledVersion).FontSize(12).TextColor(theme.TextMuted)
		ui.Text(c, "Installed latest: "+installedVersion).FontSize(12).TextColor(theme.TextMuted)
		ui.Text(c, "Active Source: "+activeVersion).FontSize(12).TextColor(map[bool]ui.Color{true: theme.Success, false: theme.Warning}[helperReady])
		if a.extension.UpdateAvailable {
			ui.Text(c, "Update the managed helper before authorization. Existing login state and named credentials will be preserved.").FontSize(11).TextColor(theme.Warning).Wrap()
			if subtlePrimaryButton(c, "Update helper", a.extensionBusy).Clicked() {
				a.updateLarkPackage()
			}
		}

		ui.Text(c, "2. Application and official CLIs").FontWeight(600).Padding(6, 0, 0, 0)
		extensionPathField(c, "Official lark-cli", &a.extensionEdit.LarkCLI, func() { a.chooseExtensionCLI(false) })
		extensionPathField(c, "Project/meegle CLI (optional)", &a.extensionEdit.ProjectCLI, func() { a.chooseExtensionCLI(true) })
		ui.Row(c).Gap(8).Wrap().Children(func() {
			if subtleButton(c, "Detect installed CLIs", a.extensionBusy).Clicked() {
				a.detectLarkCLIs()
			}
			if larkWizardButton(c, a.officialCLIInstallLabel(false), next == "install-cli", a.extensionBusy).Clicked() {
				a.installOfficialLarkCLI(false)
			}
			if subtleButton(c, a.officialCLIInstallLabel(true), a.extensionBusy).Clicked() {
				a.installOfficialLarkCLI(true)
			}
		})
		a.officialCLIInstallStatus(c)
		ui.Text(c, "Installs pinned official native releases with SHA-256/SHA-512 verification; npm and Node are not required.").FontSize(10.5).TextColor(theme.TextMuted).Wrap()
		ui.Field(c, "Application ID", func() { ui.TextInput(c, &a.extensionEdit.AppID).FillWidth().Placeholder("cli_…") })
		ui.Field(c, "App Secret credential name", func() {
			ui.TextInput(c, &a.extensionEdit.CredentialName).FillWidth().Placeholder("lark-app-secret")
		})
		available := larkCredentialAvailable(a.extension, a.extensionEdit)
		ui.Field(c, "New App Secret", func() {
			ui.TextInput(c, &a.extensionEdit.NewAppSecret).Password().FillWidth().Label("Lark App Secret").Placeholder(credentialPlaceholder(available, "Enter an App Secret"))
		})
		if available {
			ui.Text(c, "Credential available · type a new secret to replace it.").FontSize(11).TextColor(theme.TextMuted)
		}
		ui.Text(c, "App Secrets use the same AES-256-GCM encrypted credential store.").FontSize(11).TextColor(theme.TextMuted)
		ui.Field(c, "Project host", func() {
			ui.TextInput(c, &a.extensionEdit.ProjectHost).FillWidth().Placeholder("project.feishu.cn")
		})
		ui.Text(c, "Services").FontSize(12).FontWeight(600)
		ui.Row(c).Gap(10).Wrap().Children(func() {
			for _, domain := range larkDomainOrder {
				domain := domain
				checked := a.extensionDomains[domain]
				if ui.Checkbox(c, &checked, domain).Changed() {
					a.extensionDomains[domain] = checked
				}
			}
		})
		if larkWizardButton(c, "Save configuration", next == "save", a.extensionBusy).Clicked() {
			a.configureLark()
		}

		ui.Text(c, "3. Review and enable").FontWeight(600).Padding(6, 0, 0, 0)
		ui.Text(c, "Runs a checksum-verified helper with network access, a private HOME, and only the official CLI paths shown above. Business writes still require normal tool approval.").
			FontSize(11).TextColor(theme.TextMuted).MaxWidth(650)
		if a.extension.Configured && !a.extension.Trusted {
			ui.Text(c, "The source or its dependencies changed since the last approval. Review and re-approve before authorizing or testing.").
				FontSize(11).TextColor(theme.Warning).Wrap()
		}
		if a.extension.Configured {
			if !a.extension.Trusted {
				label := "Approve & enable"
				if a.extension.Enabled {
					label = "Review & re-approve"
				}
				if larkWizardButton(c, label, next == "enable", a.extensionBusy || !helperReady || next == "save" || next == "install-cli").Clicked() {
					a.setLarkEnabled(true)
				}
			}
			if a.extension.Enabled && subtleButton(c, "Disable", a.extensionBusy).Clicked() {
				a.setLarkEnabled(false)
			}
		}

		ui.Text(c, "4. Personal authorization").FontWeight(600).Padding(6, 0, 0, 0)
		ui.Text(c, "Application: "+larkApplicationStatus(a.extension)).FontSize(11).TextColor(theme.TextMuted)
		// Authentication describes the MCP source/transport, not the native
		// CLIs' user grants. Only service probes can describe personal login.
		ui.Text(c, "Lark authorization: "+larkServiceStatusLabel(a.extensionLarkStatus)).FontSize(11).TextColor(theme.TextMuted)
		if len(a.extensionLarkMissingScopes) > 0 {
			ui.Text(c, "Some app permissions are not granted; authorized features remain available.").FontSize(11).TextColor(theme.TextMuted).Wrap()
		}
		ui.Text(c, "Project authorization: "+larkServiceStatusLabel(a.extensionProjectStatus)).FontSize(11).TextColor(theme.TextMuted)
		ui.Text(c, "Authorization status is checked separately; an unavailable check does not mean you need to log in again.").FontSize(10.5).TextColor(theme.TextMuted).Wrap()
		projectConfigured := projectAuthorizationConfigured(a.extension, a.extensionEdit)
		if strings.TrimSpace(a.extensionEdit.ProjectCLI) != "" && !projectConfigured {
			ui.Text(c, "Save the Project CLI and host, then approve the updated configuration before authorizing Project.").FontSize(11).TextColor(theme.Warning).Wrap()
		}
		unsaved := next == "save" || next == "install-cli"
		ui.Row(c).Gap(8).Wrap().Children(func() {
			if larkWizardButton(c, "Authorize Lark", next == "lark", a.extensionBusy || a.extensionStatusCancel != nil || !a.extension.Enabled || !a.extension.Trusted || !helperReady || unsaved).Clicked() {
				a.authorizeLark("lark")
			}
			if larkWizardButton(c, "Authorize Project", next == "project", a.extensionBusy || a.extensionStatusCancel != nil || !a.extension.Enabled || !a.extension.Trusted || !helperReady || !projectConfigured || unsaved).Clicked() {
				a.authorizeLark("project")
			}
			if larkWizardButton(c, "Test connection", next == "test", a.extensionBusy || a.extensionStatusCancel != nil || !a.extension.Enabled || !a.extension.Trusted || !helperReady || unsaved).Clicked() {
				a.testLark()
			}
			if (a.extensionLarkStatus == "unknown" || a.extensionProjectStatus == "unknown") && subtleButton(c, "Retry authorization status", a.extensionBusy).Clicked() {
				a.resetExtensionAuthorizationStatus()
			}
			if a.extensionBusy && a.extensionCancel != nil {
				if subtleButton(c, "Cancel authorization").Clicked() {
					a.extensionCancel()
				}
			}
		})
		if a.extensionBusy && a.extensionAuthURL != "" {
			if a.extensionAuthCode != "" {
				ui.Text(c, "Enter this authorization code on the Project page: "+a.extensionAuthCode).FontSize(12).Wrap()
			}
			if a.extensionAuthQR != nil {
				ui.Text(c, "Scan with your phone to authorize.").FontSize(12).Wrap()
				ui.Image(c, a.extensionAuthQR).Size(200, 200)
			}
		}

		a.extensionStatus(c)
		ui.Row(c).Gap(8).Padding(8, 0, 0, 0).Children(func() {
			resetLabel := "Reset local login"
			if a.extensionConfirm == "reset" {
				resetLabel = "Confirm reset"
			}
			if subtleButton(c, resetLabel, a.extensionBusy || !a.extension.Configured).Clicked() {
				a.resetLark()
			}
			uninstallLabel := "Uninstall"
			if a.extensionConfirm == "uninstall" {
				uninstallLabel = "Confirm uninstall"
			}
			if subtleButton(c, uninstallLabel, a.extensionBusy).Clicked() {
				a.uninstallLark()
			}
		})
	})
}

func larkApplicationStatus(extension appsession.LarkExtensionSettings) string {
	if extension.Configured && strings.TrimSpace(extension.AppID) != "" && extension.CredentialAvailable {
		return "Configured"
	}
	return "Missing or incomplete"
}

func larkServiceStatusLabel(status string) string {
	switch status {
	case "checking":
		return "Checking…"
	case "authorized":
		return "Authorized"
	case "required":
		return "Authorization required"
	case "unavailable":
		return "Not configured"
	case "unknown":
		return "Could not determine; retry"
	default:
		return "Not checked"
	}
}

func larkHelperVersions(extension appsession.LarkExtensionSettings) (bundled, installed, active string) {
	bundled = strings.TrimSpace(extension.BundledVersion)
	if bundled == "" {
		bundled = "Unknown"
	}
	installed = strings.TrimSpace(extension.InstalledVersion)
	if installed == "" {
		installed = strings.TrimSpace(extension.Version)
	}
	active = strings.TrimSpace(extension.ActiveVersion)
	if active == "" && extension.Configured {
		active = strings.TrimSpace(extension.Version)
	}
	if installed == "" {
		installed = "Not installed"
	}
	if active == "" {
		active = "Not configured"
	}
	return bundled, installed, active
}

func larkHelperReady(extension appsession.LarkExtensionSettings) bool {
	bundled, _, active := larkHelperVersions(extension)
	if !extension.Configured || strings.TrimSpace(extension.BundledVersion) == "" {
		return false
	}
	if bundled == "dev" {
		return true
	}
	return extension.ActiveManaged && active == bundled && !extension.UpdateAvailable
}

func extensionPathField(c *ui.Context, label string, value *string, choose func()) {
	ui.Field(c, label, func() {
		ui.Row(c).Gap(6).Children(func() {
			ui.TextInput(c, value).Grow(1).Placeholder("Choose an absolute native executable")
			if subtleButton(c, "Choose…").Clicked() {
				choose()
			}
		})
	})
}

func (a *App) extensionStatus(c *ui.Context) {
	theme := c.Theme()
	if a.extensionErr != "" {
		ui.Text(c, a.extensionErr).FontSize(12).TextColor(theme.Danger).Wrap()
		if subtleButton(c, "Dismiss", a.extensionBusy).Clicked() {
			a.extensionErr = ""
		}
	} else if a.extensionNote != "" {
		ui.Text(c, a.extensionNote).FontSize(12).TextColor(theme.TextMuted).Wrap()
	}
	if a.extension.LastError != "" && a.extension.LastError != a.extensionErr {
		text, color := a.extension.LastAttempt, theme.TextMuted
		if text == "" {
			text = a.extension.LastError
		}
		if a.extension.State == "failed" {
			color = theme.Danger
		} else {
			text = "Last attempt failed: " + text
		}
		ui.Text(c, text).FontSize(11).TextColor(color).Wrap()
	}
}
