package signals

import (
	"regexp"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

// ToolCallRow is populated from a JOIN of tool_calls + messages.
type ToolCallRow struct {
	ContentOutcome      ToolOutcome
	ToolName            string
	Category            string // "Bash", "Edit", "Write", "Read", "Search"
	InputJSON           string
	FilePath            string // Normalized archive path, including raw patch inputs.
	ResultContent       string
	MessageOrdinal      int
	CallIndex           int
	ToolUseID           string
	SourceSubtype       string
	ResultContentLength int
	EventStatus         string // Provider status; empty when no status was retained.
	// ResultContentUnknown is set by ingestion for image-only or staged evidence.
	// Callers constructing rows directly must also set it for non-text results.
	ResultContentUnknown bool
	// ContentFailure is a pre-computed content-heuristic verdict used by
	// streaming writers whose rows carry placeholder result content (the
	// real summary lives in staging). When the last event carries no
	// status, IsFailure prefers this verdict over re-scanning
	// ResultContent. Legacy rows leave it false and fall through to the
	// content scan as before.
	ContentFailure bool
	// ContentFailureKnown also represents a precomputed negative verdict.
	// Set only after the row's category and result content are final.
	ContentFailureKnown bool
}

// ToolHealthSignals holds computed health metrics for a session's
// tool calls.
type ToolHealthSignals struct {
	FailureSignalCount    int
	RetryCount            int
	EditChurnCount        int
	ConsecutiveFailureMax int
}

var (
	codexShellExitRe = regexp.MustCompile(`\AExit code: (-?\d+)\nWall time: `)
	codexExitRe      = regexp.MustCompile(
		`\A(?:Chunk ID: [^\n]*\n)?(?:Wall time: [^\n]*\n)?Process exited with code (-?\d+)(?:\n|$)`,
	)
	goRoutineRe  = regexp.MustCompile(`goroutine \d+`)
	exitStatusRe = regexp.MustCompile(
		`exit (?:status|code) ([1-9]\d*)`,
	)
)

// ComputeToolHealth computes health signals from an ordered slice
// of tool call rows. Pure computation, no DB access.
func ComputeToolHealth(calls []ToolCallRow) ToolHealthSignals {
	var s ToolHealthSignals

	s.FailureSignalCount, s.ConsecutiveFailureMax = countFailures(ProviderCalls(calls))
	s.FailureSignalCount += nestedCommandFailures(calls)
	s.RetryCount = countRetries(calls)
	s.EditChurnCount = countEditChurn(calls)

	return s
}

func nestedCommandFailures(calls []ToolCallRow) int {
	// Codex reports nested failures separately. Successful commands are
	// absent from this stream, so it cannot establish a streak or retry.
	count := 0
	for _, call := range calls {
		if call.SourceSubtype == parser.SourceSubtypeCodexCommandFailure {
			count++
		}
	}
	return count
}

// IsFailure returns true when a tool call represents a failure,
// either by event status, by a pre-computed content verdict, or
// by content heuristics.
func IsFailure(c ToolCallRow) bool {
	if c.EventStatus != "" {
		return c.EventStatus == "errored" ||
			c.EventStatus == "cancelled" || c.EventStatus == "error" || c.EventStatus == "denied"
	}
	if c.ContentFailureKnown || c.ContentFailure {
		return c.ContentFailure
	}
	return isContentFailure(c.Category, c.ToolName, c.ResultContent)
}

func isContentFailure(category, toolName, content string) bool {
	switch category {
	case "Bash":
		return isBashFailure(toolName, content)
	case "Edit", "Write":
		return strings.HasPrefix(content, "FAILED")
	default:
		return false
	}
}

func isBashFailure(toolName, content string) bool {
	switch toolName {
	case "shell_command", "shell":
		if match := codexShellExitRe.FindStringSubmatch(content); match != nil {
			return match[1] != "0"
		}
	case "exec_command", "write_stdin":
		if match := codexExitRe.FindStringSubmatch(content); match != nil {
			return match[1] != "0"
		}
	}
	if strings.Contains(content, "command not found") {
		return true
	}
	if strings.Contains(content, "Permission denied") {
		return true
	}
	if strings.Contains(
		content,
		"Traceback (most recent call last)",
	) {
		return true
	}
	if goRoutineRe.MatchString(content) {
		return true
	}
	if hasJSStackTrace(content) {
		return true
	}
	if exitStatusRe.MatchString(content) {
		return hasErrorCompanion(content)
	}
	return false
}

// hasJSStackTrace returns true when content has 3+ consecutive
// lines starting with "  at ".
func hasJSStackTrace(content string) bool {
	consecutive := 0
	for line := range strings.SplitSeq(content, "\n") {
		if strings.HasPrefix(line, "  at ") {
			consecutive++
			if consecutive >= 3 {
				return true
			}
		} else {
			consecutive = 0
		}
	}
	return false
}

// hasErrorCompanion checks for error indicators that elevate a
// non-zero exit code into a real failure.
func hasErrorCompanion(content string) bool {
	companions := []string{
		"command not found",
		"No such file",
		"Permission denied",
		"fatal:",
		"panic:",
	}
	for _, c := range companions {
		if strings.Contains(content, c) {
			return true
		}
	}
	// Stack trace patterns also count as companions.
	if strings.Contains(
		content,
		"Traceback (most recent call last)",
	) {
		return true
	}
	if goRoutineRe.MatchString(content) {
		return true
	}
	return hasJSStackTrace(content)
}

func countFailures(
	calls []ToolCallRow,
) (failures, maxStreak int) {
	streak := 0
	for _, c := range calls {
		if IsFailure(c) {
			failures++
			streak++
			if streak > maxStreak {
				maxStreak = streak
			}
		} else {
			streak = 0
		}
	}
	return failures, maxStreak
}

// retryRunMinLen is the shortest run of identical consecutive calls
// that counts as retrying.
const retryRunMinLen = 3

// ToolRun is one maximal run of consecutive calls with the same
// ToolName and byte-identical, non-empty InputJSON, at least
// retryRunMinLen long. First and Last are the run's outermost calls.
type ToolRun struct {
	ToolName    string
	Count       int
	First, Last CallPos
}

// RetryRuns returns every maximal retry run in call order. It is the
// per-occurrence form of countRetries: countRetries == Σ(Count-1).
func RetryRuns(calls []ToolCallRow) []ToolRun {
	runs, calls := []ToolRun(nil), ProviderCalls(calls)
	start := 0
	for i := 1; i <= len(calls); i++ {
		if i < len(calls) && sameRetryInput(calls[i-1], calls[i]) {
			continue
		}
		if n := i - start; n >= retryRunMinLen {
			runs = append(runs, ToolRun{
				ToolName: calls[start].ToolName,
				Count:    n,
				First:    toolCallPos(calls[start]),
				Last:     toolCallPos(calls[i-1]),
			})
		}
		start = i
	}
	return runs
}

// ProviderCalls drops Codex patch rows and nested command failures, which sit between calls
// without being model tool calls and must not break failure streaks, retry
// runs, or tool sequences. Edit churn still reads every row.
// Full and incremental parses attach results to the first and last paths,
// respectively. Cloud can report a result on every numbered path.
func ProviderCalls(calls []ToolCallRow) []ToolCallRow {
	provider := make([]ToolCallRow, 0, len(calls))
	var previousPatch string
	for _, call := range calls {
		if parser.IsCodexDerivedToolEvent(call.SourceSubtype) {
			continue
		}
		id := PatchID(call.ToolName, call.ToolUseID)
		if id != "" && id == previousPatch && provider[len(provider)-1].MessageOrdinal == call.MessageOrdinal {
			mergePatchRow(&provider[len(provider)-1], call)
			continue
		}
		provider = append(provider, call)
		previousPatch = id
	}
	return provider
}

var patchPathSuffix = regexp.MustCompile(`#[0-9]+$`)

// PatchID strips a patch path suffix and returns an empty ID for other tools.
func PatchID(name, id string) string {
	if name == "patch" {
		return id
	}
	if name != "apply_patch" {
		return ""
	}
	return patchPathSuffix.ReplaceAllString(id, "")
}

type patchKey struct {
	message int64
	id      string
}

// SeenPatches tracks file rows already counted for a provider call.
type SeenPatches map[patchKey]bool

func (seen SeenPatches) Duplicate(message int64, name, id string) bool {
	patch := PatchID(name, id)
	if patch == "" {
		return false
	}
	key := patchKey{message, patch}
	if seen[key] {
		return true
	}
	seen[key] = true
	return false
}

// mergePatchRow folds another file's row into its patch call. The row with
// the result wins; InputJSON joins each distinct input so retries compare
// the whole patch.
func mergePatchRow(kept *ToolCallRow, row ToolCallRow) {
	input := kept.InputJSON
	if !strings.Contains("\n"+input+"\n", "\n"+row.InputJSON+"\n") {
		input += "\n" + row.InputJSON
	}
	if (kept.EventStatus == "" && kept.ResultContent == "") || IsFailure(row) {
		*kept = row
	}
	kept.InputJSON = input
}

// sameRetryInput reports whether b repeats a. A call without retained
// input, such as one stored under archive_content = "transcripts", cannot
// be shown to repeat another call.
func sameRetryInput(a, b ToolCallRow) bool {
	return b.InputJSON != "" &&
		a.ToolName == b.ToolName && a.InputJSON == b.InputJSON
}

// countRetries counts retried calls: each run of 3+ consecutive calls
// with the same ToolName AND identical InputJSON adds (count - 1).
func countRetries(calls []ToolCallRow) int {
	total := 0
	for _, r := range RetryRuns(calls) {
		total += r.Count - 1
	}
	return total
}

func toolCallPos(c ToolCallRow) CallPos {
	return CallPos{MessageOrdinal: c.MessageOrdinal, CallIndex: c.CallIndex}
}

const (
	editChurnWindow  = 3
	editChurnMaxSpan = 10
)

// EditChurn is one churned file: FilePath is the raw file_path from
// the tool input. Count and First/Last describe the file's first
// churn cluster (see churnCluster).
type EditChurn struct {
	FilePath    string
	Count       int
	First, Last CallPos
}

// EditChurnFiles returns one entry per churned file, in the order the
// files were first edited. It is the per-occurrence form of
// countEditChurn: countEditChurn == len(EditChurnFiles).
func EditChurnFiles(calls []ToolCallRow) []EditChurn {
	type fileEdits struct {
		ords []int
		pos  []CallPos
	}
	var order []string
	byFile := map[string]fileEdits{}
	for _, c := range calls {
		if c.Category != "Edit" && c.Category != "Write" {
			continue
		}
		path := c.filePath()
		if path == "" {
			continue
		}
		fe, ok := byFile[path]
		if !ok {
			order = append(order, path)
		}
		fe.ords = append(fe.ords, c.MessageOrdinal)
		fe.pos = append(fe.pos, toolCallPos(c))
		byFile[path] = fe
	}
	var out []EditChurn
	for _, path := range order {
		fe := byFile[path]
		start, end, ok := churnCluster(
			fe.ords, editChurnWindow, editChurnMaxSpan,
		)
		if !ok {
			continue
		}
		out = append(out, EditChurn{
			FilePath: path,
			Count:    end - start + 1,
			First:    fe.pos[start],
			Last:     fe.pos[end],
		})
	}
	return out
}

// countEditChurn counts churn events for Edit/Write calls.
// One churn event = 3+ edits to the same file within a 10-ordinal
// span.
func countEditChurn(calls []ToolCallRow) int {
	return len(EditChurnFiles(calls))
}

// churnCluster finds the first contiguous window of windowSize edits
// that hasChurnWindow accepts, then extends it over the following
// edits while the whole cluster still spans fewer than maxSpan
// ordinals. ok is true exactly when hasChurnWindow is.
func churnCluster(
	ordinals []int, windowSize, maxSpan int,
) (start, end int, ok bool) {
	n := len(ordinals)
	for i := 0; i <= n-windowSize; i++ {
		lo, hi := ordinals[i], ordinals[i]
		for j := i + 1; j < i+windowSize; j++ {
			lo, hi = min(lo, ordinals[j]), max(hi, ordinals[j])
		}
		if hi-lo >= maxSpan {
			continue
		}
		end := i + windowSize - 1
		for end+1 < n {
			nlo := min(lo, ordinals[end+1])
			nhi := max(hi, ordinals[end+1])
			if nhi-nlo >= maxSpan {
				break
			}
			lo, hi, end = nlo, nhi, end+1
		}
		return i, end, true
	}
	return 0, 0, false
}

func (c ToolCallRow) filePath() string {
	if c.FilePath != "" {
		return c.FilePath
	}
	return parser.ResolveFilePathFromJSON(c.InputJSON)
}

// hasChurnWindow checks whether any sliding window of size
// windowSize in the ordinals slice fits within maxSpan ordinals.
// Ordinals need not be sorted -- we check all combinations.
func hasChurnWindow(
	ordinals []int, windowSize, maxSpan int,
) bool {
	n := len(ordinals)
	if n < windowSize {
		return false
	}
	// Check every contiguous window of windowSize in the
	// ordinals slice (already in insertion order).
	for i := 0; i <= n-windowSize; i++ {
		lo, hi := ordinals[i], ordinals[i]
		for j := i + 1; j < i+windowSize; j++ {
			if ordinals[j] < lo {
				lo = ordinals[j]
			}
			if ordinals[j] > hi {
				hi = ordinals[j]
			}
		}
		if hi-lo < maxSpan {
			return true
		}
	}
	return false
}
