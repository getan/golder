// Package extensioncmd is the shared text command surface for the CLI, REPL and
// TUI. It is not registered as a model tool. Connecting is an operator action.
package extensioncmd

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/getan/golder/internal/extensions"
	"github.com/spf13/pflag"
)

type Response struct {
	Text      string
	Prompt    string
	SkillName string
}

// Seams keep the admin Lark helper update testable without network access.
var (
	installLarkRelease = extensions.InstallLarkRelease
	rebindLarkSource   = extensions.RebindLarkSource
	larkReleaseFor     = extensions.LarkReleaseFor
)

func RenderList(m *extensions.Manager, kind string) string {
	m.RefreshLiveState()
	var b strings.Builder
	if kind != "skills" {
		b.WriteString("Tool sources\n")
		for _, s := range m.List() {
			if kind == "mcp" && s.Ref.Kind != "mcp" || kind == "plugin" && s.Ref.Kind != "plugin" {
				continue
			}
			n := 0
			for _, t := range s.Tools {
				if t.State == "available" {
					n++
				}
			}
			status := s.State
			if s.Busy {
				status += " · in use now"
			}
			fmt.Fprintf(&b, "  %s  [%s]  %s · %s · %d/%d tools\n", s.Ref, s.Type, status, s.Trust, n, len(s.Tools))
			if s.LastError != "" && s.State != "failed" {
				fmt.Fprintf(&b, "    last attempt: %s\n", extensions.LastAttemptText(s))
			}
		}
		if kind == "extensions" {
			var shown bool
			for _, p := range m.PackageViews() {
				if p.Configured {
					continue
				}
				if !shown {
					b.WriteString("Available packages (not enabled)\n")
					shown = true
				}
				fmt.Fprintf(&b, "  %s  [%s]  %s\n    next: %s\n", p.Name, p.Type, p.State, p.NextAction)
			}
		}
	}
	if kind == "skills" {
		b.WriteString("Skills\n")
		for _, s := range m.SkillViews() {
			owner := "user"
			if s.ProvidedBy != "" {
				owner = "provided by " + s.ProvidedBy
			}
			fmt.Fprintf(&b, "  %s  [Skill]  %s · %s\n", s.Name, s.State, owner)
		}
	}
	return b.String()
}
func Detail(m *extensions.Manager, ref extensions.SourceRef) (string, error) {
	m.RefreshLiveState()
	for _, s := range m.List() {
		if s.Ref == ref {
			b, _ := json.MarshalIndent(s, "", "  ")
			return string(b), nil
		}
	}
	return "", errors.New("extension not found")
}

