package cmd

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	cliapi "github.com/Usefused/cli/internal/api"
	"github.com/atotto/clipboard"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/spf13/cobra"
)

const (
	finderDefaultLimit           = 10
	finderMaxLimit               = 100
	finderMultiServiceCap        = 5
	finderMaxConcurrency         = 6
	finderPreviewSnippetMaxLines = 8
	finderInputPlaceholder       = `Type "stripe:" or fuzzy text, then press Enter to search...`
	finderIdlePromptMessage      = `Type "stripe:" or fuzzy text, then press Enter to search.`
	finderEmptyWorkspaceMessage  = "No services enabled in this workspace. Run 'fused-cli service add <slug>' first."
)

// operationFinderClient abstracts the existing api.Client discovery and operation-detail methods
// used by `fused-cli service operation find` without duplicating GraphQL queries.
type operationFinderClient interface {
	ListWorkspaceServices(names ...string) ([]cliapi.WorkspaceService, error)
	GetServiceInfo(serviceSlug string) (*cliapi.ServiceInfo, error)
	ServiceVersionSummaries(serviceSlug string) ([]cliapi.ServiceVersionSummary, error)
	SearchEndpointsPage(serviceID, version, q string, opts cliapi.PageOptions) ([]cliapi.Integration, error)
	GetServiceOperation(serviceID, version, operationName string, options cliapi.ServiceOperationDetailOptions) (*cliapi.ServiceOperationDetail, error)
}

// finderOptions holds validated flags and arguments for `fused-cli service operation find`.
type finderOptions struct {
	serviceSlug string
	version     string
	registry    bool
	query       string
	limit       int
	syncTypes   bool
}

// finderServiceTarget identifies one searchable service/version pair loaded once at finder startup.
type finderServiceTarget struct {
	ServiceID   string
	ServiceSlug string
	CallSlug    string
	ServiceName string
	Version     string
}

// callSlug returns the canonical flat-catalog target slug used in emitted `CallID` strings and snippets.
func (t finderServiceTarget) callSlug() string {
	// Prefer the disambiguated CallSlug when assigned, falling back to ServiceSlug defensively.
	if trimmed := strings.TrimSpace(t.CallSlug); trimmed != "" {
		return trimmed
	}
	return strings.TrimSpace(t.ServiceSlug)
}

// finderQuery represents the parsed live search input with optional `<service>:` prefix scoping.
type finderQuery struct {
	Raw           string
	HasService    bool
	ServiceFilter string
	OpQuery       string
}

// finderResultItem represents one matched operation row displayed in the interactive finder list.
type finderResultItem struct {
	Target      finderServiceTarget
	Integration cliapi.Integration
	CallID      string
	serverRank  int
}

// detailKey returns the deterministic in-memory cache key `serviceID@version:opName` for this operation.
func (item finderResultItem) detailKey() string {
	return item.Target.ServiceID + "@" + item.Target.Version + ":" + item.Integration.Name
}

// finderSelection captures the confirmed operation and any already-fetched schema detail on Enter.
type finderSelection struct {
	Item   finderResultItem
	Detail *cliapi.ServiceOperationDetail
}

// finderParamInfo summarizes one required or optional operation parameter for detail rendering and snippets.
type finderParamInfo struct {
	Name     string
	In       string
	Type     string
	Required bool
}

// finderFocusMode tracks whether keystrokes target the live search box or the highlighted results list.
type finderFocusMode int

const (
	finderFocusInput finderFocusMode = iota
	finderFocusList
)

// finderSearchResultMsg delivers asynchronous search results tagged with the originating sequence number.
type finderSearchResultMsg struct {
	seq     int
	query   string
	items   []finderResultItem
	warning string
	err     error
}

// finderDetailResultMsg delivers an on-demand GetServiceOperation payload for lazy caching and display.
type finderDetailResultMsg struct {
	key    string
	detail *cliapi.ServiceOperationDetail
	err    error
}

// finderSyncResultMsg reports completion of an in-TUI surgical type sync triggered by the `s` shortcut.
type finderSyncResultMsg struct {
	callID     string
	typesOut   string
	descriptor cliapi.CatalogOperationDescriptor
	err        error
}

var (
	// serviceOperationFindCmd is attached under `service operation` by configureServiceSurface.
	serviceOperationFindCmd = newServiceOperationFindCommand()

	// Injectable hooks allow unit tests to verify CLI guards, clipboard writes, and TUI execution deterministically.
	finderInteractiveCheck = defaultFinderInteractiveCheck
	finderClipboardWrite   = clipboard.WriteAll
	finderClientFactory    = defaultFinderClientFactory
	finderProgramRunner    = defaultFinderProgramRunner
)

// newServiceOperationFindCommand builds the canonical `fused-cli service operation find [service-slug]` command.
func newServiceOperationFindCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "find [service-slug]",
		Short: "Interactively search workspace operations; use --registry with a service slug for catalog reads",
		Long: `Launch an inline interactive operation finder across enabled workspace services
(or one specific service when <service-slug> is supplied).

Type "<service>:" (for example "stripe:") to browse a service's operations,
"<service>:<fuzzy>" (for example "stripe:refund") to filter one service, or bare fuzzy
text (for example "refund invoice") to search across all enabled workspace services,
then press Enter to search (at most 10 results by default).

Press ↓ or Tab to enter the results list, ↑/↓ (or Ctrl+P/Ctrl+N) to move, Enter to
select and print an await fused.call(...) snippet, c (or Ctrl+Y) to copy while staying
open, s (or Ctrl+S) to sync IDE types surgically into fused/generated/index.d.ts,
/ to search again, and Esc/Ctrl+C to quit.`,
		Args: cobra.MaximumNArgs(1),
		RunE: WithTelemetry("cli.service.operation.find", func(cmd *cobra.Command, args []string) error {
			defer resetLocalCommandFlags(cmd)
			return runServiceOperationFind(cmd, args)
		}),
	}
	command.Flags().String("version", "", "Optional exact service version (valid only when <service-slug> is supplied)")
	command.Flags().Bool("registry", false, "Search the Registry catalog instead of enabled workspace services (requires <service-slug>)")
	command.Flags().StringP("query", "q", "", "Optional initial search text to prefill the finder prompt")
	command.Flags().Int("limit", finderDefaultLimit, "Maximum results shown per search (1-100)")
	command.Flags().Bool("sync", false, "After selecting an operation with Enter, sync its TypeScript types into fused/generated/index.d.ts")
	return command
}

// defaultFinderClientFactory constructs the standard control-plane API client for live TUI sessions.
func defaultFinderClientFactory() (operationFinderClient, error) {
	return getAPIClient()
}

// defaultFinderInteractiveCheck verifies both --no-input/CI are off and stdin/stdout are interactive TTYs.
func defaultFinderInteractiveCheck(cmd *cobra.Command) bool {
	// Respect --no-input and CI=true unconditionally so automation never hangs on a TUI.
	if nonInteractive() {
		return false
	}
	inFile, inOK := cmd.InOrStdin().(*os.File)
	outFile, outOK := cmd.OutOrStdout().(*os.File)
	// Require both stdin and stdout to be live terminal devices before starting Bubble Tea.
	return inOK && outOK && isTerminal(inFile) && isTerminal(outFile)
}

// defaultFinderProgramRunner executes the Bubble Tea program inline against the command's input/output streams
// without alt-screen so terminal trackpad scrolling stays native instead of emitting synthetic arrow keys.
func defaultFinderProgramRunner(cmd *cobra.Command, model operationFinderModel) (operationFinderModel, error) {
	program := tea.NewProgram(
		model,
		tea.WithInput(cmd.InOrStdin()),
		tea.WithOutput(cmd.ErrOrStderr()),
	)
	finalModel, err := program.Run()
	// Propagate terminal initialization or runtime errors directly.
	if err != nil {
		return operationFinderModel{}, err
	}
	typed, ok := finalModel.(operationFinderModel)
	// Defensive type check ensures unexpected model types never silently succeed.
	if !ok {
		return operationFinderModel{}, errors.New("operation finder returned an unexpected TUI model state")
	}
	return typed, nil
}

// runServiceOperationFind validates flags and TTY capabilities, loads searchable service targets,
// runs the interactive Bubble Tea finder, and emits the confirmed snippet (plus optional surgical sync).
func runServiceOperationFind(cmd *cobra.Command, args []string) error {
	opts, err := parseFinderOptions(cmd, args)
	// Reject invalid flag combinations locally before checking terminal or contacting Engine.
	if err != nil {
		return err
	}
	// Fail cleanly in non-TTY / --no-input environments with the non-interactive JSON list equivalent.
	if !finderInteractiveCheck(cmd) {
		return formatFinderNonInteractiveError(opts)
	}
	client, err := finderClientFactory()
	// Missing Engine URL or control-plane credential must abort before opening the TUI.
	if err != nil {
		return err
	}
	targets, err := loadFinderServiceTargets(client, opts)
	// Propagate service lookup or workspace membership errors cleanly before starting the inline TUI.
	if err != nil {
		return err
	}

	model := newOperationFinderModel(client, targets, opts)
	finalModel, err := finderProgramRunner(cmd, model)
	// Propagate Bubble Tea runtime failures directly.
	if err != nil {
		return err
	}
	// Esc / Ctrl+C exits cleanly with exit code 0 and prints nothing noisy.
	if finalModel.cancelled || finalModel.selected == nil {
		return nil
	}
	return emitFinderSelectionResult(cmd, client, opts, finalModel)
}

