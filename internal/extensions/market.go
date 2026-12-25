package extensions

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

//go:embed market.json
var embeddedMarketJSON []byte

const marketSchemaVersion = 1

const (
	MarketCatalogURL          = "https://github.com/getan/golder-extras/releases/latest/download/market.json"
	MarketCatalogSignatureURL = "https://github.com/getan/golder-extras/releases/latest/download/market.json.sig"
	marketPublicKeyBase64     = "K7K7SssGwb1tiKcec5oJrfrBfFWOzXBrtyof89At9Os="
)

// DefaultMarketPublicKey is compiled into Golder. A market release cannot
// replace this key; rotating it requires a Golder release.
func DefaultMarketPublicKey() ed25519.PublicKey {
	raw, _ := base64.StdEncoding.DecodeString(marketPublicKeyBase64)
	return ed25519.PublicKey(raw)
}

// MarketCatalog is the signed, declarative index published by golder-extras.
// The embedded copy is a trusted offline fallback; remote copies must pass
// VerifyMarketCatalog before they replace it.
type MarketCatalog struct {
	Schema     int            `json:"schema"`
	Repository string         `json:"repository"`
	Plugins    []MarketPlugin `json:"plugins"`
}

type MarketPlugin struct {
	ID          string           `json:"id"`
	Name        string           `json:"name"`
	Description string           `json:"description"`
	Publisher   string           `json:"publisher"`
	Version     string           `json:"version"`
	Protocol    string           `json:"protocol"`
	UIProfile   string           `json:"ui_profile,omitempty"`
	Entry       MarketEntry      `json:"entry"`
	Source      MarketSource     `json:"source"`
	Daemon      *MarketEntry     `json:"daemon,omitempty"`
	Artifacts   []MarketArtifact `json:"artifacts"`
	DocsURL     string           `json:"docs_url,omitempty"`
}

type MarketEntry struct {
	Binary string   `json:"binary"`
	Args   []string `json:"args,omitempty"`
}

type MarketSource struct {
	Transport       string              `json:"transport"`
	Network         bool                `json:"network,omitempty"`
	StateDir        bool                `json:"state_dir,omitempty"`
	CallScopedState bool                `json:"call_scoped_state,omitempty"`
	CallTimeout     string              `json:"call_timeout,omitempty"`
	StartupTimeout  string              `json:"startup_timeout,omitempty"`
	AllowedTools    []string            `json:"allowed_tools,omitempty"`
	DisallowedTools []string            `json:"disallowed_tools,omitempty"`
	ConfirmTools    []string            `json:"confirm_tools,omitempty"`
	AggregateTools  []string            `json:"aggregate_tools,omitempty"`
	Setup           []string            `json:"setup,omitempty"`
	SetupVariants   map[string][]string `json:"setup_variants,omitempty"`
	SetupOrigins    []string            `json:"setup_origins,omitempty"`
	Executables     []string            `json:"executables,omitempty"`
}

