package main

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"

	analytics "github.com/infracost/analytics-go"
	"github.com/owenrumney/go-lsp/server"

	"github.com/infracost/lsp/internal/api"
	"github.com/infracost/lsp/internal/config"
	"github.com/infracost/lsp/internal/events"
	"github.com/infracost/lsp/internal/lsp"
	"github.com/infracost/lsp/internal/scanner"
	"github.com/infracost/lsp/internal/update"
	"github.com/infracost/lsp/version"
)

func main() {
	if slices.Contains(os.Args[1:], "--version") || slices.Contains(os.Args[1:], "-version") {
		fmt.Println(version.Version)
		os.Exit(0)
	}

	// Interactive commands that exit immediately — these must not
	// interfere with the stdio-based LSP protocol used by IDEs.
	wantDebug := slices.Contains(os.Args[1:], "--debug")
	wantUpdate := slices.Contains(os.Args[1:], "--update")

	if wantDebug || wantUpdate {
		if wantDebug {
			runDebug()
		}
		if wantUpdate {
			if !wantDebug {
				fmt.Printf("Current version: %s\n", version.Version)
			}
			fmt.Printf("Updating...\n")
			result, err := update.Update(context.Background())
			if err != nil {
				fmt.Fprintf(os.Stderr, "Update failed: %v\n", err)
				os.Exit(1)
			}
			if !result.UpdateAvailable {
				fmt.Printf("Already up to date (v%s).\n", result.CurrentVersion)
			} else {
				fmt.Printf("Updated %s → v%s.\n", result.CurrentVersion, result.LatestVersion)
			}
		}
		os.Exit(0)
	}

	cfg := config.Load(context.Background())

	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: cfg.SlogLevel,
	})))

	update.CleanupStale()

	tokenSource := api.NewTokenSource(cfg.TokenSource)
	httpClient, apiTransport := api.NewHTTPClient(tokenSource)
	tracker := events.NewTracker(events.NewClient(httpClient, cfg.PricingEndpoint))

	defer func() {
		if r := recover(); r != nil {
			panicValue := fmt.Sprint(r)
			stack := string(debug.Stack())
			_ = analytics.TrackInfracostError(context.Background(), tracker, analytics.InfracostErrorProperties{
				Error:      &panicValue,
				Stacktrace: &stack,
			})
			_, _ = fmt.Fprintf(os.Stderr, "panic: %v\n\n%s\n", r, debug.Stack())
			os.Exit(1)
		}
	}()

	slog.Info("starting infracost-ls",
		"currency", cfg.Currency,
		"pricing_endpoint", cfg.PricingEndpoint,
		"has_token_source", cfg.TokenSource != nil,
		"dashboard_endpoint", cfg.DashboardEndpoint,
		"slog_level", cfg.SlogLevel.String(),
	)

	s := &scanner.Scanner{
		Plugins:           cfg.Plugins,
		Currency:          cfg.Currency,
		PricingEndpoint:   cfg.PricingEndpoint,
		CostdevEndpoint:   cfg.CostdevEndpoint,
		DashboardEndpoint: cfg.DashboardEndpoint,
		TokenSource:       tokenSource,
		HTTPClient:        httpClient,
		ScanTimeout:       cfg.ScanTimeout,
		OnOrgID: func(id string) {
			apiTransport.SetOrgID(id)
			events.RegisterMetadata("orgId", id)
		},
	}
	s.Init()

	lspServer := lsp.NewServer(s, tracker, tokenSource)
	s.OnLog = lspServer.SendLog

	// Always capture in-memory LSP traffic and logs so infracost/exportTrace
	// can produce a support bundle on demand. Capture has no port to bind, so
	// it's safe in production. The HTTP debug UI stays opt-in via env var.
	opts := []server.Option{
		server.WithDebugCapture(),
		server.WithLogger(slog.Default()),
	}
	slog.Info("debug UI config", "INFRACOST_DEBUG_UI", cfg.DebugUI) //nolint:gosec
	if cfg.DebugUI != "" {
		opts = append(opts, server.WithDebugUI(cfg.DebugUI))
	}
	srv := server.NewServer(lspServer, opts...)
	lspServer.SetServer(srv)

	srv.HandleMethod("infracost/resourceDetails", lspServer.HandleResourceDetails)
	srv.HandleMethod("infracost/fileSummary", lspServer.HandleFileSummary)
	srv.HandleMethod("infracost/status", lspServer.HandleStatus)
	srv.HandleMethod("infracost/login", lspServer.HandleLogin)
	srv.HandleMethod("infracost/logout", lspServer.HandleLogout)
	srv.HandleMethod("infracost/update", lspServer.HandleUpdate)
	srv.HandleMethod("infracost/orgs", lspServer.HandleOrgs)
	srv.HandleMethod("infracost/selectOrg", lspServer.HandleSelectOrg)
	srv.HandleMethod("infracost/workspaceSummary", lspServer.HandleWorkspaceSummary)
	srv.HandleMethod("infracost/exportTrace", lspServer.HandleExportTrace)

	slog.Info("listening on stdio")
	if err := srv.Run(context.Background(), server.RunStdio()); err != nil {
		log.Printf("server error: %v", err)
		return
	}
	slog.Info("server stopped")
}

func runDebug() {
	fmt.Printf("infracost-ls %s\n", version.Version)
	fmt.Printf("  go:       %s %s/%s\n", runtime.Version(), runtime.GOOS, runtime.GOARCH)

	execPath, err := os.Executable()
	if err == nil {
		execPath, _ = filepath.EvalSymlinks(execPath)
		fmt.Printf("  bin:      %s\n", execPath)
	}

	cfg := config.Load(context.Background())
	fmt.Printf("  auth:     %v\n", cfg.TokenSource != nil)

	fmt.Printf("\nEndpoints:\n")
	fmt.Printf("  pricing:   %s\n", cfg.PricingEndpoint)
	fmt.Printf("  dashboard: %s\n", cfg.DashboardEndpoint)
	fmt.Printf("  plugins:   %s\n", cfg.Plugins.BaseURL)
	fmt.Printf("  releases:  https://api.github.com/repos/infracost/lsp/releases/latest\n")

	fmt.Printf("\nChecking for updates...\n")
	result, err := update.Check(context.Background())
	switch {
	case err != nil:
		fmt.Printf("  update check failed: %v\n", err)
	case result.UpdateAvailable:
		fmt.Printf("  update available: v%s → v%s\n", result.CurrentVersion, result.LatestVersion)
	default:
		fmt.Printf("  up to date (v%s)\n", result.CurrentVersion)
	}
}