// parseFinderOptions validates arguments and local flags for `service operation find` fail-closed.
func parseFinderOptions(cmd *cobra.Command, args []string) (finderOptions, error) {
	serviceSlug := ""
	// Trim optional positional service slug and reject explicit blank values.
	if len(args) == 1 {
		serviceSlug = strings.TrimSpace(args[0])
		// Reject blank positional arguments instead of silently broadening scope to all services.
		if serviceSlug == "" {
			return finderOptions{}, errors.New("service-slug cannot be empty")
		}
	}
	versionRaw, err := cmd.Flags().GetString("version")
	// Propagate flag read errors fail-closed.
	if err != nil {
		return finderOptions{}, err
	}
	version := strings.TrimSpace(versionRaw)
	// Reject explicit blank --version so callers cannot think a version pin is active.
	if cmd.Flags().Changed("version") && version == "" {
		return finderOptions{}, errors.New("--version cannot be empty")
	}
	// Require a service slug whenever --version is passed so version scope is unambiguous.
	if version != "" && serviceSlug == "" {
		return finderOptions{}, errors.New("--version requires a <service-slug> argument")
	}
	useRegistry, err := cmd.Flags().GetBool("registry")
	// Propagate flag read errors fail-closed.
	if err != nil {
		return finderOptions{}, err
	}
	// Registry catalog search requires an explicit service slug to prevent unbounded catalog crawls.
	if useRegistry && serviceSlug == "" {
		return finderOptions{}, errors.New("--registry requires a <service-slug> argument")
	}
	query, err := cmd.Flags().GetString("query")
	// Propagate flag read errors fail-closed.
	if err != nil {
		return finderOptions{}, err
	}
	limit, err := cmd.Flags().GetInt("limit")
	// Propagate flag read errors fail-closed.
	if err != nil {
		return finderOptions{}, err
	}
	// Bound per-search result limits to prevent unbounded UI or Registry responses.
	if limit < 1 || limit > finderMaxLimit {
		return finderOptions{}, fmt.Errorf("--limit must be between 1 and %d", finderMaxLimit)
	}
	syncTypes, err := cmd.Flags().GetBool("sync")
	// Propagate flag read errors fail-closed.
	if err != nil {
		return finderOptions{}, err
	}
	return finderOptions{
		serviceSlug: serviceSlug,
		version:     version,
		registry:    useRegistry,
		query:       query,
		limit:       limit,
		syncTypes:   syncTypes,
	}, nil
}

// formatFinderNonInteractiveError builds an actionable non-TTY remediation error pointing to `service operation list`.
func formatFinderNonInteractiveError(opts finderOptions) error {
	slug := opts.serviceSlug
	// Use a concrete placeholder when no positional service slug was provided.
	if slug == "" {
		slug = "<service-slug>"
	}
	query := strings.TrimSpace(opts.query)
	// Use a concrete placeholder when no initial query was supplied.
	if query == "" {
		query = "<query>"
	}
	scopeFlag := ""
	// Preserve --registry in the remediation command when the caller requested catalog scope.
	if opts.registry {
		scopeFlag = " --registry"
	}
	return fmt.Errorf("interactive terminal required for 'fused-cli service operation find'; use: fused-cli service operation list%s %s --search %q --json", scopeFlag, slug, query)
}

// loadFinderServiceTargets resolves either one Registry service, one workspace service, or all enabled workspace services.
func loadFinderServiceTargets(client operationFinderClient, opts finderOptions) ([]finderServiceTarget, error) {
	// Explicit --registry queries Registry metadata for one service rather than workspace membership.
	if opts.registry {
		target, err := resolveRegistryFinderTarget(client, opts.serviceSlug, opts.version)
		// Propagate service lookup or version resolution errors directly.
		if err != nil {
			return nil, err
		}
		return assignCanonicalFinderCallSlugs([]finderServiceTarget{target}), nil
	}
	// A positional service slug without --registry scopes strictly to that enabled workspace service.
	if opts.serviceSlug != "" {
		target, err := resolveSingleWorkspaceFinderTarget(client, opts.serviceSlug, opts.version)
		// Membership or version failures abort before entering the TUI.
		if err != nil {
			return nil, err
		}
		return []finderServiceTarget{target}, nil
	}
	services, err := client.ListWorkspaceServices()
	// Propagate Engine listing failures fail-closed.
	if err != nil {
		return nil, err
	}
	targets := make([]finderServiceTarget, 0, len(services))
	for _, svc := range services {
		ver := latestNonDeprecatedWorkspaceServiceVersion(svc)
		// Skip workspace entries that have no active non-deprecated version available to query.
		if ver == "" {
			continue
		}
		slug := strings.TrimSpace(svc.ServiceSlug)
		// Fall back to service name or ID only when Registry slug projection was unavailable.
		if slug == "" {
			slug = strings.TrimSpace(svc.ServiceName)
		}
		// Guarantee every displayable target retains a non-empty identifier.
		if slug == "" {
			slug = svc.ServiceID
		}
		targets = append(targets, finderServiceTarget{
			ServiceID:   svc.ServiceID,
			ServiceSlug: slug,
			ServiceName: strings.TrimSpace(svc.ServiceName),
			Version:     ver,
		})
	}
	sort.Slice(targets, func(i, j int) bool {
		return strings.ToLower(targets[i].ServiceSlug) < strings.ToLower(targets[j].ServiceSlug)
	})
	return assignCanonicalFinderCallSlugs(targets), nil
}

// resolveRegistryFinderTarget resolves one Registry service and exact version (explicit or latest non-deprecated).
func resolveRegistryFinderTarget(client operationFinderClient, slug, requestedVersion string) (finderServiceTarget, error) {
	info, err := client.GetServiceInfo(slug)
	// Propagate Registry lookup errors directly.
	if err != nil {
		return finderServiceTarget{}, err
	}
	// Refuse missing Registry services fail-closed.
	if info == nil {
		return finderServiceTarget{}, fmt.Errorf("service %s not found", slug)
	}
	version := strings.TrimSpace(requestedVersion)
	// Resolve the latest non-deprecated Registry version when --version was omitted so detail fetches have an exact pin.
	if version == "" {
		versions, verErr := client.ServiceVersionSummaries(slug)
		// Propagate version listing failures rather than leaving GetServiceOperation unversioned.
		if verErr != nil {
			return finderServiceTarget{}, verErr
		}
		version = latestNonDeprecatedRegistryVersion(versions)
		// Require at least one active version to inspect operations cleanly.
		if version == "" {
			return finderServiceTarget{}, fmt.Errorf("service %s has no active non-deprecated versions in the Registry", slug)
		}
	}
	displaySlug := strings.TrimSpace(info.DisplaySlug())
	// Preserve caller slug if DisplaySlug is unexpectedly blank.
	if displaySlug == "" {
		displaySlug = slug
	}
	return finderServiceTarget{
		ServiceID:   info.ID,
		ServiceSlug: displaySlug,
		ServiceName: strings.TrimSpace(info.Name),
		Version:     version,
	}, nil
}

// latestNonDeprecatedRegistryVersion selects the newest non-deprecated Registry version summary.
func latestNonDeprecatedRegistryVersion(versions []cliapi.ServiceVersionSummary) string {
	bestName := ""
	bestCreated := ""
	for _, ver := range versions {
		name := strings.TrimSpace(ver.Name)
		// Skip blank tags and explicitly deprecated versions.
		if name == "" || strings.EqualFold(strings.TrimSpace(ver.Status), "deprecated") {
			continue
		}
		// Prefer the most recently created active version deterministically.
		if bestName == "" || ver.CreatedAt >= bestCreated {
			bestName = name
			bestCreated = ver.CreatedAt
		}
	}
	return bestName
}

// resolveSingleWorkspaceFinderTarget verifies workspace membership and resolves the exact or latest active version.
func resolveSingleWorkspaceFinderTarget(client operationFinderClient, slug, requestedVersion string) (finderServiceTarget, error) {
	services, err := client.ListWorkspaceServices()
	// Propagate Engine listing errors fail-closed.
	if err != nil {
		return finderServiceTarget{}, err
	}
	svc, ok := findEnabledWorkspaceService(services, slug)
	// Try exact ID lookup via GetServiceInfo only if direct slug matching did not find the service.
	if !ok {
		info, infoErr := client.GetServiceInfo(slug)
		// Preserve transport errors rather than recasting them as disabled services.
		if infoErr != nil {
			return finderServiceTarget{}, infoErr
		}
		// Match by immutable service ID when the caller passed an unprefixed or alternate slug form.
		if info != nil {
			for _, candidate := range services {
				// Exact service ID confirms workspace activation unambiguously.
				if candidate.ServiceID == info.ID {
					svc = candidate
					ok = true
					break
				}
			}
		}
	}
	// Refuse services that are not enabled in the current workspace.
	if !ok {
		return finderServiceTarget{}, fmt.Errorf("service %s is not enabled in this workspace", slug)
	}
	version := strings.TrimSpace(requestedVersion)
	// Enforce exact version membership when --version is supplied, or pick latest non-deprecated version otherwise.
	if version != "" {
		// Reject versions that are not activated in workspace scope.
		if !workspaceServiceHasVersion(svc, version) {
			return finderServiceTarget{}, fmt.Errorf("version %s for service %s is not enabled in this workspace", version, slug)
		}
	} else {
		version = latestNonDeprecatedWorkspaceServiceVersion(svc)
		// Refuse services lacking any active non-deprecated enabled version.
		if version == "" {
			return finderServiceTarget{}, fmt.Errorf("service %s has no active non-deprecated enabled versions in this workspace", slug)
		}
	}
	displaySlug := strings.TrimSpace(svc.ServiceSlug)
	// Preserve caller slug when Engine did not project ServiceSlug.
	if displaySlug == "" {
		displaySlug = slug
	}
	callSlug := resolveCanonicalWorkspaceCallSlug(services, displaySlug)
	return finderServiceTarget{
		ServiceID:   svc.ServiceID,
		ServiceSlug: displaySlug,
		CallSlug:    callSlug,
		ServiceName: strings.TrimSpace(svc.ServiceName),
		Version:     version,
	}, nil
}