type MarketArtifact struct {
	OS     string `json:"os"`
	Arch   string `json:"arch"`
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type MarketProgress struct {
	Stage      string
	Downloaded int64
	Total      int64
}

type MarketInstallOptions struct {
	Version string
	// Artifact is a local verified fixture or offline archive. Production UI
	// leaves it empty and uses the signed catalog URL.
	Artifact string
}

type MarketUninstallOptions struct {
	RevokeRemote bool
}

type MarketService struct {
	manager *Manager
	catalog MarketCatalog
	client  *http.Client
}

type marketDaemonHandle struct {
	stop func()
}

var marketDaemons = struct {
	sync.Mutex
	items map[string]marketDaemonHandle
}{items: make(map[string]marketDaemonHandle)}

// NewMarketService creates the host-side market facade. It performs no network
// access and does not execute any plugin.
func NewMarketService(manager *Manager) (*MarketService, error) {
	if manager == nil || manager.closed.Load() {
		return nil, errors.New("extension manager unavailable")
	}
	catalog, err := parseMarketCatalog(embeddedMarketJSON)
	if err != nil {
		return nil, err
	}
	return &MarketService{
		manager: manager,
		catalog: catalog,
		client:  &http.Client{Timeout: 5 * time.Minute},
	}, nil
}

func parseMarketCatalog(raw []byte) (MarketCatalog, error) {
	var catalog MarketCatalog
	if err := json.Unmarshal(raw, &catalog); err != nil {
		return MarketCatalog{}, fmt.Errorf("market catalog: parse: %w", err)
	}
	if catalog.Schema != marketSchemaVersion {
		return MarketCatalog{}, fmt.Errorf("market catalog: unsupported schema %d", catalog.Schema)
	}
	seen := make(map[string]bool, len(catalog.Plugins))
	for i := range catalog.Plugins {
		p := &catalog.Plugins[i]
		if err := validateMarketPlugin(*p); err != nil {
			return MarketCatalog{}, fmt.Errorf("market catalog plugin %q: %w", p.ID, err)
		}
		if seen[p.ID] {
			return MarketCatalog{}, fmt.Errorf("market catalog: duplicate plugin %q", p.ID)
		}
		seen[p.ID] = true
	}
	return catalog, nil
}

func validateMarketPlugin(p MarketPlugin) error {
	if !idPattern.MatchString(p.ID) || strings.TrimSpace(p.Name) == "" || strings.TrimSpace(p.Version) == "" {
		return errors.New("invalid id, name or version")
	}
	if p.Protocol != "mcp/stdio" || p.Entry.Binary == "" || filepath.Base(p.Entry.Binary) != p.Entry.Binary {
		return errors.New("only fixed MCP stdio entrypoints are supported")
	}
	if p.Source.Transport != "stdio" {
		return errors.New("market source must use stdio transport")
	}
	if p.Daemon != nil && (p.Daemon.Binary == "" || filepath.Base(p.Daemon.Binary) != p.Daemon.Binary) {
		return errors.New("invalid managed daemon entrypoint")
	}
	return nil
}

// VerifyMarketCatalog validates a detached Ed25519 signature. The signature is
// accepted as either raw 64-byte data or base64 text so release workflows can
// publish it as a small text asset.
func VerifyMarketCatalog(raw, signature []byte, publicKey ed25519.PublicKey) error {
	if len(publicKey) != ed25519.PublicKeySize {
		return errors.New("invalid market public key")
	}
	signature = bytes.TrimSpace(signature)
	if decoded, err := base64.StdEncoding.DecodeString(string(signature)); err == nil {
		signature = decoded
	}
	if len(signature) != ed25519.SignatureSize || !ed25519.Verify(publicKey, raw, signature) {
		return errors.New("market catalog signature verification failed")
	}
	if _, err := parseMarketCatalog(raw); err != nil {
		return err
	}
	return nil
}

// Refresh downloads and verifies a catalog before making it visible. The
// caller supplies the embedded public key so key rotation remains a host
// release decision, never a market decision.
func (s *MarketService) Refresh(ctx context.Context, catalogURL, signatureURL string, publicKey ed25519.PublicKey) error {
	if s == nil || s.manager == nil || s.manager.closed.Load() {
		return errors.New("market unavailable")
	}
	if strings.TrimSpace(catalogURL) == "" || strings.TrimSpace(signatureURL) == "" {
		return errors.New("market catalog URLs are required")
	}
	read := func(rawURL string, limit int64) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, err
		}
		resp, err := s.client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("market server returned HTTP %d", resp.StatusCode)
		}
		return io.ReadAll(io.LimitReader(resp.Body, limit+1))
	}
	raw, err := read(catalogURL, 4<<20)
	if err != nil {
		return err
	}
	sig, err := read(signatureURL, 4096)
	if err != nil {
		return err
	}
	if int64(len(raw)) > 4<<20 {
		return errors.New("market catalog exceeds size limit")
	}
	if err := VerifyMarketCatalog(raw, sig, publicKey); err != nil {
		return err
	}
	catalog, err := parseMarketCatalog(raw)
	if err != nil {
		return err
	}
	s.catalog = catalog
	return nil
}

func (s *MarketService) RefreshDefault(ctx context.Context) error {
	return s.Refresh(ctx, MarketCatalogURL, MarketCatalogSignatureURL, DefaultMarketPublicKey())
}

func (s *MarketService) List() []MarketPlugin {
	if s == nil {
		return nil
	}
	return append([]MarketPlugin(nil), s.catalog.Plugins...)
}

func (s *MarketService) plugin(id string) (MarketPlugin, error) {
	for _, p := range s.catalog.Plugins {
		if p.ID == id {
			return p, nil
		}
	}
	return MarketPlugin{}, fmt.Errorf("market plugin %q not found", id)
}

