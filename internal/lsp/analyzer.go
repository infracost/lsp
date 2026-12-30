package lsp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	analytics "github.com/infracost/analytics-go"
	repoconfig "github.com/infracost/config"
	"github.com/owenrumney/go-lsp/lsp"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/infracost/lsp/internal/scanner"
)

const scanDebounce = 300 * time.Millisecond

// interactiveScanTimeout bounds a save-triggered scan on a warm cache. Short
// because the project's scanning flag suppresses rescans for the whole window.
const interactiveScanTimeout = 2 * time.Minute

// scheduleAnalyze debounces scan requests per project. Rapid saves within
// the debounce window are coalesced into a single scan. A new scan cancels
// any in-flight scan for the same project.
func (s *Server) scheduleAnalyze(uri string) {
	filePath := uriToPath(uri)

	cfg := s.getConfig()
	if cfg == nil {
		slog.Info("scheduleAnalyze: config not loaded, running full scan", "uri", uri)
		go s.analyzeFullScan(uri)
		return
	}

	project := findProjectForFile(cfg, s.workspaceRoot, filePath)
	if project == nil {
		slog.Debug("scheduleAnalyze: file not in any known project, skipping", "uri", uri)
		return
	}

	projectName := project.Name

	// Don't queue a scan if the project is already being scanned (e.g., during
	// initial loadConfigAndScan). Concurrent scans of the same project cause
	// provider plugin conflicts and timeouts. Mark it dirty instead so a
	// follow-up scan runs once the current one finishes.
	if s.markProjectDirtyIfScanning(projectName, uri) {
		slog.Debug("scheduleAnalyze: project already scanning, marking dirty", "project", projectName, "uri", uri)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if t, ok := s.scanTimers[projectName]; ok {
		t.Stop()
	}

	s.scanTimers[projectName] = time.AfterFunc(scanDebounce, func() {
		s.mu.Lock()
		delete(s.scanTimers, projectName)
		if cancel, ok := s.scanCancels[projectName]; ok {
			cancel()
			delete(s.scanCancels, projectName)
		}
		ctx, cancel := context.WithCancel(context.Background()) //nolint:gosec // G118: intentionally outlives request; cancel stored in scanCancels
		s.scanCancels[projectName] = cancel
		s.mu.Unlock()

		s.analyze(ctx, uri)

		s.mu.Lock()
		delete(s.scanCancels, projectName)
		s.mu.Unlock()
	})
}

func (s *Server) analyze(ctx context.Context, uri string) {
	scanVersion := s.currentScanVersion()
	filePath := uriToPath(uri)

	cfg := s.getConfig()
	if cfg == nil {
		slog.Info("analyze: config not loaded, running full scan", "uri", uri)
		s.analyzeFullScan(uri)
		return
	}

	project := findProjectForFile(cfg, s.workspaceRoot, filePath)
	if project == nil {
		slog.Debug("analyze: file not in any known project, skipping", "uri", uri)
		return
	}

	slog.Info("analyze: scanning project", "project", project.Name)

	s.setScanningProject(project.Name, true)
	defer func() {
		s.setScanningProject(project.Name, false)
		if dirtyURI, ok := s.popDirtyProject(project.Name); ok {
			slog.Debug("analyze: project was dirtied during scan, re-scanning", "project", project.Name)
			s.scheduleAnalyze(dirtyURI)
		}
	}()
	s.refreshCodeLenses()
	s.refreshInlayHints()

	// Only a cold cache has downloads worth the full budget.
	cacheCold := scanner.ModuleCacheIsCold()
	budget := interactiveScanTimeout
	if cacheCold {
		budget = s.scanner.ScanTimeoutOrDefault()
	}

	// Child, so the parent still distinguishes "superseded" from "out of time".
	scanCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	progress := newProgressReporter(s.client)
	progress.Begin(ctx, scanTitle(project.Name, cacheCold))
	// Every exit path must report completion or the webview stays "scanning"
	// (FIX-619). Superseded scans stay quiet: their replacement reports instead.
	defer func() {
		if !s.scanSuperseded(ctx, scanVersion) {
			s.sendScanComplete()
		}
	}()

	start := time.Now()
	result, err := s.scanner.ScanProject(scanCtx, s.workspaceRoot, cfg, project)
	elapsed := time.Since(start)

	if err != nil {
		// Superseded is not failure; the replacement reports for itself.
		if s.scanSuperseded(ctx, scanVersion) {
			slog.Info("analyze: scan cancelled or superseded", "project", project.Name, "elapsed", elapsed)
			endProgress(ctx, progress, "Scan cancelled")
			s.refreshCodeLenses()
			s.refreshInlayHints()
			return
		}

		nctx, ncancel := notifyContext(ctx)
		defer ncancel()

		slog.Error("analyze: scan failed", "project", project.Name, "error", err, "elapsed", elapsed)
		s.setProjectError(project.Name, err)
		message := scanFailureMessage(project.Name, err)
		s.showMessage(nctx, lsp.MessageTypeWarning, message)
		// Same wording as the toast, so the raw rpc error leaks nowhere.
		endProgress(ctx, progress, message)
		s.refreshCodeLenses()
		s.refreshInlayHints()
		return
	}
	s.clearProjectError(project.Name)

	if scanCtx.Err() != nil {
		slog.Info("analyze: scan cancelled after completion", "project", project.Name)
		endProgress(ctx, progress, "Scan cancelled")
		return
	}
	if !s.isCurrentScanVersion(scanVersion) {
		slog.Info("analyze: stale scan, discarding", "project", project.Name)
		endProgress(ctx, progress, "Scan superseded")
		return
	}

	slog.Info("analyze: scan complete",
		"project", project.Name,
		"resources", len(result.Resources),
		"violations", len(result.Violations),
		"errors", len(result.Errors),
		"elapsed", elapsed,
	)

	s.trackRun(scanCtx, result, elapsed)

	for _, e := range result.Errors {
		slog.Warn("analyze: scan error", "error", e)
	}

	for _, r := range result.Resources {
		slog.Debug("analyze: resource",
			"name", r.Name,
			"file", r.Filename,
			"line", r.StartLine,
			"cost", scanner.FormatCost(r.MonthlyCost),
		)
	}

	s.trackDiff(scanCtx, project.Name, result)
	s.setProjectResult(project.Name, result)
	s.refreshCodeLenses()
	s.refreshInlayHints()
	s.publishDiagnostics()

	// Not scanCtx: finishing just inside the deadline would drop this and
	// strand the spinner.
	endProgress(ctx, progress, fmt.Sprintf("%d resources, %d violations", len(result.Resources), len(result.Violations)))
}

// endProgress is the only way to end progress. It uses a notification context so
// a scan that timed out or was cancelled can still retract its spinner.
func endProgress(ctx context.Context, progress *progressReporter, message string) {
	nctx, cancel := notifyContext(ctx)
	defer cancel()
	progress.End(nctx, message)
}

// workspaceScanBudget is the whole-workspace ceiling: every project gets its
// full budget plus slack, so earlier overhead cannot truncate a later project.
// Saturates rather than overflowing into an already-expired context.
func (s *Server) workspaceScanBudget(projects int) time.Duration {
	if projects < 1 {
		projects = 1
	}
	per := s.scanner.ScanTimeoutOrDefault() + workspaceScanSlack
	if projects > int(math.MaxInt64/per) {
		return math.MaxInt64
	}
	return time.Duration(projects) * per
}

// errWorkspaceBudgetExhausted marks projects the loop never reached. Wraps
// DeadlineExceeded so isDeadlineExceeded classifies it as the timeout it is.
var errWorkspaceBudgetExhausted = fmt.Errorf(
	"workspace scan budget exhausted before this project was scanned: %w", context.DeadlineExceeded)

// recordAbandonedProjects marks projects a scan gave up on, so they do not
// render as "0 resources" (FIX-619).
func (s *Server) recordAbandonedProjects(projects []*repoconfig.Project) []ProjectScanError {
	out := make([]ProjectScanError, 0, len(projects))
	for _, project := range projects {
		out = append(out, s.setProjectError(project.Name, errWorkspaceBudgetExhausted))
	}
	return out
}

// scanProjectWithBudget scans one project under its own deadline, so one slow
// project cannot consume the budget of the projects after it.
func (s *Server) scanProjectWithBudget(ctx context.Context, dir string, cfg *repoconfig.Config, project *repoconfig.Project) (*scanner.ScanResult, error) {
	scanCtx, cancel := context.WithTimeout(ctx, s.scanner.ScanTimeoutOrDefault())
	defer cancel()
	return s.scanner.ScanProject(scanCtx, dir, cfg, project)
}

// scanTitle warns that a cold cache pays for downloads. cacheCold is passed in,
// not sampled: project one warms the shared directory for the rest.
func scanTitle(projectName string, cacheCold bool) string {
	if cacheCold {
		return fmt.Sprintf("Scanning %s (warming module cache)...", projectName)
	}
	return fmt.Sprintf("Scanning %s...", projectName)
}

// isDeadlineExceeded reports whether err is a timeout, either ours or the
// parser plugin's gRPC deadline.
func isDeadlineExceeded(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || status.Code(err) == codes.DeadlineExceeded
}

func scanFailureMessage(projectName string, err error) string {
	if isDeadlineExceeded(err) {
		return fmt.Sprintf("Infracost: scanning %s timed out. Remote modules may still have been downloading — try again once the module cache is warm.", projectName)
	}
	return fmt.Sprintf("Infracost: failed to scan %s: %s", projectName, err)
}

func scanFailureSummary(failed []ProjectScanError, total int) string {
	names := make([]string, 0, len(failed))
	timedOut := false
	for _, f := range failed {
		names = append(names, f.Project)
		if f.TimedOut {
			timedOut = true
		}
	}

	msg := fmt.Sprintf("Infracost: failed to scan %d of %d project(s): %s.",
		len(failed), total, strings.Join(names, ", "))
	if timedOut {
		msg += " Scanning timed out — remote modules may still have been downloading, so try again once the module cache is warm."
	}
	return msg + " See the Infracost output for details."
}

// analyzeFullScan is the fallback when config hasn't been loaded yet.
// It loads config, caches it, and scans all projects.
func (s *Server) analyzeFullScan(uri string) {
	dir := s.workspaceRoot
	if dir == "" {
		path := uriToPath(uri)
		if info, err := os.Stat(path); err == nil && info.IsDir() {
			dir = path
		} else {
			dir = filepath.Dir(path)
		}
	}

	// Cancel-only parent: it carries notifications that must outlive the budget.
	ctx, cancel, scanVersion, ok := s.tryBeginWorkspaceScan()
	if !ok {
		slog.Info("analyzeFullScan: a workspace scan is already running, skipping fallback", "uri", uri)
		return
	}
	defer s.endWorkspaceScan(scanVersion, cancel)

	progress := newProgressReporter(s.client)
	progress.Begin(ctx, "Scanning workspace")
	// LIFO: the spinner ends, then the client refreshes.
	defer func() {
		if !s.scanSuperseded(ctx, scanVersion) {
			s.sendScanComplete()
		}
	}()
	defer endProgress(ctx, progress, "Scan complete")

	cfg, err := scanner.LoadConfig(dir, "", s.scanner.PluginDir())
	if err != nil {
		slog.Error("analyzeFullScan: failed to load config", "error", err)
		endProgress(ctx, progress, "Failed to load config")
		return
	}
	if !s.isCurrentScanVersion(scanVersion) {
		slog.Info("analyzeFullScan: stale scan after config load, discarding")
		return
	}
	s.setConfig(cfg)

	scanCtx, scanCancel := context.WithTimeout(ctx, s.workspaceScanBudget(len(cfg.Projects)))
	defer scanCancel()

	// Sampled once; project one warms the cache for the rest.
	cacheCold := scanner.ModuleCacheIsCold()

	totalResources := 0
	totalViolations := 0
	var failed []ProjectScanError

	for i, project := range cfg.Projects {
		if !s.isCurrentScanVersion(scanVersion) {
			slog.Info("analyzeFullScan: stale scan before project, discarding")
			return
		}
		if ctxErr := scanCtx.Err(); ctxErr != nil {
			// Only a deadline means the rest were abandoned. Cancellation means
			// a replacement is running and reports for itself.
			if !errors.Is(ctxErr, context.DeadlineExceeded) {
				slog.Info("analyzeFullScan: scan cancelled, discarding",
					"scanned", i, "total", len(cfg.Projects))
				return
			}
			slog.Error("analyzeFullScan: workspace scan budget exhausted, abandoning remaining projects",
				"scanned", i, "total", len(cfg.Projects))
			failed = append(failed, s.recordAbandonedProjects(cfg.Projects[i:])...)
			break
		}
		pct := (i * 100) / len(cfg.Projects)
		progress.Report(ctx, scanTitle(project.Name, cacheCold), pct)

		s.setScanningProject(project.Name, true)

		start := time.Now()
		result, err := s.scanProjectWithBudget(scanCtx, dir, cfg, project)
		elapsed := time.Since(start)

		s.setScanningProject(project.Name, false)

		if err != nil {
			// Before recording: a scan killed mid-project fails with a transport
			// error, and storing that leaves a bogus failure in the status.
			if !s.isCurrentScanVersion(scanVersion) {
				slog.Info("analyzeFullScan: stale project scan failed, discarding", "name", project.Name, "error", err)
				return
			}
			slog.Error("analyzeFullScan: project scan failed", "name", project.Name, "error", err, "elapsed", elapsed)
			failed = append(failed, s.setProjectError(project.Name, err))
			continue
		}
		s.clearProjectError(project.Name)
		if !s.isCurrentScanVersion(scanVersion) {
			slog.Info("analyzeFullScan: stale project scan, discarding", "name", project.Name)
			return
		}

		slog.Info("analyzeFullScan: project scanned",
			"name", project.Name,
			"resources", len(result.Resources),
			"violations", len(result.Violations),
			"elapsed", elapsed,
		)

		totalResources += len(result.Resources)
		totalViolations += len(result.Violations)

		s.trackDiff(scanCtx, project.Name, result)
		s.setProjectResult(project.Name, result)
		s.refreshCodeLenses()
		s.refreshInlayHints()
		s.publishDiagnostics()
	}

	// A silent "0 resources" is ambiguous — it can mean "nothing to cost" or
	// "we failed to scan". Surface failures so the user can tell them apart.
	if len(failed) > 0 {
		nctx, ncancel := notifyContext(ctx)
		defer ncancel()
		s.showMessage(nctx, lsp.MessageTypeWarning, scanFailureSummary(failed, len(cfg.Projects)))
	}

	endProgress(ctx, progress, fmt.Sprintf("Scan complete — %d resources, %d violations", totalResources, totalViolations))
}

func (s *Server) trackRun(ctx context.Context, result *scanner.ScanResult, elapsed time.Duration) {
	if s.tracker == nil {
		return
	}

	var totalResources, totalSupported, totalNoPrice, totalUnsupported int
	supportedTypeCounts := make(map[string]int)
	unsupportedTypeCounts := make(map[string]int)

	for _, r := range result.Resources {
		totalResources++
		switch {
		case !r.IsSupported:
			totalUnsupported++
			unsupportedTypeCounts[r.Type]++
		case r.IsFree:
			totalNoPrice++
		default:
			totalSupported++
			supportedTypeCounts[r.Type]++
		}
	}

	command := "lsp"
	runSeconds := elapsed.Seconds()
	supportedCounts := countsAsAny(supportedTypeCounts)
	unsupportedCounts := countsAsAny(unsupportedTypeCounts)

	go func() {
		_ = analytics.TrackInfracostRun(context.WithoutCancel(ctx), s.tracker, analytics.InfracostRunProperties{
			Command:                   &command,
			RunSeconds:                &runSeconds,
			TotalResources:            &totalResources,
			TotalSupportedResources:   &totalSupported,
			TotalNoPriceResources:     &totalNoPrice,
			TotalUnsupportedResources: &totalUnsupported,
			SupportedResourceCounts:   &supportedCounts,
			UnsupportedResourceCounts: &unsupportedCounts,
		})
	}()
}

// trackDiff compares the new scan result against the previous result for the
// same project and fires a "cloud-issue-fixed" event for every violation that
// was present before but is no longer present.
func (s *Server) trackDiff(ctx context.Context, projectName string, result *scanner.ScanResult) {
	if s.tracker == nil {
		return
	}

	prev := s.getProjectResult(projectName)
	if prev == nil {
		return
	}

	slog.Debug("trackDiff: comparing results",
		"project", projectName,
		"prevFinops", len(prev.Violations),
		"newFinops", len(result.Violations),
		"prevTags", len(prev.TagViolations),
		"newTags", len(result.TagViolations),
	)

	detachedCtx := context.WithoutCancel(ctx)

	var orgID, repoID string
	if s.scanner != nil {
		orgID, repoID = s.scanner.RunParamsIDs()
	}
	source := analytics.CloudIssueFixedSource_Lsp

	// Finops violations: keyed by (policySlug, address).
	currentFinops := make(map[[2]string]struct{}, len(result.Violations))
	for _, v := range result.Violations {
		currentFinops[[2]string{v.PolicySlug, v.Address}] = struct{}{}
	}
	for _, v := range prev.Violations {
		if _, ok := currentFinops[[2]string{v.PolicySlug, v.Address}]; ok {
			continue
		}
		slog.Debug("trackDiff: finops issue fixed",
			"policySlug", v.PolicySlug,
			"address", v.Address,
		)
		go func() {
			_ = analytics.TrackCloudIssueFixed(detachedCtx, s.tracker, analytics.CloudIssueFixedProperties{
				OrgId:           orgID,
				PolicyId:        v.PolicyID,
				PolicySlug:      &v.PolicySlug,
				Type:            analytics.CloudIssueFixedType_FinopsPolicy,
				RepoId:          repoID,
				ProjectName:     projectName,
				ResourceAddress: v.Address,
				Source:          &source,
			})
		}()
	}

	// Tag violations: keyed by (policyID, address).
	currentTags := make(map[[2]string]struct{}, len(result.TagViolations))
	for _, v := range result.TagViolations {
		currentTags[[2]string{v.PolicyID, v.Address}] = struct{}{}
	}
	for _, v := range prev.TagViolations {
		if _, ok := currentTags[[2]string{v.PolicyID, v.Address}]; ok {
			continue
		}
		slog.Debug("trackDiff: tag issue fixed",
			"policyID", v.PolicyID,
			"address", v.Address,
		)
		go func() {
			_ = analytics.TrackCloudIssueFixed(detachedCtx, s.tracker, analytics.CloudIssueFixedProperties{
				OrgId:           orgID,
				PolicyId:        v.PolicyID,
				Type:            analytics.CloudIssueFixedType_TagPolicy,
				RepoId:          repoID,
				ProjectName:     projectName,
				ResourceAddress: v.Address,
				Source:          &source,
			})
		}()
	}
}

func countsAsAny(counts map[string]int) map[string]any {
	converted := make(map[string]any, len(counts))
	for name, count := range counts {
		converted[name] = count
	}
	return converted
}

func safeLineToLSP(line int64) int {
	if line <= 0 {
		return 0
	}
	return int(line - 1)
}