// assignCanonicalFinderCallSlugs assigns clean unambiguous bare slugs (e.g. `stripe`) to
// `@provider/<bare>` targets when only one enabled target maps to `<bare>`, while preserving
// full scoped slugs (e.g. `@acme/billing`, `@partner/billing`) whenever two or more enabled targets collide.
func assignCanonicalFinderCallSlugs(targets []finderServiceTarget) []finderServiceTarget {
	bareCounts := make(map[string]int, len(targets))
	for _, t := range targets {
		bare := strings.ToLower(bareServiceSlug(strings.TrimSpace(t.ServiceSlug)))
		// Count every non-empty bare slug across enabled targets to detect collisions accurately.
		if bare != "" {
			bareCounts[bare]++
		}
	}
	out := make([]finderServiceTarget, len(targets))
	for i, t := range targets {
		// Preserve pre-computed workspace-wide disambiguation when CallSlug was already populated.
		if strings.TrimSpace(t.CallSlug) == "" {
			slug := strings.TrimSpace(t.ServiceSlug)
			bare := bareServiceSlug(slug)
			bareLower := strings.ToLower(bare)
			// Shorten `@provider/<bare>` strictly when `<bare>` is non-empty and unique among enabled targets.
			if strings.HasPrefix(slug, "@") && bare != "" && bareCounts[bareLower] == 1 {
				t.CallSlug = bareLower
			} else {
				t.CallSlug = slug
			}
		}
		out[i] = t
	}
	return out
}

// resolveCanonicalWorkspaceCallSlug computes the clean unambiguous call slug for displaySlug
// against all active enabled workspace services so single-service finder sessions stay collision-safe.
func resolveCanonicalWorkspaceCallSlug(services []cliapi.WorkspaceService, displaySlug string) string {
	trimmed := strings.TrimSpace(displaySlug)
	// Plain (non-scoped) slugs already use their canonical bare identifier directly.
	if !strings.HasPrefix(trimmed, "@") {
		return trimmed
	}
	bareLower := strings.ToLower(bareServiceSlug(trimmed))
	// Keep malformed scoped slugs without a trailing segment unchanged defensively.
	if bareLower == "" {
		return trimmed
	}
	matches := 0
	for _, candidate := range services {
		// Ignore workspace rows lacking an active non-deprecated version.
		if latestNonDeprecatedWorkspaceServiceVersion(candidate) == "" {
			continue
		}
		candSlug := strings.TrimSpace(candidate.ServiceSlug)
		// Fall back to ServiceName only when ServiceSlug was absent.
		if candSlug == "" {
			candSlug = strings.TrimSpace(candidate.ServiceName)
		}
		// Count enabled workspace services sharing the same bare slug.
		if strings.ToLower(bareServiceSlug(candSlug)) == bareLower {
			matches++
		}
	}
	// Shorten `@provider/<bare>` strictly when it is unique across enabled workspace services.
	if matches == 1 {
		return bareLower
	}
	return trimmed
}

// parseFinderQuery splits `<service>:<query>` on the first colon while keeping bare text as cross-service fuzzy input.
func parseFinderQuery(raw string) finderQuery {
	trimmed := strings.TrimSpace(raw)
	// Split on the first colon so `"stripe:"`, `"stripe:refund"`, and `"@acme/billing:create invoice"` scope by service.
	if left, right, hasColon := strings.Cut(trimmed, ":"); hasColon {
		serviceFilter := strings.TrimSpace(left)
		opQuery := strings.TrimSpace(right)
		// Activate service scoping only when a non-empty service prefix precedes the colon.
		if serviceFilter != "" {
			return finderQuery{
				Raw:           trimmed,
				HasService:    true,
				ServiceFilter: serviceFilter,
				OpQuery:       opQuery,
			}
		}
		// Treat a leading colon like `":refund"` as an unscoped fuzzy query for the trailing text.
		return finderQuery{
			Raw:     trimmed,
			OpQuery: opQuery,
		}
	}
	return finderQuery{
		Raw:     trimmed,
		OpQuery: trimmed,
	}
}

// matchFinderServiceTargets selects enabled workspace services matching serviceFilter by exact slug,
// bare `@provider/slug` suffix, prefix, then substring priority.
func matchFinderServiceTargets(targets []finderServiceTarget, serviceFilter string) []finderServiceTarget {
	needle := strings.ToLower(strings.TrimSpace(serviceFilter))
	// Empty filters match every available target.
	if needle == "" {
		return targets
	}
	// Pass 1: exact canonical slug match (handles both `"stripe"` and `"@acme/billing"`).
	exact := make([]finderServiceTarget, 0, len(targets))
	for _, t := range targets {
		// Exact case-insensitive slug equality wins over broader prefix/substring matches.
		if strings.ToLower(t.ServiceSlug) == needle {
			exact = append(exact, t)
		}
	}
	// Return immediately when exact canonical slug matches exist.
	if len(exact) > 0 {
		return exact
	}
	// Pass 2: exact bare slug match after `/` for provider-scoped services when filter omits `/`.
	if !strings.Contains(needle, "/") {
		bareExact := make([]finderServiceTarget, 0, len(targets))
		for _, t := range targets {
			// Match `"billing"` against `"@acme/billing"` when no unprefixed `"billing"` service exists.
			if strings.ToLower(bareServiceSlug(t.ServiceSlug)) == needle {
				bareExact = append(bareExact, t)
			}
		}
		// Return immediately when exact bare-slug matches exist.
		if len(bareExact) > 0 {
			return bareExact
		}
	}
	// Pass 3: prefix match on canonical slug, bare slug, or human service name.
	prefix := make([]finderServiceTarget, 0, len(targets))
	for _, t := range targets {
		slugLower := strings.ToLower(t.ServiceSlug)
		bareLower := strings.ToLower(bareServiceSlug(t.ServiceSlug))
		nameLower := strings.ToLower(t.ServiceName)
		// Prefer prefix hits before falling back to arbitrary substrings.
		if strings.HasPrefix(slugLower, needle) || strings.HasPrefix(bareLower, needle) || strings.HasPrefix(nameLower, needle) {
			prefix = append(prefix, t)
		}
	}
	// Return immediately when prefix matches exist.
	if len(prefix) > 0 {
		return prefix
	}
	// Pass 4: substring match on canonical slug or service name.
	sub := make([]finderServiceTarget, 0, len(targets))
	for _, t := range targets {
		// Fall back to case-insensitive substring match for partial service typing.
		if strings.Contains(strings.ToLower(t.ServiceSlug), needle) || strings.Contains(strings.ToLower(t.ServiceName), needle) {
			sub = append(sub, t)
		}
	}
	return sub
}

// bareServiceSlug strips an optional `@provider/` namespace prefix from a service slug.
func bareServiceSlug(slug string) string {
	// Keep plain slugs unchanged while returning the segment after `/` for `@provider/slug`.
	if idx := strings.LastIndexByte(slug, '/'); idx >= 0 {
		return slug[idx+1:]
	}
	return slug
}

// executeFinderSearch runs bounded concurrent SearchEndpointsPage queries across matched service targets
// and merges/ranks results up to limit without introducing any parallel GraphQL path.
func executeFinderSearch(client operationFinderClient, allTargets []finderServiceTarget, rawQuery string, limit int) ([]finderResultItem, string, error) {
	// Return cleanly when no workspace services are enabled so the TUI shows onboarding guidance.
	if len(allTargets) == 0 {
		return nil, "", nil
	}
	disambiguatedTargets := assignCanonicalFinderCallSlugs(allTargets)
	parsed := parseFinderQuery(rawQuery)
	activeTargets := disambiguatedTargets
	// Restrict searched services strictly to those matching `<service>:` when a prefix was typed.
	if parsed.HasService {
		activeTargets = matchFinderServiceTargets(disambiguatedTargets, parsed.ServiceFilter)
		// Non-matching service prefixes yield zero hits without error so the user can keep typing.
		if len(activeTargets) == 0 {
			return nil, "", nil
		}
	}

	perServiceLimit := limit
	// Cap per-service fetch size across multi-service searches so fan-out stays fast and bounded.
	if len(activeTargets) > 1 && perServiceLimit > finderMultiServiceCap {
		perServiceLimit = finderMultiServiceCap
	}

	type serviceBatch struct {
		items []finderResultItem
		err   error
	}
	batches := make([]serviceBatch, len(activeTargets))
	sem := make(chan struct{}, finderMaxConcurrency)
	var wg sync.WaitGroup
	for idx, target := range activeTargets {
		wg.Add(1)
		go func(i int, svcTarget finderServiceTarget) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			// Reuse the exact same SearchEndpointsPage query used by `service operation list --search`.
			ops, err := client.SearchEndpointsPage(svcTarget.ServiceID, svcTarget.Version, parsed.OpQuery, cliapi.PageOptions{Limit: perServiceLimit})
			// Preserve per-service search errors so partial fan-out can warn instead of discarding other services.
			if err != nil {
				batches[i].err = err
				return
			}
			ops = visibleServiceOperations(ops)
			items := make([]finderResultItem, 0, len(ops))
			for rank, op := range ops {
				items = append(items, finderResultItem{
					Target:      svcTarget,
					Integration: op,
					CallID:      svcTarget.callSlug() + ":" + op.Name,
					serverRank:  rank,
				})
			}
			batches[i].items = items
		}(idx, target)
	}
	wg.Wait()

	merged := make([]finderResultItem, 0, limit)
	var firstErr error
	failedCount := 0
	for _, batch := range batches {
		// Track per-service failures separately so partial workspace results still display cleanly.
		if batch.err != nil {
			failedCount++
			// Retain the first error to surface if every searched service failed.
			if firstErr == nil {
				firstErr = batch.err
			}
			continue
		}
		merged = append(merged, batch.items...)
	}
	// Fail only when every targeted service search failed.
	if failedCount == len(activeTargets) && firstErr != nil {
		return nil, "", firstErr
	}

	ranked := rankFinderItems(merged, parsed.OpQuery)
	// Enforce the caller's --limit ceiling after merging and client-side ranking.
	if len(ranked) > limit {
		ranked = ranked[:limit]
	}
	warning := ""
	// Inform the user non-fatally when some services errored during multi-service fan-out.
	if failedCount > 0 {
		warning = fmt.Sprintf("partial results (%d service search failed)", failedCount)
	}
	return ranked, warning, nil
}