func Execute(ctx context.Context, m *extensions.Manager, kind string, args []string) (Response, error) {
	if m == nil {
		return Response{}, errors.New("extension manager unavailable")
	}
	if len(args) == 0 || args[0] == "list" || args[0] == "doctor" {
		return Response{Text: RenderList(m, kind)}, nil
	}
	op := args[0]
	if len(args) < 2 {
		return Response{}, errors.New("usage: /" + kind + " <inspect|tools|logs|enable|disable|connect|disconnect|refresh|prompts|resources> <id>")
	}
	id := args[1]
	if kind == "skills" {
		if op == "enable" || op == "disable" {
			if !m.SetSkillEnabled(id, op == "enable") {
				return Response{}, errors.New("skill not found")
			}
			return Response{Text: "Skill " + id + " " + op + "d for this session"}, nil
		}
		s := m.Skill(id)
		if s == nil {
			return Response{}, errors.New("skill unavailable")
		}
		switch op {
		case "inspect":
			return Response{Text: s.Frontmatter.Name + " [Skill]\n" + s.Path + "\n" + s.Frontmatter.Description}, nil
		case "preview":
			return Response{Text: s.Body}, nil
		case "use":
			return Response{Text: "Using skill · " + s.Frontmatter.Name, Prompt: s.SlashCommand().Expand(strings.Join(args[2:], " ")), SkillName: s.Frontmatter.Name}, nil
		}
		return Response{}, errors.New("unknown skill action")
	}
	ref := extensions.SourceRef{Kind: kind, ID: id}
	if kind == "extensions" {
		k, v, ok := strings.Cut(id, ":")
		if !ok {
			return Response{}, errors.New("use plugin:<id> or mcp:<id>")
		}
		ref = extensions.SourceRef{Kind: k, ID: v}
	}
	if op == "inspect" {
		s, e := Detail(m, ref)
		return Response{Text: s}, e
	}
	if op == "logs" {
		s, e := m.Logs(ref)
		return Response{Text: s}, e
	}
	if op == "tools" || op == "prompts" || op == "resources" {
		for _, s := range m.List() {
			if s.Ref != ref {
				continue
			}
			var b []byte
			switch op {
			case "tools":
				b, _ = json.MarshalIndent(s.Tools, "", "  ")
			case "prompts":
				b, _ = json.MarshalIndent(s.Prompts, "", "  ")
			case "resources":
				b, _ = json.MarshalIndent(s.Resources, "", "  ")
			}
			return Response{Text: string(b)}, nil
		}
		return Response{}, errors.New("extension not found")
	}
	var err error
	switch op {
	case "setup":
		variant := ""
		if len(args) > 2 {
			variant = args[2]
		}
		if len(args) > 3 {
			return Response{}, errors.New("setup accepts only a declared variant name, not executable arguments")
		}
		err = runSetup(ctx, m, ref, variant)
	case "reset":
		if !contains(args[2:], "--yes") {
			return Response{}, errors.New("reset deletes this source's local login state; confirm with reset <id> --yes")
		}
		err = m.Reset(ref)
	case "enable":
		if !contains(args[2:], "--yes") {
			return Response{}, errors.New("enable requires explicit approval: inspect the source, then enable <id> --yes")
		}
		if ref.Kind == "mcp" {
			var reviewed extensions.MCPEdit
			reviewed, err = m.PrepareMCPEdit(ref.ID)
			if err == nil {
				err = m.EnableReviewedMCP(reviewed, contains(args[2:], "--save"))
			}
			break
		}
		if contains(args[2:], "--save") {
			err = m.Approve(ref)
		} else {
			err = m.ApproveSession(ref)
		}
		if err == nil {
			err = m.Enable(ref)
		}
	case "disable":
		if ref.Kind == "mcp" && contains(args[2:], "--save") {
			var reviewed extensions.MCPEdit
			reviewed, err = m.PrepareMCPEdit(ref.ID)
			if err == nil {
				err = m.DisableReviewedMCP(reviewed)
			}
		} else {
			err = m.Disable(ref)
		}
	case "connect", "test":
		err = m.Connect(ctx, ref)
	case "disconnect":
		err = m.Disconnect(ref)
	case "refresh":
		err = m.Refresh(ctx, ref)
	case "reconnect":
		if err = m.Disconnect(ref); err == nil {
			err = m.Connect(ctx, ref)
		}
	case "prompt":
		if len(args) < 3 {
			return Response{}, errors.New("prompt requires a name and optional JSON string arguments")
		}
		values := map[string]string{}
		if len(args) > 3 {
			if e := json.Unmarshal([]byte(strings.Join(args[3:], " ")), &values); e != nil {
				return Response{}, errors.New("prompt arguments must be a JSON object of strings")
			}
		}
		s, e := m.Prompt(ctx, ref, args[2], values)
		return Response{Text: s}, e
	case "resource":
		if len(args) != 3 {
			return Response{}, errors.New("resource requires a URI")
		}
		s, e := m.Resource(ctx, ref, args[2])
		return Response{Text: s}, e
	default:
		return Response{}, errors.New("unknown extension action")
	}
	if err != nil {
		return Response{}, err
	}
	if ref.Kind != "mcp" && contains(args[2:], "--save") && (op == "enable" || op == "disable") {
		c, e := m.Config(ref)
		if e != nil {
			return Response{}, e
		}
		c.Enabled = op == "enable"
		if e = extensions.WriteSource(extensions.ConfigPath(), ref, &c); e != nil {
			return Response{}, e
		}
	}
	return Response{Text: ref.String() + ": " + op + " completed"}, nil
}

func contains(args []string, v string) bool {
	for _, a := range args {
		if a == v {
			return true
		}
	}
	return false
}

// Run handles standalone administration without a build version; update-helper
// needs one, so the CLI entry point calls RunVersion.
func Run(kind string, args []string, in io.Reader, out, errOut io.Writer) int {
	return RunVersion(kind, "", args, in, out, errOut)
}