// InstallAndEnable performs the generic one-click market transaction. Lark's
// typed configuration is deliberately handled by the existing Lark UI adapter;
// it still uses the same package registry and source approval primitives.
func (s *MarketService) InstallAndEnable(ctx context.Context, id string, opts MarketInstallOptions, progress func(MarketProgress)) error {
	p, err := s.plugin(id)
	if err != nil {
		return err
	}
	if p.UIProfile == "lark" {
		return errors.New("Lark requires its configuration wizard before install and enable")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	registerMarketPackage(p)
	archive, err := s.artifact(ctx, p, opts, progress)
	if err != nil {
		return err
	}
	source, cleanup, err := extractMarketBinary(archive, executableName(p.Entry.Binary))
	if err != nil {
		return err
	}
	defer cleanup()
	binary, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	binaryDigest := sha256.Sum256(binary)
	artifactDigest := sha256.Sum256(archive)
	pkg, err := InstallManagedPackage(PackageInstallOptions{
		ID: p.ID, Version: p.Version, Source: source, SHA256: hex.EncodeToString(binaryDigest[:]),
		ArtifactSHA256: hex.EncodeToString(artifactDigest[:]), Publisher: p.Publisher,
	})
	if err != nil {
		return err
	}
	stopDaemon, err := startMarketDaemon(ctx, s.manager, p, pkg)
	if err != nil {
		return err
	}
	keepDaemon := false
	defer func() {
		if !keepDaemon && stopDaemon != nil {
			stopDaemon()
		}
	}()
	cfg := marketSourceConfig(p, pkg)
	ref := SourceRef{Kind: "mcp", ID: p.ID}
	if err := s.manager.ReplaceSourceConfig(ref, cfg); err != nil {
		return err
	}
	reviewed, err := s.manager.PrepareMCPEdit(p.ID)
	if err != nil {
		return err
	}
	if err := s.manager.EnableReviewedMCP(reviewed, true); err != nil {
		return err
	}
	keepDaemon = true
	return nil
}

func (s *MarketService) UpdateAndEnable(ctx context.Context, id string, progress func(MarketProgress)) error {
	return s.InstallAndEnable(ctx, id, MarketInstallOptions{}, progress)
}

func (s *MarketService) Uninstall(ctx context.Context, id string, _ MarketUninstallOptions, _ func(MarketProgress)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p, err := s.plugin(id)
	if err != nil {
		return err
	}
	registerMarketPackage(p)
	ref := SourceRef{Kind: "mcp", ID: id}
	stopMarketDaemon(id)
	if s.manager.HasSource(ref) {
		reviewed, err := s.manager.PrepareMCPEdit(id)
		if err != nil {
			return err
		}
		if err := s.manager.RemoveMCP(reviewed); err != nil {
			return err
		}
	}
	if err := RemoveAllManagedPackages(id); err != nil {
		return err
	}
	return removeManagedSourceState(ref)
}

func (s *MarketService) artifact(ctx context.Context, p MarketPlugin, opts MarketInstallOptions, progress func(MarketProgress)) ([]byte, error) {
	if opts.Artifact != "" {
		return os.ReadFile(opts.Artifact)
	}
	var selected *MarketArtifact
	for i := range p.Artifacts {
		if p.Artifacts[i].OS == runtime.GOOS && p.Artifacts[i].Arch == runtime.GOARCH {
			selected = &p.Artifacts[i]
			break
		}
	}
	if selected == nil {
		// The initial catalog can omit per-platform hashes while the extras
		// release pipeline is being bootstrapped. The signed production catalog
		// should always provide explicit artifacts; this fallback only supplies
		// the deterministic release URL for compatibility installs.
		selected = &MarketArtifact{
			OS: runtime.GOOS, Arch: runtime.GOARCH,
			URL: fmt.Sprintf("https://github.com/getan/golder-extras/releases/download/%s-v%s/%s_%s_%s_%s.tar.gz", p.ID, p.Version, p.Entry.Binary, p.Version, runtime.GOOS, runtime.GOARCH),
		}
	}
	if selected.URL == "" {
		return nil, fmt.Errorf("market plugin %q has no artifact URL for %s/%s", p.ID, runtime.GOOS, runtime.GOARCH)
	}
	if progress != nil {
		progress(MarketProgress{Stage: "downloading", Total: selected.Size})
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, selected.URL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("plugin artifact returned HTTP %d", resp.StatusCode)
	}
	limit := selected.Size
	if limit <= 0 || limit > 128<<20 {
		limit = 128 << 20
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("plugin artifact exceeds size limit")
	}
	digest := sha256.Sum256(data)
	if selected.SHA256 != "" && !strings.EqualFold(selected.SHA256, hex.EncodeToString(digest[:])) {
		return nil, errors.New("plugin artifact checksum mismatch")
	}
	if progress != nil {
		progress(MarketProgress{Stage: "verified", Downloaded: int64(len(data)), Total: int64(len(data))})
	}
	return data, nil
}

func marketSourceConfig(p MarketPlugin, pkg ManagedPackage) SourceConfig {
	c := SourceConfig{
		Enabled: false, Transport: "stdio", Command: pkg.Executable,
		Args: append([]string(nil), p.Entry.Args...), Network: p.Source.Network,
		StateDir: p.Source.StateDir, CallScopedState: p.Source.CallScopedState,
		StartupTimeout: p.Source.StartupTimeout, CallTimeout: p.Source.CallTimeout,
		AllowedTools:    append([]string(nil), p.Source.AllowedTools...),
		DisallowedTools: append([]string(nil), p.Source.DisallowedTools...),
		ConfirmTools:    append([]string(nil), p.Source.ConfirmTools...),
		AggregateTools:  append([]string(nil), p.Source.AggregateTools...),
		Setup:           append([]string(nil), p.Source.Setup...),
		SetupOrigins:    append([]string(nil), p.Source.SetupOrigins...),
		Executables:     append([]string(nil), p.Source.Executables...),
	}
	if len(p.Source.SetupVariants) > 0 {
		c.SetupVariants = make(map[string][]string, len(p.Source.SetupVariants))
		for name, argv := range p.Source.SetupVariants {
			c.SetupVariants[name] = append([]string(nil), argv...)
		}
	}
	return c
}

func startMarketDaemon(ctx context.Context, manager *Manager, p MarketPlugin, pkg ManagedPackage) (func(), error) {
	if p.Daemon == nil {
		return nil, nil
	}
	marketDaemons.Lock()
	if existing, ok := marketDaemons.items[p.ID]; ok {
		marketDaemons.Unlock()
		return existing.stop, nil
	}
	marketDaemons.Unlock()

	ref := SourceRef{Kind: "mcp", ID: p.ID}
	cfg := SourceConfig{
		Command: pkg.Executable, Args: append([]string(nil), p.Daemon.Args...),
		Network: true, StateDir: true, stateHome: sourceHome(ref),
		StartupTimeout: p.Source.StartupTimeout, CallTimeout: p.Source.CallTimeout,
	}
	// A managed daemon and its MCP adapter intentionally share the source HOME.
	// The daemon does not hold the source lock; the adapter still uses the lock
	// for setup/reset and call-scoped operations.
	lease := &stateOperationLease{path: filepath.Join(filepath.Dir(cfg.stateHome), ".lock"), unlock: func() {}}
	daemonCtx, cancel := context.WithCancel(ctx)
	daemonCtx = context.WithValue(daemonCtx, stateLeaseKey{}, lease)
	logs := &logBuffer{limit: outputLimit}
	cmd, cleanup, err := prepareCommand(daemonCtx, cfg, manager.opts.Cwd, append([]string{pkg.Executable}, p.Daemon.Args...), logs)
	if err != nil {
		cancel()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		cleanup()
		cancel()
		return nil, err
	}
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			cleanup()
		})
	}
	marketDaemons.Lock()
	if existing, ok := marketDaemons.items[p.ID]; ok {
		marketDaemons.Unlock()
		stop()
		return existing.stop, nil
	}
	marketDaemons.items[p.ID] = marketDaemonHandle{stop: stop}
	marketDaemons.Unlock()
	go func() {
		_ = cmd.Wait()
		stop()
		marketDaemons.Lock()
		delete(marketDaemons.items, p.ID)
		marketDaemons.Unlock()
	}()
	return stop, nil
}