// rankFinderItems sorts merged results by client-side fuzzy relevance, preserving server rank and CallID tie-breaks.
func rankFinderItems(items []finderResultItem, opQuery string) []finderResultItem {
	// Skip unnecessary work on empty or single-element slices.
	if len(items) <= 1 {
		return items
	}
	trimmed := strings.ToLower(strings.TrimSpace(opQuery))
	tokens := strings.Fields(trimmed)
	scored := make([]struct {
		item  finderResultItem
		score int
	}, len(items))
	for i, item := range items {
		scored[i] = struct {
			item  finderResultItem
			score int
		}{
			item:  item,
			score: scoreFinderItem(item, trimmed, tokens),
		}
	}
	sort.SliceStable(scored, func(i, j int) bool {
		// Higher fuzzy relevance always floats to the top.
		if scored[i].score != scored[j].score {
			return scored[i].score > scored[j].score
		}
		// Preserve server-side FTS/trigram ordering when client scores tie.
		if scored[i].item.serverRank != scored[j].item.serverRank {
			return scored[i].item.serverRank < scored[j].item.serverRank
		}
		return strings.ToLower(scored[i].item.CallID) < strings.ToLower(scored[j].item.CallID)
	})
	out := make([]finderResultItem, len(scored))
	for i, entry := range scored {
		out[i] = entry.item
	}
	return out
}

// scoreFinderItem computes a deterministic relevance score across call ID, operation name, path, and description.
func scoreFinderItem(item finderResultItem, queryLower string, tokens []string) int {
	// Leave browse-all empty queries ranked purely by server ordering and alphabetical CallID.
	if queryLower == "" {
		return 0
	}
	opLower := strings.ToLower(item.Integration.Name)
	callLower := strings.ToLower(item.CallID)
	haystack := callLower + " " + strings.ToLower(item.Target.ServiceSlug) + " " + strings.ToLower(item.Integration.Path) + " " + strings.ToLower(item.Integration.Description) + " " + strings.ToLower(item.Target.ServiceName)

	score := 0
	// Strongest boost for exact or prefix matches against operation name or full call ID.
	switch {
	case opLower == queryLower || callLower == queryLower:
		score += 120
	case strings.HasPrefix(opLower, queryLower) || strings.HasPrefix(callLower, queryLower):
		score += 70
	case strings.Contains(opLower, queryLower) || strings.Contains(callLower, queryLower):
		score += 45
	case isSubsequenceMatch(opLower, queryLower):
		score += 20
	}
	matchedTokens := 0
	for _, token := range tokens {
		// Reward each query token found across call ID, path, description, or service name.
		if strings.Contains(haystack, token) {
			matchedTokens++
			score += 20
		}
	}
	// Bonus when every token in a multi-word fuzzy query matches this operation.
	if len(tokens) > 1 && matchedTokens == len(tokens) {
		score += 25
	}
	return score
}

// isSubsequenceMatch reports whether every rune of needle appears in order within haystack.
func isSubsequenceMatch(haystack, needle string) bool {
	// Empty needles trivially match; longer needles cannot fit inside shorter haystacks.
	if len(needle) == 0 || len(needle) > len(haystack) {
		return len(needle) == 0
	}
	nRunes := []rune(needle)
	idx := 0
	for _, r := range haystack {
		// Advance needle pointer whenever the current haystack rune matches.
		if r == nRunes[idx] {
			idx++
			// Succeed as soon as the entire needle subsequence has been matched.
			if idx == len(nRunes) {
				return true
			}
		}
	}
	return false
}

// operationFinderModel implements tea.Model for the inline Enter-to-search operation finder TUI.
type operationFinderModel struct {
	client        operationFinderClient
	targets       []finderServiceTarget
	limit         int
	syncOnEnter   bool
	copyClipboard func(string) error
	syncHandler   func(item finderResultItem, detail *cliapi.ServiceOperationDetail, existing map[string]cliapi.CatalogOperationDescriptor) (string, cliapi.CatalogOperationDescriptor, error)

	input             textinput.Model
	focus             finderFocusMode
	searchSeq         int
	searching         bool
	hasSearched       bool
	lastQuery         string
	items             []finderResultItem
	cursor            int
	detailCache       map[string]*cliapi.ServiceOperationDetail
	detailInFlight    map[string]bool
	detailErr         string
	statusMsg         string
	errMsg            string
	selected          *finderSelection
	cancelled         bool
	width             int
	height            int
	syncedDescriptors map[string]cliapi.CatalogOperationDescriptor
}

// newOperationFinderModel constructs a ready-to-run Bubble Tea model with injectable dependencies for tests.
func newOperationFinderModel(client operationFinderClient, targets []finderServiceTarget, opts finderOptions) operationFinderModel {
	ti := textinput.New()
	ti.Placeholder = finderInputPlaceholder
	ti.Prompt = "❯ "
	ti.CharLimit = 200
	ti.Width = 72
	ti.SetValue(opts.query)
	ti.Focus()

	limit := opts.limit
	// Fall back to the concise 10-result default when callers construct finderOptions directly without flag defaults.
	if limit <= 0 {
		limit = finderDefaultLimit
	}
	initialSearch := len(targets) > 0 && strings.TrimSpace(opts.query) != ""

	return operationFinderModel{
		client:            client,
		targets:           targets,
		limit:             limit,
		syncOnEnter:       opts.syncTypes,
		copyClipboard:     finderClipboardWrite,
		syncHandler:       defaultFinderSyncHandler,
		input:             ti,
		focus:             finderFocusInput,
		searching:         initialSearch,
		lastQuery:         opts.query,
		detailCache:       make(map[string]*cliapi.ServiceOperationDetail),
		detailInFlight:    make(map[string]bool),
		syncedDescriptors: make(map[string]cliapi.CatalogOperationDescriptor),
		width:             100,
		height:            30,
	}
}

// defaultFinderSyncHandler merges the highlighted operation's descriptor into both the current session set
// and any previously synced operations in fused/generated/index.d.ts.
func defaultFinderSyncHandler(
	item finderResultItem,
	detail *cliapi.ServiceOperationDetail,
	existing map[string]cliapi.CatalogOperationDescriptor,
) (string, cliapi.CatalogOperationDescriptor, error) {
	desc := catalogDescriptorFromOperationDetail(item.Target.callSlug(), detail)
	combined := make([]cliapi.CatalogOperationDescriptor, 0, len(existing)+1)
	for key, prev := range existing {
		// Replace any earlier descriptor for the same operation rather than duplicating it.
		if key == desc.Operation {
			continue
		}
		combined = append(combined, prev)
	}
	combined = append(combined, desc)
	_, err := mergeSurgicalDescriptorsIntoFile(combined, defaultRuntimeTypesOutPath)
	// Propagate atomic file write or rendering failures to the inline TUI status bar.
	if err != nil {
		return "", cliapi.CatalogOperationDescriptor{}, err
	}
	return defaultRuntimeTypesOutPath, desc, nil
}

// Init focuses the prompt blink cursor and only runs an initial search when --query was explicitly provided.
func (m operationFinderModel) Init() tea.Cmd {
	// Skip automatic search round-trips when no workspace services exist or when --query was omitted.
	if len(m.targets) == 0 || strings.TrimSpace(m.input.Value()) == "" {
		return textinput.Blink
	}
	return tea.Batch(textinput.Blink, m.runSearchCmd(m.searchSeq, m.input.Value()))
}