// RunVersion handles standalone administration. --yes is explicit operator
// consent, not a model-controlled permission. No commands here call business
// tools.
func RunVersion(kind, version string, args []string, in io.Reader, out, errOut io.Writer) int {
	jsonOutput := contains(args, "--json")
	fail := func(err error) int {
		if jsonOutput {
			_ = json.NewEncoder(errOut).Encode(map[string]any{"error": map[string]string{"code": "extension_error", "message": err.Error()}})
		} else {
			fmt.Fprintln(errOut, "golder:", err)
		}
		return 1
	}
	fs := pflag.NewFlagSet(kind, pflag.ContinueOnError)
	fs.SetOutput(errOut)
	fs.Usage = func() {}
	var yes, j, refresh bool
	var transport, url, id string
	var stateDir, callScopedState bool
	fs.BoolVar(&yes, "yes", false, "Approve this exact source and launch ceiling")
	fs.BoolVar(&j, "json", false, "JSON output")
	fs.BoolVar(&refresh, "refresh", false, "refresh the signed extras market catalog")
	fs.StringVar(&transport, "transport", "stdio", "stdio or http")
	fs.StringVar(&url, "url", "", "MCP endpoint")
	fs.StringVar(&id, "id", "", "Plugin identifier")
	fs.BoolVar(&stateDir, "state-dir", false, "give the extension a persistent private HOME under $GOLDER_HOME")
	fs.BoolVar(&callScopedState, "call-scoped-state", false, "allow a stdio helper with state_dir to run once per tool call instead of holding a lifetime lock")
	if e := fs.Parse(args); e != nil {
		if errors.Is(e, pflag.ErrHelp) {
			fmt.Fprintf(out, "Usage: golder %s <action> [id] [flags]\n", kind)
			if kind == "extensions" {
				fmt.Fprintln(out, "  list | doctor           data-only extension source overview")
				fmt.Fprintln(out, "  market                 list signed extras market entries")
				fmt.Fprintln(out, "  install | update <id> --yes    install and enable a market plugin")
				fmt.Fprintln(out, "  uninstall <id> --yes          remove package, source and local state")
			} else {
				fmt.Fprintln(out, "  list | inspect | tools | logs | prompts | resources")
				fmt.Fprintln(out, "  enable | disable | remove | test | reset <id>")
				fmt.Fprintln(out, "  setup <id> [variant]     explicit user authorization; private browser QR or terminal fallback")
				if kind == "mcp" {
					fmt.Fprintln(out, "  add <id> --transport stdio -- <program> [args...]")
					fmt.Fprintln(out, "  add <id> --transport http --url <url>")
					fmt.Fprintln(out, "  add <id> --transport stdio --state-dir -- <program> [args...]   persistent HOME for daemons that keep a login or socket")
					fmt.Fprintln(out, "  add <id> --transport stdio --state-dir --call-scoped-state -- <program> [args...]   stateless helper proxying to a shared daemon")
					fmt.Fprintln(out, "  update-helper lark --yes   install the matching golder-lark and require review")
				} else {
					fmt.Fprintln(out, "  add <manifest-or-executable> [--id <id>]")
				}
			}
			fmt.Fprintln(out, "\nRegistration is disabled by default. test starts third-party code/connection, but never invokes a business tool.")
			fs.SetOutput(out)
			fs.PrintDefaults()
			return 0
		}
		return 2
	}
	pos := fs.Args()
	if len(pos) == 0 {
		pos = []string{"list"}
	}
	op := pos[0]
	if op == "add" {
		if len(pos) < 2 {
			return fail(errors.New("add requires a source id or plugin path"))
		}
		ref := extensions.SourceRef{Kind: kind, ID: pos[1]}
		c := extensions.SourceConfig{}
		if kind == "mcp" {
			c.Transport = transport
			c.URL = url
			c.StateDir = stateDir
			c.CallScopedState = callScopedState
			if transport == "stdio" {
				if len(pos) < 3 {
					return fail(errors.New("stdio requires -- <program> [args...]"))
				}
				c.Command = pos[2]
				c.Args = pos[3:]
			}
			if c.StateDir && transport != "stdio" {
				return fail(errors.New("state_dir requires a local stdio process"))
			}
			if c.CallScopedState && (!c.StateDir || transport != "stdio") {
				return fail(errors.New("call_scoped_state requires state_dir with a local stdio process"))
			}
		} else if kind == "plugin" {
			p, e := filepath.Abs(pos[1])
			if e != nil {
				return fail(e)
			}
			ref.ID = id
			if ref.ID == "" {
				ref.ID = strings.TrimSuffix(filepath.Base(p), filepath.Ext(p))
			}
			if strings.HasSuffix(p, ".toml") {
				c.Runtime = "cli"
				c.Manifest = p
				if id == "" {
					ref.ID = filepath.Base(filepath.Dir(p))
				}
			} else {
				c.Runtime = "rpc"
				c.Command = p
			}
		} else {
			return fail(errors.New("use plugin add or mcp add"))
		}
		if e := extensions.WriteNewSource(extensions.ConfigPath(), ref, c); e != nil {
			return fail(e)
		}
		if j {
			_ = json.NewEncoder(out).Encode(map[string]any{"source": ref, "enabled": false})
		} else {
			fmt.Fprintln(out, "Registered", ref, "(disabled; no code executed)")
		}
		return 0
	}
	m, e := extensions.New(extensions.Options{})
	if e != nil {
		return fail(e)
	}
	defer m.Close()
	if op == "list" || op == "doctor" {
		if j {
			if kind == "extensions" {
				_ = json.NewEncoder(out).Encode(map[string]any{"sources": m.List(), "packages": m.PackageViews()})
			} else {
				var filtered []extensions.Snapshot
				for _, s := range m.List() {
					if s.Ref.Kind == kind {
						filtered = append(filtered, s)
					}
				}
				_ = json.NewEncoder(out).Encode(filtered)
			}
		} else {
			fmt.Fprint(out, RenderList(m, kind))
		}
		return 0
	}
	if kind == "extensions" && (op == "market" || op == "install" || op == "update" || op == "uninstall") {
		market, marketErr := extensions.NewMarketService(m)
		if marketErr != nil {
			return fail(marketErr)
		}
		if op == "market" {
			if refresh {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				marketErr = market.RefreshDefault(ctx)
				cancel()
				if marketErr != nil {
					return fail(marketErr)
				}
			}
			if j {
				_ = json.NewEncoder(out).Encode(market.List())
			} else {
				for _, plugin := range market.List() {
					fmt.Fprintf(out, "%s  %s  %s\n", plugin.ID, plugin.Version, plugin.Description)
				}
			}
			return 0
		}
		if len(pos) < 2 {
			return fail(errors.New(op + " requires a market plugin id"))
		}
		if !yes {
			return fail(errors.New(op + " requires explicit confirmation: add --yes after reviewing the market entry"))
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		var opErr error
		switch op {
		case "install", "update":
			opErr = market.InstallAndEnable(ctx, pos[1], extensions.MarketInstallOptions{}, nil)
		case "uninstall":
			opErr = market.Uninstall(ctx, pos[1], extensions.MarketUninstallOptions{}, nil)
		}
		if opErr != nil {
			return fail(opErr)
		}
		fmt.Fprintln(out, pos[1], op, "completed")
		return 0
	}
	if op == "update-helper" {
		if kind != "mcp" || len(pos) < 2 || pos[1] != "lark" {
			return fail(errors.New("update-helper is only available for mcp lark"))
		}
		release, e := larkReleaseFor(version)
		if e != nil {
			return fail(e)
		}
		if !yes {
			fmt.Fprintf(errOut, "Install golder-lark %s from %s, then disable the Lark source for review? Type yes to continue:\n", release.Version, release.ArchiveURL)
			line, _ := bufio.NewReader(in).ReadString('\n')
			if strings.TrimSpace(line) != "yes" {
				return fail(errors.New("update not confirmed"))
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		pkg, e := installLarkRelease(ctx, version)
		if e == nil {
			e = rebindLarkSource(m, pkg)
		}
		if e != nil {
			return fail(e)
		}
		if j {
			_ = json.NewEncoder(out).Encode(map[string]string{"helper": pkg.Version, "status": "installed; source disabled for review"})
		} else {
			fmt.Fprintln(out, "Lark helper", pkg.Version, "installed; source disabled — review and enable it again")
		}
		return 0
	}
	if len(pos) < 2 {
		return fail(errors.New("action requires a source id"))
	}
	ref := extensions.SourceRef{Kind: kind, ID: pos[1]}
	if kind == "mcp" && ref.ID == "lark" && (op == "enable" || op == "setup" || op == "test" || op == "connect") {
		if active, ok := extensions.LarkActiveHelperVersion(m); ok && active != extensions.LarkHelperVersion() {
			if _, err := larkReleaseFor(version); err == nil {
				return fail(fmt.Errorf("Lark helper %s does not match this build's %s; run: golder mcp update-helper lark --yes", active, extensions.LarkHelperVersion()))
			}
			fmt.Fprintf(errOut, "golder: warning: Lark helper %s differs from this build's %s; no installable release is available\n", active, extensions.LarkHelperVersion())
		}
	}
	if op == "enable" || op == "disable" || op == "remove" {
		if kind == "mcp" {
			reviewed, e := m.PrepareMCPEdit(ref.ID)
			if e != nil {
				return fail(e)
			}
			if op == "enable" && !yes {
				fmt.Fprintln(errOut, "Approve", ref, "? This permits third-party code/connection inside its configured launch ceiling.")
				fmt.Fprintln(errOut, "Run inspect first; type yes to approve:")
				line, _ := bufio.NewReader(in).ReadString('\n')
				if strings.TrimSpace(line) != "yes" {
					return fail(errors.New("not approved"))
				}
			}
			switch op {
			case "enable":
				e = m.EnableReviewedMCP(reviewed, true)
			case "disable":
				e = m.DisableReviewedMCP(reviewed)
			case "remove":
				e = m.RemoveMCP(reviewed)
			}
			if e != nil {
				return fail(e)
			}
			if j {
				_ = json.NewEncoder(out).Encode(map[string]any{"source": ref, "action": op})
			} else {
				fmt.Fprintln(out, ref, op+" saved; applies to future sessions")
			}
			return 0
		}
		c, e := m.Config(ref)
		if e != nil {
			return fail(e)
		}
		if op == "enable" {
			if !yes {
				fmt.Fprintln(errOut, "Approve", ref, "? This permits third-party code/connection inside its configured launch ceiling.")
				fmt.Fprintln(errOut, "Run inspect first; type yes to approve:")
				line, _ := bufio.NewReader(in).ReadString('\n')
				if strings.TrimSpace(line) != "yes" {
					return fail(errors.New("not approved"))
				}
			}
			if e = m.Approve(ref); e != nil {
				return fail(e)
			}
			c.Enabled = true
		} else {
			c.Enabled = false
		}
		var next *extensions.SourceConfig = &c
		if op == "remove" {
			next = nil
		}
		if e = extensions.WriteSource(extensions.ConfigPath(), ref, next); e != nil {
			return fail(e)
		}
		if j {
			_ = json.NewEncoder(out).Encode(map[string]any{"source": ref, "action": op})
		} else {
			fmt.Fprintln(out, ref, op+" saved; applies to future sessions")
		}
		return 0
	}
	if op == "inspect" || op == "tools" || op == "prompts" || op == "resources" {
		r, e := Execute(context.Background(), m, kind, pos)
		if e != nil {
			return fail(e)
		}
		fmt.Fprintln(out, r.Text)
		return 0
	}
	duration := 30 * time.Second
	if op == "setup" {
		duration = 10 * time.Minute
	}
	if op == "reset" {
		if !yes {
			fmt.Fprintln(errOut, "Delete this source's local login state (not server-side consent)? Type yes to confirm:")
			line, _ := bufio.NewReader(in).ReadString('\n')
			if strings.TrimSpace(line) != "yes" {
				return fail(errors.New("reset not confirmed"))
			}
		}
		pos = append(pos, "--yes")
	}
	signalCtx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	ctx, cancel := context.WithTimeout(signalCtx, duration)
	defer cancel()
	ctx = WithSetupDisplay(ctx, func(text string) { fmt.Fprintln(errOut, text) })
	r, e := Execute(ctx, m, kind, pos)
	if e != nil {
		return fail(e)
	}
	if j {
		_ = json.NewEncoder(out).Encode(map[string]string{"status": r.Text})
	} else {
		fmt.Fprintln(out, r.Text)
	}
	return 0
}