func stopMarketDaemon(id string) {
	marketDaemons.Lock()
	handle, ok := marketDaemons.items[id]
	delete(marketDaemons.items, id)
	marketDaemons.Unlock()
	if ok {
		handle.stop()
	}
}

func extractMarketBinary(archive []byte, binary string) (string, func(), error) {
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return "", nil, errors.New("invalid plugin archive")
	}
	defer gz.Close()
	reader := tar.NewReader(io.LimitReader(gz, 128<<20+1))
	var data []byte
	for {
		hdr, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", nil, errors.New("invalid plugin archive")
		}
		cleaned := filepath.Clean(strings.TrimPrefix(hdr.Name, "./"))
		if filepath.IsAbs(cleaned) || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
			return "", nil, errors.New("plugin archive contains an unsafe entry")
		}
		if hdr.Typeflag == tar.TypeDir {
			continue
		}
		if hdr.Typeflag != tar.TypeReg {
			return "", nil, errors.New("plugin archive contains an unsafe entry")
		}
		if filepath.Base(cleaned) != binary {
			continue
		}
		if data != nil || hdr.Size <= 0 || hdr.Size > 96<<20 {
			return "", nil, errors.New("plugin archive contains an invalid binary")
		}
		data, err = io.ReadAll(io.LimitReader(reader, 96<<20+1))
		if err != nil || int64(len(data)) != hdr.Size || len(data) > 96<<20 {
			return "", nil, errors.New("plugin binary exceeds size limit")
		}
	}
	if len(data) == 0 {
		return "", nil, fmt.Errorf("plugin archive does not contain %s", binary)
	}
	tmp, err := os.MkdirTemp("", "golder-market-install-")
	if err != nil {
		return "", nil, err
	}
	path := filepath.Join(tmp, binary)
	if err := os.WriteFile(path, data, 0o700); err != nil {
		_ = os.RemoveAll(tmp)
		return "", nil, err
	}
	return path, func() { _ = os.RemoveAll(tmp) }, nil
}