// Update processes keyboard navigation, Enter-triggered search results, lazy detail fetches, and in-TUI copy/sync actions.
func (m operationFinderModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	// Route Bubble Tea lifecycle, window, network, and keyboard messages cleanly.
	switch typed := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = typed.Width
		m.height = typed.Height
		// Keep text input width bounded cleanly within the terminal viewport.
		if m.width > 12 {
			m.input.Width = m.width - 8
		}
		return m, nil
	case finderSearchResultMsg:
		return m.handleSearchResultMsg(typed)
	case finderDetailResultMsg:
		return m.handleDetailResultMsg(typed)
	case finderSyncResultMsg:
		return m.handleSyncResultMsg(typed)
	case tea.KeyMsg:
		return m.handleKeyMsg(typed)
	default:
		// Forward blink and internal input messages to textinput when the search box is focused.
		if m.focus == finderFocusInput {
			var cmd tea.Cmd
			m.input, cmd = m.input.Update(msg)
			return m, cmd
		}
		return m, nil
	}
}

// handleSearchResultMsg applies search results strictly when seq matches searchSeq, preventing out-of-order overwrites.
func (m operationFinderModel) handleSearchResultMsg(msg finderSearchResultMsg) (tea.Model, tea.Cmd) {
	// Drop out-of-order responses from superseded queries.
	if msg.seq != m.searchSeq {
		return m, nil
	}
	m.searching = false
	m.hasSearched = true
	m.lastQuery = msg.query
	// Surface search errors inline without terminating the interactive session.
	if msg.err != nil {
		m.errMsg = sanitizeTerminalText(msg.err.Error())
		m.items = nil
		m.cursor = 0
		return m, nil
	}
	m.errMsg = ""
	m.items = msg.items
	m.cursor = 0
	// Display partial fan-out warning only when no higher-priority user status message is present.
	if msg.warning != "" {
		m.statusMsg = msg.warning
	}
	return m, m.ensureSelectedDetailCmd()
}

// handleDetailResultMsg caches fetched operation details and refreshes detail error state for the active selection.
func (m operationFinderModel) handleDetailResultMsg(msg finderDetailResultMsg) (tea.Model, tea.Cmd) {
	delete(m.detailInFlight, msg.key)
	// Store successful detail fetches in the session cache so revisiting rows incurs zero extra RPCs.
	if msg.err == nil && msg.detail != nil {
		m.detailCache[msg.key] = msg.detail
		// Clear detail error when the active highlighted row finishes loading cleanly.
		if msg.key == m.selectedDetailKey() {
			m.detailErr = ""
		}
		return m, nil
	}
	// Display detail fetch errors only when the failed row is still highlighted.
	if msg.err != nil && msg.key == m.selectedDetailKey() {
		m.detailErr = sanitizeTerminalText(msg.err.Error())
	}
	return m, nil
}

// handleSyncResultMsg updates the inline status bar after an in-TUI surgical sync completes.
func (m operationFinderModel) handleSyncResultMsg(msg finderSyncResultMsg) (tea.Model, tea.Cmd) {
	// Keep the finder open on sync errors while reporting the failure inline.
	if msg.err != nil {
		m.statusMsg = fmt.Sprintf("Sync failed for %s: %s", sanitizeTerminalText(msg.callID), sanitizeTerminalText(msg.err.Error()))
		return m, nil
	}
	m.syncedDescriptors[msg.descriptor.Operation] = msg.descriptor
	m.statusMsg = fmt.Sprintf("Synced %s -> %s", sanitizeTerminalText(msg.callID), msg.typesOut)
	return m, nil
}

// handleKeyMsg dispatches global shortcuts (Esc/Ctrl+C/Ctrl+Y/Ctrl+S) and delegates Enter plus navigation by focus pane.
func (m operationFinderModel) handleKeyMsg(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// Always honor Esc and Ctrl+C to quit cleanly with exit code 0, plus chord shortcuts for copy/sync.
	switch msg.String() {
	case "esc", "ctrl+c":
		m.cancelled = true
		return m, tea.Quit
	case "ctrl+y":
		return m.copyHighlightedSnippet()
	case "ctrl+s":
		return m.triggerSyncHighlighted()
	}
	// Delegate Enter, navigation, and typing keys according to active focus pane.
	if m.focus == finderFocusList {
		return m.handleListKeyMsg(msg)
	}
	return m.handleInputKeyMsg(msg)
}

// handleInputKeyMsg edits the query locally with zero network calls while typing, submits search on Enter,
// and moves focus into the results list on Down/Tab when results exist.
func (m operationFinderModel) handleInputKeyMsg(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// Handle explicit search submission and focus transfer from the search box into results.
	switch msg.String() {
	case "enter":
		// Keep the prompt open with zero network requests when no workspace services exist.
		if len(m.targets) == 0 {
			return m, nil
		}
		m.statusMsg = ""
		m.errMsg = ""
		m.detailErr = ""
		m.searchSeq++
		m.searching = true
		return m, m.runSearchCmd(m.searchSeq, m.input.Value())
	case "down", "ctrl+n", "tab":
		// Enter the results list at the highlighted row (row 0 after a fresh search) so Enter can pick it cleanly.
		if len(m.items) > 0 {
			m.focus = finderFocusList
			m.input.Blur()
			return m, m.ensureSelectedDetailCmd()
		}
		return m, nil
	case "up", "ctrl+p":
		// Ignore upward keys inside the top input box so scrolling never unexpectedly enters the results list.
		return m, nil
	}

	prev := m.input.Value()
	var inputCmd tea.Cmd
	m.input, inputCmd = m.input.Update(msg)
	next := m.input.Value()
	// Editing the query never triggers a network search until Enter, and invalidates any earlier in-flight search.
	if next != prev {
		m.statusMsg = ""
		// Bump searchSeq if an older request was still in flight so its stale response cannot clobber the edited query.
		if m.searching {
			m.searchSeq++
			m.searching = false
		}
	}
	return m, inputCmd
}

// handleListKeyMsg handles results list navigation, Enter confirmation, single-key copy (`c`), surgical sync (`s`), and returning to search.
func (m operationFinderModel) handleListKeyMsg(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// Dispatch list-mode confirmation, navigation, copy/sync shortcuts, and quick return to search input.
	switch msg.String() {
	case "enter":
		// Confirm highlighted operation and exit cleanly when results exist; stay open on zero matches.
		if item, ok := m.highlightedItem(); ok {
			m.selected = &finderSelection{
				Item:   item,
				Detail: m.detailCache[item.detailKey()],
			}
			return m, tea.Quit
		}
		return m, nil
	case "down", "ctrl+n":
		// Clamp cursor at the last item while lazily fetching the newly highlighted operation's schema.
		if m.cursor+1 < len(m.items) {
			m.cursor++
			m.detailErr = ""
			return m, m.ensureSelectedDetailCmd()
		}
		return m, nil
	case "up", "ctrl+p":
		// Move up through results, returning focus seamlessly to the search box above row 0.
		if m.cursor > 0 {
			m.cursor--
			m.detailErr = ""
			return m, m.ensureSelectedDetailCmd()
		}
		m.focus = finderFocusInput
		return m, m.input.Focus()
	case "c":
		return m.copyHighlightedSnippet()
	case "s":
		return m.triggerSyncHighlighted()
	case "/", "tab":
		m.focus = finderFocusInput
		return m, m.input.Focus()
	case "backspace":
		m.focus = finderFocusInput
		focusCmd := m.input.Focus()
		updated, inputCmd := m.handleInputKeyMsg(msg)
		return updated, tea.Batch(focusCmd, inputCmd)
	default:
		return m, nil
	}
}

// runSearchCmd constructs the async tea.Cmd executing bounded search across targets for seq/query.
func (m operationFinderModel) runSearchCmd(seq int, query string) tea.Cmd {
	client := m.client
	targets := m.targets
	limit := m.limit
	return func() tea.Msg {
		items, warning, err := executeFinderSearch(client, targets, query, limit)
		return finderSearchResultMsg{
			seq:     seq,
			query:   query,
			items:   items,
			warning: warning,
			err:     err,
		}
	}
}

// ensureSelectedDetailCmd lazily schedules GetServiceOperation for the highlighted row when not cached or in flight.
func (m *operationFinderModel) ensureSelectedDetailCmd() tea.Cmd {
	item, ok := m.highlightedItem()
	// Nothing to fetch when no result is highlighted.
	if !ok {
		return nil
	}
	key := item.detailKey()
	// Skip network calls when the operation schema is already cached or currently loading.
	if _, cached := m.detailCache[key]; cached || m.detailInFlight[key] {
		return nil
	}
	m.detailInFlight[key] = true
	client := m.client
	return func() tea.Msg {
		detail, err := client.GetServiceOperation(item.Target.ServiceID, item.Target.Version, item.Integration.Name, cliapi.ServiceOperationDetailOptions{
			IncludeRequest:   true,
			IncludeResponses: true,
		})
		return finderDetailResultMsg{key: key, detail: detail, err: err}
	}
}

// copyHighlightedSnippet writes the highlighted `await fused.call(...)` snippet to clipboard while keeping the finder open.
func (m operationFinderModel) copyHighlightedSnippet() (tea.Model, tea.Cmd) {
	item, ok := m.highlightedItem()
	// Ignore copy shortcuts cleanly when there is no highlighted operation.
	if !ok {
		return m, nil
	}
	snippet := renderFusedCallSnippet(item.CallID, m.detailCache[item.detailKey()])
	// Surface clipboard errors inline non-fatally so headless/SSH sessions stay interactive.
	if err := m.copyClipboard(snippet); err != nil {
		m.statusMsg = fmt.Sprintf("Clipboard unavailable: %s", sanitizeTerminalText(err.Error()))
		return m, nil
	}
	m.statusMsg = fmt.Sprintf("Copied %s to clipboard", sanitizeTerminalText(item.CallID))
	return m, nil
}

// triggerSyncHighlighted schedules surgical TypeScript type sync for the highlighted operation while staying open.
func (m operationFinderModel) triggerSyncHighlighted() (tea.Model, tea.Cmd) {
	item, ok := m.highlightedItem()
	// Ignore sync shortcuts cleanly when there is no highlighted operation.
	if !ok {
		return m, nil
	}
	cached := m.detailCache[item.detailKey()]
	client := m.client
	handler := m.syncHandler
	// Snapshot already-synced descriptors so the background goroutine never races with UI state.
	snapshot := make(map[string]cliapi.CatalogOperationDescriptor, len(m.syncedDescriptors))
	for k, v := range m.syncedDescriptors {
		snapshot[k] = v
	}
	m.statusMsg = fmt.Sprintf("Syncing %s...", sanitizeTerminalText(item.CallID))
	return m, func() tea.Msg {
		detail := cached
		// Fetch full request/response schema on demand when the user pressed `s` before lazy detail finished.
		if detail == nil {
			fetched, err := client.GetServiceOperation(item.Target.ServiceID, item.Target.Version, item.Integration.Name, cliapi.ServiceOperationDetailOptions{
				IncludeRequest:   true,
				IncludeResponses: true,
			})
			// Report fetch failures inline without exiting the TUI.
			if err != nil {
				return finderSyncResultMsg{callID: item.CallID, err: err}
			}
			detail = fetched
		}
		typesOut, desc, err := handler(item, detail, snapshot)
		return finderSyncResultMsg{
			callID:     item.CallID,
			typesOut:   typesOut,
			descriptor: desc,
			err:        err,
		}
	}
}

// highlightedItem returns the currently highlighted result item, if any.
func (m operationFinderModel) highlightedItem() (finderResultItem, bool) {
	// Guard against empty result lists or out-of-range cursors.
	if len(m.items) == 0 || m.cursor < 0 || m.cursor >= len(m.items) {
		return finderResultItem{}, false
	}
	return m.items[m.cursor], true
}

// selectedDetailKey returns the cache key of the currently highlighted item, or "" when none is selected.
func (m operationFinderModel) selectedDetailKey() string {
	item, ok := m.highlightedItem()
	// Return empty key when no row is highlighted.
	if !ok {
		return ""
	}
	return item.detailKey()
}

// effectiveWidth returns the bounded terminal width used for single-line truncation in inline rendering.
func (m operationFinderModel) effectiveWidth() int {
	// Default to 100 columns before Bubble Tea delivers an explicit terminal WindowSizeMsg.
	if m.width <= 0 {
		return 100
	}
	return m.width
}

// View renders the inline header, search box, compact results list, detail preview card, and keybinding footer.
func (m operationFinderModel) View() string {
	sections := []string{
		m.renderHeaderView(),
		m.renderResultsView(),
	}
	// Include the compact detail preview card only when a result row is highlighted.
	if detailPane := m.renderDetailPaneView(); detailPane != "" {
		sections = append(sections, detailPane)
	}
	sections = append(sections, m.renderFooterView())
	return strings.Join(sections, "\n")
}

// renderHeaderView renders the title bar and interactive search input prompt.
func (m operationFinderModel) renderHeaderView() string {
	titleStyle := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("12"))
	hintStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	boxBorder := lipgloss.Color("8")
	// Highlight the prompt border when search input owns keyboard focus.
	if m.focus == finderFocusInput {
		boxBorder = lipgloss.Color("12")
	}
	inputBox := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(boxBorder).
		Padding(0, 1).
		Render(m.input.View())

	header := titleStyle.Render("Fused Operation Finder")
	// Show the count of loaded searchable workspace services alongside the title.
	if len(m.targets) == 1 {
		header += " " + hintStyle.Render(fmt.Sprintf("(%s@%s)", sanitizeTerminalText(m.targets[0].ServiceSlug), sanitizeTerminalText(m.targets[0].Version)))
	} else if len(m.targets) > 1 {
		header += " " + hintStyle.Render(fmt.Sprintf("(%d workspace services)", len(m.targets)))
	}
	// Display subtle spinner text while an Enter-triggered search is in flight.
	if m.searching {
		header += " " + hintStyle.Render("searching...")
	}
	return header + "\n" + inputBox
}

// renderResultsView renders the concise single-line operation list or inline idle/empty/error guidance without exiting.
func (m operationFinderModel) renderResultsView() string {
	dimStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	errStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("9"))
	selectedStyle := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("14"))
	methodStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("11"))

	// Show actionable empty-workspace onboarding guidance when zero services are enabled.
	if len(m.targets) == 0 {
		return dimStyle.Render(finderEmptyWorkspaceMessage)
	}
	// Render search transport failures inline while keeping the prompt open for retries.
	if m.errMsg != "" {
		return errStyle.Render("Search error: " + m.errMsg)
	}
	// Handle loading, pre-search idle state, and zero-match search outcomes cleanly without exiting.
	if len(m.items) == 0 {
		// Distinguish in-flight loading from idle startup and zero-match search results.
		if m.searching {
			return dimStyle.Render("Searching operations...")
		}
		// Prompt the user to type and press Enter before any search has been submitted.
		if !m.hasSearched {
			return dimStyle.Render(finderIdlePromptMessage)
		}
		q := sanitizeTerminalText(strings.TrimSpace(m.lastQuery))
		// Fall back to current input text when lastQuery was blank.
		if q == "" {
			q = sanitizeTerminalText(strings.TrimSpace(m.input.Value()))
		}
		// Show exact no-match message including the searched query when non-empty.
		if q != "" {
			return dimStyle.Render(fmt.Sprintf("No matching operations for %q — refine your query and press Enter", q))
		}
		return dimStyle.Render("No matching operations — refine your query and press Enter")
	}

	rowWidth := m.effectiveWidth()
	lines := make([]string, 0, len(m.items))
	for i, item := range m.items {
		lines = append(lines, formatFinderResultRow(
			item,
			m.detailCache[item.detailKey()],
			i == m.cursor,
			rowWidth,
			selectedStyle,
			methodStyle,
			dimStyle,
		))
	}
	return strings.Join(lines, "\n")
}

// formatFinderResultRow formats one single-line result entry truncated cleanly to maxWidth so inline rendering never wraps.
func formatFinderResultRow(
	item finderResultItem,
	detail *cliapi.ServiceOperationDetail,
	selected bool,
	maxWidth int,
	selectedStyle, methodStyle, dimStyle lipgloss.Style,
) string {
	// Default to a standard 100-column budget when no terminal width is set.
	if maxWidth <= 0 {
		maxWidth = 100
	}
	cursorGlyph := "  "
	// Highlight the active row clearly with a leading pointer glyph.
	if selected {
		cursorGlyph = "▸ "
	}
	avail := maxWidth - lipgloss.Width(cursorGlyph)
	// Guarantee at least one visible cell even on pathologically narrow terminals.
	if avail < 1 {
		avail = 1
	}
	callID := truncateDisplayText(sanitizeTerminalText(item.CallID), avail)
	nameText := callID
	// Apply accent styling only after width truncation so ANSI codes are never split mid-sequence.
	if selected {
		nameText = selectedStyle.Render(callID)
	}
	line := cursorGlyph + nameText
	remaining := avail - lipgloss.Width(callID)

	rawBadge := formatFinderOperationBadge(item, detail)
	// Append the method/path badge when enough columns remain to keep it legible on the same line.
	if rawBadge != "" && remaining >= 5 {
		badgeText := truncateDisplayText(rawBadge, remaining-2)
		line += "  " + methodStyle.Render(badgeText)
		remaining -= 2 + lipgloss.Width(badgeText)
	}

	rawDesc := sanitizeTerminalText(item.Integration.Description)
	// Append a truncated description only when spare single-line width remains after the badge.
	if rawDesc != "" && remaining >= 6 {
		descText := truncateDisplayText(rawDesc, remaining-2)
		line += "  " + dimStyle.Render(descText)
	}
	return line
}

// renderDetailPaneView renders a compact highlighted operation card with bounded parameter lines and an 8-line max snippet preview.
func (m operationFinderModel) renderDetailPaneView() string {
	item, ok := m.highlightedItem()
	// Omit the detail card when no operation is currently highlighted.
	if !ok {
		return ""
	}
	labelStyle := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("12"))
	dimStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	codeStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("10"))
	errStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("9"))

	innerWidth := m.effectiveWidth() - 6
	// Preserve a readable minimum interior width inside the rounded preview box.
	if innerWidth < 36 {
		innerWidth = 36
	}

	detail := m.detailCache[item.detailKey()]
	var lines []string
	callID := truncateDisplayText(sanitizeTerminalText(item.CallID), innerWidth)
	titleLine := labelStyle.Render(callID)
	badge := formatFinderOperationBadge(item, detail)
	// Append the parenthesized method/path badge only within the box's single-line width budget.
	if badgeAvail := innerWidth - lipgloss.Width(callID) - 3; badge != "" && badgeAvail >= 3 {
		titleLine += " " + dimStyle.Render("("+truncateDisplayText(badge, badgeAvail)+")")
	}
	lines = append(lines, titleLine)

	desc := item.Integration.Description
	// Prefer the fuller detail description once loaded lazily.
	if detail != nil && strings.TrimSpace(detail.Description) != "" {
		desc = detail.Description
	}
	// Display cleaned single-line summary description when present.
	if cleanDesc := truncateDisplayText(sanitizeTerminalText(desc), innerWidth); cleanDesc != "" {
		lines = append(lines, dimStyle.Render(cleanDesc))
	}

	// Render loading status, detail error, or concise single-line required/optional parameter summaries.
	switch {
	case m.detailErr != "":
		lines = append(lines, errStyle.Render("Schema detail unavailable: "+truncateDisplayText(m.detailErr, innerWidth-26)))
	case detail == nil:
		lines = append(lines, dimStyle.Render("Loading parameters & schema..."))
	default:
		reqParams, optParams := extractOperationParams(detail)
		lines = append(lines, formatParamSummaryLine("Required", reqParams, innerWidth, dimStyle))
		lines = append(lines, formatParamSummaryLine("Optional", optParams, innerWidth, dimStyle))
	}

	// Clamp the inline preview snippet to at most 8 lines so large endpoints stay compact; Enter and c emit the full snippet.
	snippet := clampSnippetPreview(renderFusedCallSnippet(item.CallID, detail), finderPreviewSnippetMaxLines)
	lines = append(lines, "")
	lines = append(lines, codeStyle.Render(snippet))

	paneBorder := lipgloss.Color("8")
	// Accent the detail card border when results list owns focus.
	if m.focus == finderFocusList {
		paneBorder = lipgloss.Color("14")
	}
	return lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(paneBorder).
		Padding(0, 1).
		Render(strings.Join(lines, "\n"))
}

// clampSnippetPreview bounds a preview snippet to at most maxLines lines with a `// ...` ellipsis
// while leaving full snippets untouched for Enter stdout output and clipboard copy.
func clampSnippetPreview(snippet string, maxLines int) string {
	// Return unmodified snippets when maxLines is unset.
	if maxLines <= 0 {
		return snippet
	}
	lines := strings.Split(snippet, "\n")
	// Preserve short snippets verbatim when they fit within the compact inline preview limit.
	if len(lines) <= maxLines {
		return snippet
	}
	// Preserve the closing `});` beneath `  // ...` for multi-line call objects when at least 3 lines are permitted.
	if maxLines >= 3 && strings.TrimSpace(lines[len(lines)-1]) == "});" {
		clamped := make([]string, 0, maxLines)
		clamped = append(clamped, lines[:maxLines-2]...)
		clamped = append(clamped, "  // ...", lines[len(lines)-1])
		return strings.Join(clamped, "\n")
	}
	// Emit a trailing `// ...` line when the preview budget is very small or the snippet is not a call block.
	clamped := make([]string, 0, maxLines)
	clamped = append(clamped, lines[:maxLines-1]...)
	clamped = append(clamped, "// ...")
	return strings.Join(clamped, "\n")
}

// formatParamSummaryLine renders one concise single-line `Required: a (string), b (number)` or `Required: none` summary.
func formatParamSummaryLine(label string, params []finderParamInfo, maxWidth int, dimStyle lipgloss.Style) string {
	// Show explicit "none" when an operation has zero parameters in this group.
	if len(params) == 0 {
		return dimStyle.Render(label + ": none")
	}
	prefix := label + ": "
	parts := make([]string, 0, len(params))
	for _, p := range params {
		entry := sanitizeTerminalText(p.Name)
		// Attach parameter type concisely for quick authoring reference.
		if p.Type != "" {
			entry += " (" + sanitizeTerminalText(p.Type) + ")"
		}
		parts = append(parts, entry)
	}
	full := prefix + strings.Join(parts, ", ")
	// Keep short parameter lists verbatim whenever they fit cleanly on one line.
	if maxWidth <= 0 || lipgloss.Width(full) <= maxWidth {
		return full
	}
	// Trim overflowing parameter lists with a "+N more" suffix so huge Stripe endpoints do not wrap across many lines.
	var kept []string
	used := lipgloss.Width(prefix)
	for i, part := range parts {
		remaining := len(parts) - i
		sep := 0
		// Reserve width for ", " between consecutive parameter entries.
		if len(kept) > 0 {
			sep = 2
		}
		moreSuffix := ""
		// Reserve width for "+N more" whenever additional parameters follow this entry.
		if remaining > 1 {
			moreSuffix = fmt.Sprintf(", +%d more", remaining-1)
		}
		partWidth := lipgloss.Width(part)
		// Stop before adding an entry that would overflow maxWidth once the remaining count suffix is appended.
		if len(kept) > 0 && used+sep+partWidth+lipgloss.Width(moreSuffix) > maxWidth {
			return prefix + strings.Join(kept, ", ") + fmt.Sprintf(", +%d more", remaining)
		}
		kept = append(kept, part)
		used += sep + partWidth
	}
	return truncateDisplayText(prefix+strings.Join(kept, ", "), maxWidth)
}

// renderFooterView renders inline status confirmations (copy/sync) plus focus-aware keybinding hints.
func (m operationFinderModel) renderFooterView() string {
	statusStyle := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("10"))
	helpStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("8"))

	var help string
	// Surface the active focus pane's exact Enter and navigation controls clearly.
	if m.focus == finderFocusList {
		help = "↑/↓ move · Enter pick & print · c copy · s sync · / search again · Esc quit"
	} else {
		help = "Enter search · ↓/Tab select result · Ctrl+C/Esc quit"
	}
	// Prepend inline confirmation banner when copy/sync/warning status is active.
	if m.statusMsg != "" {
		return statusStyle.Render(m.statusMsg) + "\n" + helpStyle.Render(help)
	}
	return helpStyle.Render(help)
}

// formatFinderOperationBadge builds a concise method+path or protocol+kind label for an operation row.
func formatFinderOperationBadge(item finderResultItem, detail *cliapi.ServiceOperationDetail) string {
	method := strings.TrimSpace(item.Integration.Method)
	path := strings.TrimSpace(item.Integration.Path)
	// Prefer HTTP method + path when present.
	if method != "" && path != "" {
		return sanitizeTerminalText(method + " " + path)
	}
	// Fall back to protocol/operation kind metadata for non-REST surfaces (GraphQL, MCP, A2A).
	if detail != nil {
		proto := strings.ToUpper(strings.TrimSpace(detail.ProviderProtocol))
		kind := strings.TrimSpace(detail.OperationKind)
		// Join protocol and kind cleanly when both exist.
		if proto != "" && kind != "" {
			return sanitizeTerminalText(proto + " " + kind)
		}
		// Return whichever protocol descriptor is populated.
		if proto != "" {
			return sanitizeTerminalText(proto)
		}
		if kind != "" {
			return sanitizeTerminalText(kind)
		}
	}
	// Preserve standalone method or path when only one is available.
	if method != "" {
		return sanitizeTerminalText(method)
	}
	if path != "" {
		return sanitizeTerminalText(path)
	}
	return "OP"
}

// extractOperationParams extracts sorted required and optional input fields from Parameters and RequestContent projection.
func extractOperationParams(detail *cliapi.ServiceOperationDetail) ([]finderParamInfo, []finderParamInfo) {
	// Return empty slices safely when detail has not been fetched yet.
	if detail == nil {
		return nil, nil
	}
	byName := make(map[string]finderParamInfo)
	for _, p := range detail.Parameters {
		name := strings.TrimSpace(p.Name)
		// Ignore malformed blank parameter names defensively.
		if name == "" {
			continue
		}
		byName[name] = finderParamInfo{
			Name:     name,
			In:       strings.TrimSpace(p.In),
			Type:     strings.TrimSpace(p.Type),
			Required: p.Required,
		}
	}
	// Merge request body projection fields using Fused's flat operation input mapping.
	if detail.RequestContent != nil {
		mergeRequestParamsForFinder(detail.RequestContent, byName)
	}
	required := make([]finderParamInfo, 0, len(byName))
	optional := make([]finderParamInfo, 0, len(byName))
	for _, info := range byName {
		// Partition merged fields cleanly into required vs optional lists.
		if info.Required {
			required = append(required, info)
		} else {
			optional = append(optional, info)
		}
	}
	sort.Slice(required, func(i, j int) bool { return required[i].Name < required[j].Name })
	sort.Slice(optional, func(i, j int) bool { return optional[i].Name < optional[j].Name })
	return required, optional
}

// mergeRequestParamsForFinder adds flattened body properties (or payload_parameter for non-object bodies) to byName.
func mergeRequestParamsForFinder(content *cliapi.ServiceRuntimeRequestContent, byName map[string]finderParamInfo) {
	rep := selectPrimaryRequestRepresentation(content)
	// Skip when no request representation carries a schema projection.
	if rep == nil {
		return
	}
	bodySchema := representationSchemaToJSONSchema(rep.Schema, rep.ItemSchema)
	// Skip when the selected representation has no projected structure.
	if bodySchema == nil {
		return
	}
	// Object-shaped bodies map their top-level properties directly into flat operation input.
	if props, ok := bodySchema["properties"].(map[string]any); ok && len(props) > 0 {
		reqSet := make(map[string]bool)
		// Promote body required keys when the request body itself is required.
		if content.Required {
			// Populate lookup set for required body properties.
			if rawReq, hasReq := bodySchema["required"].([]any); hasReq {
				for _, entry := range rawReq {
					// Record valid required property names.
					if key, isStr := entry.(string); isStr {
						reqSet[key] = true
					}
				}
			}
		}
		for propName, rawProp := range props {
			propType := ""
			// Extract primitive/composite JSON Schema type string for display and placeholder generation.
			if propMap, isMap := rawProp.(map[string]any); isMap {
				propType, _ = propMap["type"].(string)
			}
			existing, exists := byName[propName]
			byName[propName] = finderParamInfo{
				Name:     propName,
				In:       "body",
				Type:     firstNonEmptyString(propType, existing.Type),
				Required: (exists && existing.Required) || reqSet[propName],
			}
		}
		return
	}
	payloadParam := strings.TrimSpace(content.PayloadParameter)
	// Default non-object body wrapper parameter to "body".
	if payloadParam == "" {
		payloadParam = "body"
	}
	bodyType, _ := bodySchema["type"].(string)
	existing, exists := byName[payloadParam]
	byName[payloadParam] = finderParamInfo{
		Name:     payloadParam,
		In:       "body",
		Type:     firstNonEmptyString(bodyType, existing.Type),
		Required: (exists && existing.Required) || content.Required,
	}
}

// firstNonEmptyString returns primary when non-empty, otherwise fallback.
func firstNonEmptyString(primary, fallback string) string {
	// Prefer primary value when populated.
	if strings.TrimSpace(primary) != "" {
		return primary
	}
	return fallback
}

// renderFusedCallSnippet builds a ready-to-paste `const result = await fused.call("<service>:<operation>", ...);` snippet
// with required input fields prefilled as typed placeholders when present.
func renderFusedCallSnippet(callID string, detail *cliapi.ServiceOperationDetail) string {
	quotedCallID, err := jsStringLiteral(callID)
	// Fall back to Go quoting only if JSON string encoding fails unexpectedly.
	if err != nil {
		quotedCallID = fmt.Sprintf("%q", callID)
	}
	reqParams, optParams := extractOperationParams(detail)
	// Prefill required parameters cleanly as typed object literal properties.
	if len(reqParams) > 0 {
		var b strings.Builder
		fmt.Fprintf(&b, "const result = await fused.call(%s, {\n", quotedCallID)
		for _, param := range reqParams {
			fmt.Fprintf(&b, "  %s: %s,\n", formatFinderTSKey(param.Name), snippetPlaceholderForType(param.Type))
		}
		b.WriteString("});")
		return b.String()
	}
	// When detail is loaded and confirms zero inputs, omit the empty second object argument.
	if detail != nil && len(optParams) == 0 {
		return fmt.Sprintf("const result = await fused.call(%s);", quotedCallID)
	}
	return fmt.Sprintf("const result = await fused.call(%s, {});", quotedCallID)
}

// snippetPlaceholderForType maps a JSON Schema / OpenAPI type onto a clean TypeScript placeholder expression.
func snippetPlaceholderForType(schemaType string) string {
	// Emit idiomatic typed zero-value placeholders so pasted snippets compile cleanly under strict TypeScript.
	switch strings.ToLower(strings.TrimSpace(schemaType)) {
	case "integer", "number":
		return "0"
	case "boolean":
		return "false"
	case "array":
		return "[]"
	case "object":
		return "{}"
	default:
		return `""`
	}
}

// formatFinderTSKey emits a bare JS identifier when safe or an ECMAScript-quoted key otherwise.
func formatFinderTSKey(name string) string {
	// Quote keys containing hyphens, dots, or non-identifier characters so pasted TS stays syntactically valid.
	if isValidFinderTSIdentifier(name) {
		return name
	}
	quoted, err := jsStringLiteral(name)
	// Fall back to %q only if JSON marshaling ever fails unexpectedly.
	if err != nil {
		return fmt.Sprintf("%q", name)
	}
	return quoted
}

// isValidFinderTSIdentifier reports whether name is a safe bare ASCII TypeScript object property identifier.
func isValidFinderTSIdentifier(name string) bool {
	// Empty strings must always be quoted.
	if len(name) == 0 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isStart := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c == '$'
		isDigit := c >= '0' && c <= '9'
		// First byte must be an identifier start character.
		if i == 0 && !isStart {
			return false
		}
		// Remaining bytes allow ASCII digits alongside identifier start characters.
		if i > 0 && !isStart && !isDigit {
			return false
		}
	}
	return true
}

// emitFinderSelectionResult prints the confirmed call ID + ready-to-paste snippet to stdout,
// copies the snippet best-effort to clipboard, and optionally runs surgical type sync when --sync is set.
func emitFinderSelectionResult(cmd *cobra.Command, client operationFinderClient, opts finderOptions, finalModel operationFinderModel) error {
	sel := finalModel.selected
	detail := sel.Detail
	// Fetch full operation detail synchronously if the user hit Enter before lazy loading completed.
	if detail == nil {
		fetched, err := client.GetServiceOperation(sel.Item.Target.ServiceID, sel.Item.Target.Version, sel.Item.Integration.Name, cliapi.ServiceOperationDetailOptions{
			IncludeRequest:   true,
			IncludeResponses: true,
		})
		// Detail fetch failures are fatal only when --sync needs schemas; otherwise emit the base snippet cleanly.
		if err != nil && opts.syncTypes {
			return fmt.Errorf("fetch operation %s for --sync: %w", sel.Item.CallID, err)
		}
		detail = fetched
	}

	snippet := renderFusedCallSnippet(sel.Item.CallID, detail)
	fmt.Fprintf(cmd.OutOrStdout(), "%s\n\n%s\n", sel.Item.CallID, snippet)

	// Best-effort clipboard copy must never fail the command on headless/Wayland/SSH environments.
	if err := finderClipboardWrite(snippet); err == nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "Copied snippet for %s to clipboard.\n", sel.Item.CallID)
	}

	// Run surgical TypeScript sync into fused/generated/index.d.ts when --sync was requested.
	if opts.syncTypes {
		typesOut, _, err := finalModel.syncHandler(sel.Item, detail, finalModel.syncedDescriptors)
		// Surface atomic type write failures directly to the caller.
		if err != nil {
			return err
		}
		recordAppliedChange(cmd.Context(), cmd.CommandPath(), "catalog_types")
		fmt.Fprintf(cmd.ErrOrStderr(), "Synced %s to %s.\n", sel.Item.CallID, typesOut)
	}
	return nil
}

// sanitizeTerminalText removes ANSI/OSC escape sequences and raw control runes from untrusted provider strings.
func sanitizeTerminalText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		// Strip ESC-initiated CSI (`ESC [`) and OSC (`ESC ]`) terminal control sequences.
		if s[i] == 0x1b {
			i = skipANSISequence(s, i)
			continue
		}
		r := rune(s[i])
		// Collapse ASCII newlines and tabs into single spaces for clean single-line TUI layout.
		if r == '\n' || r == '\r' || r == '\t' {
			b.WriteByte(' ')
			i++
			continue
		}
		// Decode multi-byte UTF-8 runes directly while dropping non-printable control characters.
		if s[i] < 0x80 {
			// Skip remaining ASCII control bytes (0x00-0x1f, 0x7f).
			if s[i] >= 0x20 && s[i] != 0x7f {
				b.WriteByte(s[i])
			}
			i++
			continue
		}
		rn, size := utf8.DecodeRuneInString(s[i:])
		// Drop Unicode control characters and malformed UTF-8 replacement bytes safely.
		if rn != utf8.RuneError && !unicode.IsControl(rn) {
			b.WriteRune(rn)
		}
		i += size
	}
	return strings.TrimSpace(strings.Join(strings.Fields(b.String()), " "))
}

// skipANSISequence advances past one ESC-prefixed CSI/OSC/single-byte escape sequence starting at start.
func skipANSISequence(s string, start int) int {
	// Guard against trailing ESC at end of string.
	if start+1 >= len(s) {
		return len(s)
	}
	// CSI sequence: ESC [ ... final byte 0x40..0x7E.
	if s[start+1] == '[' {
		for i := start + 2; i < len(s); i++ {
			// Standard CSI terminator byte ends the escape sequence.
			if s[i] >= 0x40 && s[i] <= 0x7e {
				return i + 1
			}
		}
		return len(s)
	}
	// OSC sequence: ESC ] ... terminated by BEL (0x07) or ST (`ESC \`).
	if s[start+1] == ']' {
		for i := start + 2; i < len(s); i++ {
			// BEL terminates OSC sequences.
			if s[i] == 0x07 {
				return i + 1
			}
			// ESC \ (String Terminator) terminates OSC sequences.
			if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
				return i + 2
			}
		}
		return len(s)
	}
	return start + 2
}

// truncateDisplayText bounds a single-line string cleanly with an ellipsis when it exceeds maxWidth display columns.
func truncateDisplayText(s string, maxWidth int) string {
	// Guard against degenerate zero or negative display widths.
	if maxWidth <= 0 {
		return ""
	}
	// Return unmodified text when already within terminal column bounds.
	if lipgloss.Width(s) <= maxWidth {
		return s
	}
	// Emit exact leading rune when width is too narrow for an ellipsis suffix.
	if maxWidth <= 1 {
		for _, r := range s {
			// Accept the leading rune only when it fits within the single-column cap.
			if lipgloss.Width(string(r)) <= maxWidth {
				return string(r)
			}
			return ""
		}
		return ""
	}
	var b strings.Builder
	used := 0
	limit := maxWidth - 1
	for _, r := range s {
		rw := lipgloss.Width(string(r))
		// Stop before appending a rune that would overflow the pre-ellipsis column budget.
		if used+rw > limit {
			break
		}
		b.WriteRune(r)
		used += rw
	}
	return b.String() + "…"
}
