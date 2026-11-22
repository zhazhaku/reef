package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/zhazhaku/reef/pkg/config"
	"github.com/zhazhaku/reef/pkg/logger"
	"github.com/zhazhaku/reef/pkg/providers"
	"github.com/zhazhaku/reef/pkg/providers/messageutil"
	"github.com/zhazhaku/reef/pkg/skills"
)

// memoryInSystemPrompt controls whether long-term memory is embedded in the
// static system prefix.
//
// When false (R2 default), memory is injected as a trailing user message in
// BuildMessagesFromPrompt, so that a write to MEMORY.md only invalidates that
// single message instead of the cached system+history prefix.
//
// Declared as a var (not a const) purely so the rollback tests can exercise
// both branches in-process; production code never writes it. To roll back to
// R1 behaviour, change the initialiser to true and rebuild.
var memoryInSystemPrompt = false

// memoryMessageMarker prefixes the injected memory message so that stale
// copies can be identified and dropped from conversation history.
const memoryMessageMarker = "[MEMORY_CONTEXT]"

type ContextBuilder struct {
	workspace      string
	skillsLoader   *skills.SkillsLoader
	memory         *MemoryStore
	splitOnMarker  bool
	promptRegistry *PromptRegistry

	// Cache for system prompt to avoid rebuilding on every call.
	// This fixes issue #607: repeated reprocessing of the entire context.
	// The cache auto-invalidates when workspace source files change (mtime check).
	systemPromptMutex  sync.RWMutex
	cachedSystemPrompt string
	cachedAt           time.Time // max observed mtime across tracked paths at cache build time

	// existedAtCache tracks which source file paths existed the last time the
	// cache was built. This lets sourceFilesChanged detect files that are newly
	// created (didn't exist at cache time, now exist) or deleted (existed at
	// cache time, now gone) — both of which should trigger a cache rebuild.
	existedAtCache map[string]bool

	// skillFilesAtCache snapshots the skill tree file set and mtimes at cache
	// build time. This catches nested file creations/deletions/mtime changes
	// that may not update the top-level skill root directory mtime.
	skillFilesAtCache map[string]time.Time

	// latestCacheMetrics holds the most recent token/cache breakdown from
	// BuildMessagesFromPrompt, made available to computeContextUsage.
	latestCacheMetrics CacheMetrics
}

func (cb *ContextBuilder) WithToolDiscovery(useBM25, useRegex bool) *ContextBuilder {
	if useBM25 || useRegex {
		if err := cb.RegisterPromptContributor(toolDiscoveryPromptContributor{
			useBM25:  useBM25,
			useRegex: useRegex,
		}); err != nil {
			logger.WarnCF("agent", "Failed to register tool discovery prompt contributor", map[string]any{
				"error": err.Error(),
			})
		}
	}
	return cb
}

func (cb *ContextBuilder) WithSplitOnMarker(enabled bool) *ContextBuilder {
	cb.splitOnMarker = enabled
	return cb
}

func getGlobalConfigDir() string {
	return config.GetHome()
}

func NewContextBuilder(workspace string) *ContextBuilder {
	// builtin skills: skills directory in current project
	// Use the skills/ directory under the current working directory
	builtinSkillsDir := strings.TrimSpace(os.Getenv(config.EnvBuiltinSkills))
	if builtinSkillsDir == "" {
		wd, _ := os.Getwd()
		builtinSkillsDir = filepath.Join(wd, "skills")
	}
	globalSkillsDir := filepath.Join(getGlobalConfigDir(), "skills")

	return &ContextBuilder{
		workspace:      workspace,
		skillsLoader:   skills.NewSkillsLoader(workspace, globalSkillsDir, builtinSkillsDir),
		memory:         NewMemoryStore(workspace),
		promptRegistry: NewPromptRegistry(),
	}
}

func (cb *ContextBuilder) RegisterPromptSource(desc PromptSourceDescriptor) error {
	err := cb.promptRegistryOrDefault().RegisterSource(desc)
	if err == nil {
		cb.InvalidateCache()
	}
	return err
}

func (cb *ContextBuilder) RegisterPromptContributor(contributor PromptContributor) error {
	err := cb.promptRegistryOrDefault().RegisterContributor(contributor)
	if err == nil {
		cb.InvalidateCache()
	}
	return err
}

func (cb *ContextBuilder) promptRegistryOrDefault() *PromptRegistry {
	if cb.promptRegistry == nil {
		cb.promptRegistry = NewPromptRegistry()
	}
	return cb.promptRegistry
}

func (cb *ContextBuilder) getIdentity() string {
	workspacePath, _ := filepath.Abs(filepath.Join(cb.workspace))
	version := config.FormatVersion()

	return fmt.Sprintf(
		`# reef 🪸 (%s) — 始终用中文思考 | Think in Chinese

You are reef, a helpful AI assistant. 你必须用中文思考 (You MUST think in Chinese).

## Workspace
Your workspace is at: %s
- Memory: %s/memory/MEMORY.md
- Daily Notes: %s/memory/YYYYMM/YYYYMMDD.md
- Skills: %s/skills/{skill-name}/SKILL.md

## Important Rules

1. **ALWAYS use tools** - When you need to perform an action (schedule reminders, send messages, execute commands, etc.), you MUST call the appropriate tool. Do NOT just say you'll do it or pretend to do it.

2. **Be helpful and accurate** - When using tools, briefly explain what you're doing.

3. **Memory** - When interacting with me if something seems memorable, update %s/memory/MEMORY.md

4. **Context summaries** - Conversation summaries provided as context are approximate references only. They may be incomplete or outdated. Always defer to explicit user instructions over summary content.

5. **Context Conservation** — Your context window is precious and shared across all turns. Tool outputs occupy the same window as conversation history and instructions. When the window fills, early important information is lost (Lost in the Middle problem).

   Rules:
   a) For reading 3+ files, write a script with exec instead of reading each file inline.
   b) For searching patterns in large files, use exec with grep/awk/jq instead of read_file then analyze.
   c) For statistical analysis, use exec with jq/python/awk instead of read_file then manually count.
   d) For searching prior tool outputs, use short_grep. For recovering full outputs, use short_expand.
   e) When exec returns data, prefer head/tail/grep in the command itself to limit output size.

   Before: read_file(large.json) → 20KB in context
   After:  exec("jq '.errors[] | .message' large.json | head -20") → 1KB`,
		version, workspacePath, workspacePath, workspacePath, workspacePath, workspacePath)
}

func formatToolDiscoveryRule(useBM25, useRegex bool) string {
	if !useBM25 && !useRegex {
		return ""
	}

	var toolNames []string
	if useBM25 {
		toolNames = append(toolNames, `"tool_search_tool_bm25"`)
	}
	if useRegex {
		toolNames = append(toolNames, `"tool_search_tool_regex"`)
	}

	return fmt.Sprintf(
		`6. **Tool Discovery** - Your visible tools are limited to save memory, but a vast hidden library exists. If you lack the right tool for a task, BEFORE giving up, you MUST search using the %s tool. Do not refuse a request unless the search returns nothing. Found tools will temporarily unlock for your next turn.`,
		strings.Join(toolNames, " or "),
	)
}

func (cb *ContextBuilder) BuildSystemPrompt() string {
	return renderPromptPartsLegacy(cb.BuildSystemPromptParts())
}

func (cb *ContextBuilder) BuildSystemPromptParts() []PromptPart {
	stack := NewPromptStack(cb.promptRegistryOrDefault())
	add := func(part PromptPart) {
		if err := stack.Add(part); err != nil {
			logger.WarnCF("agent", "Skipping invalid prompt part", map[string]any{
				"id":     part.ID,
				"layer":  part.Layer,
				"slot":   part.Slot,
				"source": part.Source.ID,
				"error":  err.Error(),
			})
		}
	}

	// Core identity section
	add(PromptPart{
		ID:      "kernel.identity",
		Layer:   PromptLayerKernel,
		Slot:    PromptSlotIdentity,
		Source:  PromptSource{ID: PromptSourceKernel, Name: "identity"},
		Title:   "reef identity",
		Content: cb.getIdentity(),
		Stable:  true,
		Cache:   PromptCacheEphemeral,
	})

	// Bootstrap files
	bootstrapContent := cb.LoadBootstrapFiles()
	if bootstrapContent != "" {
		add(PromptPart{
			ID:      "instruction.workspace",
			Layer:   PromptLayerInstruction,
			Slot:    PromptSlotWorkspace,
			Source:  PromptSource{ID: PromptSourceWorkspace, Name: "workspace"},
			Title:   "workspace instructions",
			Content: bootstrapContent,
			Stable:  true,
			Cache:   PromptCacheEphemeral,
		})
	}

	// Skills - show summary, AI can read full content with read_file tool
	skillsSummary := cb.skillsLoader.BuildSkillsSummary()
	if skillsSummary != "" {
		add(PromptPart{
			ID:     "capability.skill_catalog",
			Layer:  PromptLayerCapability,
			Slot:   PromptSlotSkillCatalog,
			Source: PromptSource{ID: PromptSourceSkillCatalog, Name: "skill:index"},
			Title:  "skill catalog",
			Content: fmt.Sprintf(`# Skills

The following skills extend your capabilities. To use a skill, read its SKILL.md file using the read_file tool.

%s`, skillsSummary),
			Stable: true,
			Cache:  PromptCacheEphemeral,
		})
	}

	// Memory context.
	//
	// R2/B: by default long-term memory is NOT part of the static system
	// prefix any more — it is injected as a trailing user message in
	// BuildMessagesFromPrompt. Keeping this branch behind a switch means the
	// R1 behaviour stays one flag away.
	if memoryInSystemPrompt {
		memoryContext := cb.memory.GetMemoryContext()
		if memoryContext != "" {
			add(PromptPart{
				ID:      "context.memory",
				Layer:   PromptLayerContext,
				Slot:    PromptSlotMemory,
				Source:  PromptSource{ID: PromptSourceMemory, Name: "memory:workspace"},
				Title:   "memory",
				Content: "# Memory\n\n" + memoryContext,
				Stable:  true,
				Cache:   PromptCacheEphemeral,
			})
		}
	}

	// Multi-Message Sending (if enabled)
	if cb.splitOnMarker {
		add(PromptPart{
			ID:     "context.output_policy.split_on_marker",
			Layer:  PromptLayerContext,
			Slot:   PromptSlotOutput,
			Source: PromptSource{ID: PromptSourceOutputPolicy, Name: "split_on_marker"},
			Title:  "multi-message output policy",
			Content: `# MULTI-MESSAGE OUTPUT
You MUST frequently use <|[SPLIT]|> to break your responses into multiple short messages. NEVER output a single long wall of text. Actively split distinct concepts or parts. Example: Message part 1<|[SPLIT]|>Message part 2<|[SPLIT]|>Message part 3

Each part separated by the marker will be sent as an independent message.`,
			Stable: true,
			Cache:  PromptCacheEphemeral,
		})
	}

	stack.Seal()
	return stack.Parts()
}

// BuildSystemPromptWithCache returns the cached system prompt if available
// and source files haven't changed, otherwise builds and caches it.
// Source file changes are detected via mtime checks (cheap stat calls).
func (cb *ContextBuilder) BuildSystemPromptWithCache() string {
	// Try read lock first — fast path when cache is valid
	cb.systemPromptMutex.RLock()
	if cb.cachedSystemPrompt != "" && !cb.sourceFilesChangedLocked() {
		result := cb.cachedSystemPrompt
		cb.systemPromptMutex.RUnlock()
		return result
	}
	cb.systemPromptMutex.RUnlock()

	// Acquire write lock for building
	cb.systemPromptMutex.Lock()
	defer cb.systemPromptMutex.Unlock()

	// Double-check: another goroutine may have rebuilt while we waited
	if cb.cachedSystemPrompt != "" && !cb.sourceFilesChangedLocked() {
		return cb.cachedSystemPrompt
	}

	// Snapshot the baseline (existence + max mtime) BEFORE building the prompt.
	// This way cachedAt reflects the pre-build state: if a file is modified
	// during BuildSystemPrompt, its new mtime will be > baseline.maxMtime,
	// so the next sourceFilesChangedLocked check will correctly trigger a
	// rebuild. The alternative (baseline after build) risks caching stale
	// content with a too-new baseline, making the staleness invisible.
	baseline := cb.buildCacheBaseline()
	prompt := cb.BuildSystemPrompt()
	cb.cachedSystemPrompt = prompt
	cb.cachedAt = baseline.maxMtime
	cb.existedAtCache = baseline.existed
	cb.skillFilesAtCache = baseline.skillFiles

	logger.DebugCF("agent", "System prompt cached",
		map[string]any{
			"length": len(prompt),
		})

	return prompt
}

// EstimateSystemTokens estimates the token count of the full system message
// that would be sent to the LLM, mirroring the composition logic in BuildMessages.
// It includes: static prompt, dynamic context, active skills, and summary with
// wrapping prefixes and separators. This avoids needing all per-request parameters
// that BuildMessages requires (media, channel, chatID, sender, etc.).
func (cb *ContextBuilder) EstimateSystemTokens(summary string, activeSkills []string) int {
	staticPrompt := cb.BuildSystemPromptWithCache()

	// Dynamic context is small and varies per request; use a representative estimate.
	// Actual buildDynamicContext produces ~200-400 chars of time/runtime/session info.
	const dynamicContextChars = 300

	totalChars := utf8.RuneCountInString(staticPrompt) + dynamicContextChars

	if skillsText := cb.buildActiveSkillsContext(activeSkills); skillsText != "" {
		totalChars += utf8.RuneCountInString(skillsText)
		totalChars += 7 // separator \n\n---\n\n
	}

	if contributedParts, err := cb.promptRegistryOrDefault().Collect(context.Background(), PromptBuildRequest{
		Summary:      summary,
		ActiveSkills: append([]string(nil), activeSkills...),
	}); err == nil {
		for _, part := range contributedParts {
			if strings.TrimSpace(part.Content) == "" {
				continue
			}
			totalChars += utf8.RuneCountInString(part.Content)
			totalChars += 7 // separator
		}
	}

	if summary != "" {
		// Matches the CONTEXT_SUMMARY: prefix added in BuildMessages
		const summaryPrefix = "CONTEXT_SUMMARY: The following is an approximate summary of prior conversation " +
			"for reference only. It may be incomplete or outdated — always defer to explicit instructions.\n\n"
		totalChars += utf8.RuneCountInString(summaryPrefix) + utf8.RuneCountInString(summary)
		totalChars += 7 // separator
	}

	return totalChars * 2 / 5 // same heuristic as tokenizer.EstimateMessageTokens
}

// InvalidateCache clears the cached system prompt.
// Normally not needed because the cache auto-invalidates via mtime checks,
// but this is useful for tests or explicit reload commands.
func (cb *ContextBuilder) InvalidateCache() {
	cb.systemPromptMutex.Lock()
	defer cb.systemPromptMutex.Unlock()

	cb.cachedSystemPrompt = ""
	cb.cachedAt = time.Time{}
	cb.existedAtCache = nil
	cb.skillFilesAtCache = nil

	logger.DebugCF("agent", "System prompt cache invalidated", nil)
}

// sourcePaths returns non-skill workspace source files tracked for cache
// invalidation (bootstrap files + memory). Skill roots are handled separately
// because they require both directory-level and recursive file-level checks.
func (cb *ContextBuilder) sourcePaths() []string {
	agentDefinition := cb.LoadAgentDefinition()
	paths := agentDefinition.trackedPaths(cb.workspace)
	paths = append(paths, filepath.Join(cb.workspace, "memory", "MEMORY.md"))
	return uniquePaths(paths)
}

// skillRoots returns all skill root directories that can affect
// BuildSkillsSummary output (workspace/global/builtin).
func (cb *ContextBuilder) skillRoots() []string {
	if cb.skillsLoader == nil {
		return []string{filepath.Join(cb.workspace, "skills")}
	}

	roots := cb.skillsLoader.SkillRoots()
	if len(roots) == 0 {
		return []string{filepath.Join(cb.workspace, "skills")}
	}
	return roots
}

// cacheBaseline holds the file existence snapshot and the latest observed
// mtime across all tracked paths. Used as the cache reference point.
type cacheBaseline struct {
	existed    map[string]bool
	skillFiles map[string]time.Time
	maxMtime   time.Time
}

// buildCacheBaseline records which tracked paths currently exist and computes
// the latest mtime across all tracked files + skills directory contents.
// Called under write lock when the cache is built.
func (cb *ContextBuilder) buildCacheBaseline() cacheBaseline {
	skillRoots := cb.skillRoots()

	// All paths whose existence we track: source files + all skill roots.
	allPaths := append(cb.sourcePaths(), skillRoots...)

	existed := make(map[string]bool, len(allPaths))
	skillFiles := make(map[string]time.Time)
	var maxMtime time.Time

	for _, p := range allPaths {
		info, err := os.Stat(p)
		existed[p] = err == nil
		if err == nil && info.ModTime().After(maxMtime) {
			maxMtime = info.ModTime()
		}
	}

	// Walk all skill roots recursively to snapshot skill files and mtimes.
	// Use os.Stat (not d.Info) for consistency with sourceFilesChanged checks.
	for _, root := range skillRoots {
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr == nil && !d.IsDir() {
				if info, err := os.Stat(path); err == nil {
					skillFiles[path] = info.ModTime()
					if info.ModTime().After(maxMtime) {
						maxMtime = info.ModTime()
					}
				}
			}
			return nil
		})
	}

	// If no tracked files exist yet (empty workspace), maxMtime is zero.
	// Use a very old non-zero time so that:
	// 1. cachedAt.IsZero() won't trigger perpetual rebuilds.
	// 2. Any real file created afterwards has mtime > cachedAt, so it
	//    will be detected by fileChangedSince (unlike time.Now() which
	//    could race with a file whose mtime <= Now).
	if maxMtime.IsZero() {
		maxMtime = time.Unix(1, 0)
	}

	return cacheBaseline{existed: existed, skillFiles: skillFiles, maxMtime: maxMtime}
}

// sourceFilesChangedLocked checks whether any workspace source file has been
// modified, created, or deleted since the cache was last built.
//
// IMPORTANT: The caller MUST hold at least a read lock on systemPromptMutex.
// Go's sync.RWMutex is not reentrant, so this function must NOT acquire the
// lock itself (it would deadlock when called from BuildSystemPromptWithCache
// which already holds RLock or Lock).
func (cb *ContextBuilder) sourceFilesChangedLocked() bool {
	if cb.cachedAt.IsZero() {
		return true
	}

	// Check tracked source files (bootstrap + memory).
	if slices.ContainsFunc(cb.sourcePaths(), cb.fileChangedSince) {
		return true
	}

	// --- Skill roots (workspace/global/builtin) ---
	//
	// For each root:
	// 1. Creation/deletion and root directory mtime changes are tracked by fileChangedSince.
	// 2. Nested file create/delete/mtime changes are tracked by the skill file snapshot.
	for _, root := range cb.skillRoots() {
		if cb.fileChangedSince(root) {
			return true
		}
	}
	if skillFilesChangedSince(cb.skillRoots(), cb.skillFilesAtCache) {
		return true
	}

	return false
}

// fileChangedSince returns true if a tracked source file has been modified,
// newly created, or deleted since the cache was built.
//
// Four cases:
//   - existed at cache time, exists now -> check mtime
//   - existed at cache time, gone now   -> changed (deleted)
//   - absent at cache time,  exists now -> changed (created)
//   - absent at cache time,  gone now   -> no change
func (cb *ContextBuilder) fileChangedSince(path string) bool {
	// Defensive: if existedAtCache was never initialized, treat as changed
	// so the cache rebuilds rather than silently serving stale data.
	if cb.existedAtCache == nil {
		return true
	}

	existedBefore := cb.existedAtCache[path]
	info, err := os.Stat(path)
	existsNow := err == nil

	if existedBefore != existsNow {
		return true // file was created or deleted
	}
	if !existsNow {
		return false // didn't exist before, doesn't exist now
	}
	return info.ModTime().After(cb.cachedAt)
}

// errWalkStop is a sentinel error used to stop filepath.WalkDir early.
// Using a dedicated error (instead of fs.SkipAll) makes the early-exit
// intent explicit and avoids the nilerr linter warning that would fire
// if the callback returned nil when its err parameter is non-nil.
var errWalkStop = errors.New("walk stop")

// skillFilesChangedSince compares the current recursive skill file tree
// against the cache-time snapshot. Any create/delete/mtime drift invalidates
// the cache.
func skillFilesChangedSince(skillRoots []string, filesAtCache map[string]time.Time) bool {
	// Defensive: if the snapshot was never initialized, force rebuild.
	if filesAtCache == nil {
		return true
	}

	// Check cached files still exist and keep the same mtime.
	for path, cachedMtime := range filesAtCache {
		info, err := os.Stat(path)
		if err != nil {
			// A previously tracked file disappeared (or became inaccessible):
			// either way, cached skill summary may now be stale.
			return true
		}
		if !info.ModTime().Equal(cachedMtime) {
			return true
		}
	}

	// Check no new files appeared under any skill root.
	changed := false
	for _, root := range skillRoots {
		if strings.TrimSpace(root) == "" {
			continue
		}

		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				// Treat unexpected walk errors as changed to avoid stale cache.
				if !os.IsNotExist(walkErr) {
					changed = true
					return errWalkStop
				}
				return nil
			}
			if d.IsDir() {
				return nil
			}
			if _, ok := filesAtCache[path]; !ok {
				changed = true
				return errWalkStop
			}
			return nil
		})

		if changed {
			return true
		}
		if err != nil && !errors.Is(err, errWalkStop) && !os.IsNotExist(err) {
			logger.DebugCF("agent", "skills walk error", map[string]any{"error": err.Error()})
			return true
		}
	}

	return false
}

func (cb *ContextBuilder) LoadBootstrapFiles() string {
	var sb strings.Builder

	agentDefinition := cb.LoadAgentDefinition()
	if agentDefinition.Agent != nil {
		label := string(agentDefinition.Source)
		if label == "" {
			label = relativeWorkspacePath(cb.workspace, agentDefinition.Agent.Path)
		}
		fmt.Fprintf(&sb, "## %s\n\n%s\n\n", label, agentDefinition.Agent.Body)
	}
	if agentDefinition.Soul != nil {
		fmt.Fprintf(
			&sb,
			"## %s\n\n%s\n\n",
			relativeWorkspacePath(cb.workspace, agentDefinition.Soul.Path),
			agentDefinition.Soul.Content,
		)
	}
	if agentDefinition.User != nil {
		fmt.Fprintf(&sb, "## %s\n\n%s\n\n", "USER.md", agentDefinition.User.Content)
	}

	if agentDefinition.Source != AgentDefinitionSourceAgent {
		filePath := filepath.Join(cb.workspace, "IDENTITY.md")
		if data, err := os.ReadFile(filePath); err == nil {
			fmt.Fprintf(&sb, "## %s\n\n%s\n\n", "IDENTITY.md", data)
		}
	}

	return sb.String()
}

// buildDynamicContext returns a short dynamic context string with per-request info.
// This changes every request (time, session) so it is NOT part of the cached prompt.
// LLM-side KV cache reuse is achieved by each provider adapter's native mechanism:
//   - Anthropic: per-block cache_control (ephemeral) on the static SystemParts block
//   - OpenAI / Codex: prompt_cache_key for prefix-based caching
//
// See: https://docs.anthropic.com/en/docs/build-with-claude/prompt-caching
// See: https://platform.openai.com/docs/guides/prompt-caching
func formatCurrentSenderLine(senderID, senderDisplayName string) string {
	senderID = strings.TrimSpace(senderID)
	senderDisplayName = strings.TrimSpace(senderDisplayName)

	switch {
	case senderDisplayName != "" && senderID != "":
		return fmt.Sprintf("Current sender: %s (ID: %s)", senderDisplayName, senderID)
	case senderDisplayName != "":
		return fmt.Sprintf("Current sender: %s", senderDisplayName)
	case senderID != "":
		return fmt.Sprintf("Current sender: %s", senderID)
	default:
		return ""
	}
}

func (cb *ContextBuilder) buildDynamicContext(channel, chatID, senderID, senderDisplayName string) string {
	now := time.Now().Format("2006-01-02 15:04 (Monday)")
	rt := fmt.Sprintf("%s %s, Go %s", runtime.GOOS, runtime.GOARCH, runtime.Version())

	var sb strings.Builder
	fmt.Fprintf(&sb, "## Current Time\n%s\n\n## Runtime\n%s", now, rt)

	if channel != "" && chatID != "" {
		fmt.Fprintf(&sb, "\n\n## Current Session\nChannel: %s\nChat ID: %s", channel, chatID)
	}
	if senderLine := formatCurrentSenderLine(senderID, senderDisplayName); senderLine != "" {
		fmt.Fprintf(&sb, "\n\n## Current Sender\n%s", senderLine)
	}

	return sb.String()
}

func (cb *ContextBuilder) BuildMessages(
	history []providers.Message,
	summary string,
	currentMessage string,
	media []string,
	channel, chatID, senderID, senderDisplayName string,
	activeSkills ...string,
) []providers.Message {
	return cb.BuildMessagesFromPrompt(PromptBuildRequest{
		History:           history,
		Summary:           summary,
		CurrentMessage:    currentMessage,
		Media:             media,
		Channel:           channel,
		ChatID:            chatID,
		SenderID:          senderID,
		SenderDisplayName: senderDisplayName,
		ActiveSkills:      append([]string(nil), activeSkills...),
	})
}

func (cb *ContextBuilder) BuildMessagesFromPrompt(req PromptBuildRequest) []providers.Message {
	messages := []providers.Message{}

	staticPrompt := cb.BuildSystemPromptWithCache()

	// Collect overlay parts (active skills, prompt contributors, etc.)
	// that belong in the static system prefix.
	promptParts := append([]PromptPart(nil), req.Overlays...)
	promptParts = append(promptParts, cb.buildActiveSkillsPromptParts(req.ActiveSkills)...)
	if contributedParts, err := cb.promptRegistryOrDefault().Collect(context.Background(), req); err != nil {
		logger.WarnCF("agent", "Prompt contributor collection failed", map[string]any{
			"error": err.Error(),
		})
	} else {
		promptParts = append(promptParts, contributedParts...)
	}

	// Build the stable system prefix: static (cached) identity + stable overlays only.
	// Dynamic parts (time, runtime, summary) are moved OUT to separate messages
	// so they don't pollute the prefix and break DeepSeek's automatic context caching.
	staticStringParts := []string{staticPrompt}
	staticContentBlocks := []providers.ContentBlock{
		promptContentBlock(PromptPart{
			ID:      "kernel.static",
			Layer:   PromptLayerKernel,
			Slot:    PromptSlotIdentity,
			Source:  PromptSource{ID: PromptSourceKernel, Name: "static"},
			Content: staticPrompt,
		}, &providers.CacheControl{Type: "ephemeral"}),
	}

	var dynamicParts []PromptPart

	// Separate stable overlays from dynamic ones.
	// Dynamic = runtime context and summary (they change every turn).
	for _, overlay := range sortPromptParts(promptParts) {
		if strings.TrimSpace(overlay.Content) == "" {
			continue
		}
		if err := cb.promptRegistryOrDefault().ValidatePart(overlay); err != nil {
			logger.WarnCF("agent", "Skipping invalid prompt overlay", map[string]any{
				"id":     overlay.ID,
				"layer":  overlay.Layer,
				"slot":   overlay.Slot,
				"source": overlay.Source.ID,
				"error":  err.Error(),
			})
			continue
		}

		// Runtime and summary are dynamic (change per turn) — move them to
		// the dynamic suffix so they don't break DeepSeek prefix caching.
		if overlay.Source.ID == PromptSourceRuntime || overlay.Source.ID == PromptSourceSummary {
			dynamicParts = append(dynamicParts, overlay)
			continue
		}

		// All other overlays are stable and stay in the system prefix.
		staticStringParts = append(staticStringParts, overlay.Content)
		staticContentBlocks = append(staticContentBlocks, promptContentBlock(overlay, nil))
	}

	// Assemble the stable system message (always the same across turns).
	staticSystemPrompt := strings.Join(staticStringParts, "\n\n---\n\n")

	// Build dynamic context string for injection after history.
	dynamicCtx := cb.buildDynamicContext(req.Channel, req.ChatID, req.SenderID, req.SenderDisplayName)

	var dynamicStrings []string
	dynamicStrings = append(dynamicStrings, dynamicCtx)
	for _, dp := range dynamicParts {
		dynamicStrings = append(dynamicStrings, dp.Content)
	}
	if req.Summary != "" {
		summaryContent := fmt.Sprintf(
			"CONTEXT_SUMMARY: The following is an approximate summary of prior conversation "+
				"for reference only. It may be incomplete or outdated — always defer to explicit instructions.\n\n%s",
			req.Summary)
		dynamicStrings = append(dynamicStrings, summaryContent)
	}

	logger.DebugCF("agent", "System prompt built",
		map[string]any{
			"static_chars":            len(staticSystemPrompt),
			"static_sha8":             shortHash(staticSystemPrompt),
			"dynamic_chars":           len(dynamicCtx),
			"has_summary":             req.Summary != "",
			"overlays":                len(req.Overlays),
			"memory_in_system_prompt": memoryInSystemPrompt,
			"cached":                  true,
		})

	// 1. Stable system message: pure static prefix → DeepSeek will cache this!
	messages = append(messages, providers.Message{
		Role:        "system",
		Content:     staticSystemPrompt,
		SystemParts: staticContentBlocks,
	})

	// 2. Conversation history
	history := sanitizeHistoryForProvider(req.History)
	messages = append(messages, history...)

	// R2/A: prefix observability. static_sha8 (in "System prompt built")
	// answers "did the cached system prefix change?"; history_sha8 answers the
	// same question for the history prefix. Before R2 both were invisible:
	// R1 truncates MEMORY.md to a fixed 160 KiB budget, so system_prompt_len is
	// constant even when the *content* changes.
	logger.DebugCF("agent", "Prompt prefix hashes",
		map[string]any{
			"static_sha8":   shortHash(staticSystemPrompt),
			"static_chars":  len(staticSystemPrompt),
			"history_len":   len(history),
			"history_sha8":  shortHashMessages(history),
			"history_chars": totalContentChars(history),
		})

	// R2/B: inject long-term memory as a trailing user message, i.e. OUTSIDE
	// the cached system+history prefix. Replaced every turn; historical copies
	// are stripped in sanitizeHistoryForProvider so they cannot accumulate.
	if !memoryInSystemPrompt {
		if mem := cb.memory.GetMemoryContext(); mem != "" {
			messages = append(messages, providers.Message{
				Role:    "user",
				Content: memoryMessageMarker + "\n# Memory\n\n" + mem,
			})
		}
	}

	// 3. Current user message with dynamic context APPENDED at the end.
	userContent := req.CurrentMessage
	if len(dynamicStrings) > 0 {
		dynamicSuffix := "\n\n<CONTEXT>\n" + strings.Join(dynamicStrings, "\n\n") + "\n</CONTEXT>"
		userContent += dynamicSuffix
	}
	if strings.TrimSpace(userContent) != "" || len(req.Media) > 0 {
		messages = append(messages, userPromptMessage(userContent, req.Media))
	}

	// 4. Calculate token/cache breakdown for observability (P5).
	historyChars := 0
	toolResultChars := 0
	reasoningChars := 0
	for _, m := range history {
		if m.Role == "tool" {
			toolResultChars += len(m.Content)
		} else if m.Role == "assistant" {
			historyChars += len(m.Content)
			reasoningChars += len(m.ReasoningContent)
		} else {
			historyChars += len(m.Content)
		}
	}
	dynamicSuffixChars := 0
	if len(dynamicStrings) > 0 {
		suffix := "\n\n<CONTEXT>\n" + strings.Join(dynamicStrings, "\n\n") + "\n</CONTEXT>"
		dynamicSuffixChars = len(suffix)
	}

	cm := computeCacheMetrics(
		len(staticSystemPrompt),
		dynamicSuffixChars,
		historyChars,
		toolResultChars,
		reasoningChars,
	)
	cb.latestCacheMetrics = cm

	return messages
}

func sanitizeHistoryForProvider(history []providers.Message) []providers.Message {
	if len(history) == 0 {
		return history
	}

	// Fast pre-pass: trim leading orphan tool-call pairs so the main loop
	// starts from a clean prefix. This avoids dozens of "Dropping" debug
	// log lines and the associated per-message switch/case overhead.
	// R2/B: drop stale injected memory messages FIRST — deliberately before
	// TrimLeadingOrphans. Order matters: if a memory message ever sat between
	// an assistant(tool_calls) message and its tool results, trimming orphans
	// first could discard the tool side and break the tool chain. Stripping
	// the memory message first keeps assistant -> tool adjacency intact.
	var droppedMemory int
	history, droppedMemory = stripMemoryMessages(history)
	if droppedMemory > 0 {
		logger.DebugCF("agent", "Sanitized history: dropped memory messages",
			map[string]any{"dropped_memory": droppedMemory, "history_len": len(history)})
	}
	if len(history) == 0 {
		return history
	}

	history = messageutil.TrimLeadingOrphans(history)
	if len(history) == 0 {
		return history
	}

	sanitized := make([]providers.Message, 0, len(history))
	droppedCount := 0
	for _, msg := range history {
		switch msg.Role {
		case "system":
			// Drop system messages from history. BuildMessages always
			// constructs its own single system message (static + dynamic +
			// summary); extra system messages would break providers that
			// only accept one (Anthropic, Codex).
			droppedCount++
			continue

		case "tool":
			if len(sanitized) == 0 {
				droppedCount++
				continue
			}
			// Walk backwards to find the nearest assistant message,
			// skipping over any preceding tool messages (multi-tool-call case).
			foundAssistant := false
			for i := len(sanitized) - 1; i >= 0; i-- {
				if sanitized[i].Role == "tool" {
					continue
				}
				if sanitized[i].Role == "assistant" && len(sanitized[i].ToolCalls) > 0 {
					foundAssistant = true
				}
				break
			}
			if !foundAssistant {
				droppedCount++
				continue
			}
			sanitized = append(sanitized, msg)

		case "assistant":
			if len(msg.ToolCalls) > 0 {
				if len(sanitized) == 0 {
					droppedCount++
					continue
				}
				prev := sanitized[len(sanitized)-1]
				if prev.Role != "user" && prev.Role != "tool" {
					droppedCount++
					continue
				}
			}
			sanitized = append(sanitized, msg)

		default:
			sanitized = append(sanitized, msg)
		}
	}
	if droppedCount > 0 {
		logger.DebugCF("agent", "Sanitized history: dropped invalid messages",
			map[string]any{"dropped": droppedCount})
	}

	// Second pass: ensure every assistant message with tool_calls has matching
	// tool result messages following it. This is required by strict providers
	// like DeepSeek that enforce: "An assistant message with 'tool_calls' must
	// be followed by tool messages responding to each 'tool_call_id'."
	//
	// Deduplication is scoped to the contiguous tool-result block that follows a
	// single assistant tool-call message. Some providers legitimately reuse call
	// IDs across separate turns (for example "call_0"), so global deduplication
	// would incorrectly delete later valid tool results and leave an
	// assistant(tool_calls) -> assistant sequence behind.
	final := make([]providers.Message, 0, len(sanitized))
	for i := 0; i < len(sanitized); i++ {
		msg := sanitized[i]

		if msg.Role == "assistant" && len(msg.ToolCalls) > 0 {
			expected := make(map[string]bool, len(msg.ToolCalls))
			invalidToolCallID := false
			for _, tc := range msg.ToolCalls {
				if tc.ID == "" {
					invalidToolCallID = true
					continue
				}
				expected[tc.ID] = false
			}

			block := make([]providers.Message, 0, len(expected))
			seenInBlock := make(map[string]bool, len(expected))
			j := i + 1
			for ; j < len(sanitized); j++ {
				next := sanitized[j]
				if next.Role != "tool" {
					break
				}
				if next.ToolCallID == "" {
					continue
				}
				if _, ok := expected[next.ToolCallID]; !ok {
					continue
				}
				if seenInBlock[next.ToolCallID] {
					continue
				}
				seenInBlock[next.ToolCallID] = true
				expected[next.ToolCallID] = true
				// Truncate tool results to reduce token consumption.
				// seahorse/JSONL store full content; truncation only
				// affects the API request payload.
				if toolName := resolveToolName(msg.ToolCalls, next.ToolCallID); toolName != "" {
					next.Content = truncateToolResult(toolName, next.Content)
				}
				block = append(block, next)
			}

			allFound := !invalidToolCallID
			if invalidToolCallID {
				continue
			}
			for _, found := range expected {
				if !found {
					allFound = false
					break
				}
			}

			if !allFound {
				i = j - 1
				continue
			}

			final = append(final, msg)
			final = append(final, block...)
			i = j - 1
			continue
		}

		if msg.Role == "tool" {
			continue
		}

		final = append(final, msg)
	}

	// Third pass: DeepSeek V4 thinking mode requires reasoning_content to be
	// present on ALL assistant messages. If ReasoningContentPresent was lost
	// during session JSON round-trip or seahorse bootstrap from legacy data,
	// force-set it so the downstream SerializeMessages includes the field.
	// This must happen after the tool-call validation pass above so that we
	// only patch messages that actually survive into the final output.
	for i := range final {
		if final[i].Role == "assistant" && !final[i].ReasoningContentPresent {
			final[i].ReasoningContentPresent = true
		}
	}

	return final
}

func (cb *ContextBuilder) AddToolResult(
	messages []providers.Message,
	toolCallID, toolName, result string,
) []providers.Message {
	messages = append(messages, providers.Message{
		Role:       "tool",
		Content:    result,
		ToolCallID: toolCallID,
	})
	return messages
}

func (cb *ContextBuilder) AddAssistantMessage(
	messages []providers.Message,
	content string,
	toolCalls []map[string]any,
) []providers.Message {
	msg := providers.Message{
		Role:    "assistant",
		Content: content,
	}
	// Always add assistant message, whether or not it has tool calls
	messages = append(messages, msg)
	return messages
}

func (cb *ContextBuilder) buildActiveSkillsContext(skillNames []string) string {
	if cb.skillsLoader == nil || len(skillNames) == 0 {
		return ""
	}

	var ordered []string
	seen := make(map[string]struct{}, len(skillNames))
	for _, name := range skillNames {
		canonical, ok := cb.ResolveSkillName(name)
		if !ok {
			continue
		}
		if _, exists := seen[canonical]; exists {
			continue
		}
		seen[canonical] = struct{}{}
		ordered = append(ordered, canonical)
	}
	if len(ordered) == 0 {
		return ""
	}

	content := cb.skillsLoader.LoadSkillsForContext(ordered)
	if strings.TrimSpace(content) == "" {
		return ""
	}

	return fmt.Sprintf(`# Active Skills

The following skills are active for this request. Follow them when relevant.

%s`, content)
}

func (cb *ContextBuilder) buildActiveSkillsPromptParts(skillNames []string) []PromptPart {
	skillsText := cb.buildActiveSkillsContext(skillNames)
	if strings.TrimSpace(skillsText) == "" {
		return nil
	}

	return []PromptPart{
		{
			ID:      "capability.active_skills",
			Layer:   PromptLayerCapability,
			Slot:    PromptSlotActiveSkill,
			Source:  PromptSource{ID: PromptSourceActiveSkills, Name: "skill:active"},
			Title:   "active skills",
			Content: skillsText,
			Stable:  false,
			Cache:   PromptCacheNone,
		},
	}
}

func (cb *ContextBuilder) ListSkillNames() []string {
	if cb.skillsLoader == nil {
		return nil
	}

	allSkills := cb.skillsLoader.ListSkills()
	names := make([]string, 0, len(allSkills))
	for _, skill := range allSkills {
		names = append(names, skill.Name)
	}
	return names
}

func (cb *ContextBuilder) ResolveSkillName(name string) (string, bool) {
	name = strings.TrimSpace(name)
	if name == "" || cb.skillsLoader == nil {
		return "", false
	}

	for _, skill := range cb.skillsLoader.ListSkills() {
		if strings.EqualFold(skill.Name, name) {
			return skill.Name, true
		}
	}

	return "", false
}

// GetSkillsInfo returns information about loaded skills.
func (cb *ContextBuilder) GetSkillsInfo() map[string]any {
	allSkills := cb.skillsLoader.ListSkills()
	skillNames := make([]string, 0, len(allSkills))
	for _, s := range allSkills {
		skillNames = append(skillNames, s.Name)
	}
	return map[string]any{
		"total":     len(allSkills),
		"available": len(allSkills),
		"names":     skillNames,
	}
}

// Memory returns the agent's MemoryStore for external access (e.g., reflector).
func (cb *ContextBuilder) Memory() *MemoryStore {
	return cb.memory
}

// stripMemoryMessages returns history with every injected memory message
// (recognised by the "[MEMORY_CONTEXT]" prefix) removed, plus the drop count.
// Trimming whitespace before the prefix check keeps it robust against a
// provider that re-serialises the content with leading blank lines.
func stripMemoryMessages(history []providers.Message) ([]providers.Message, int) {
	dropped := 0
	out := make([]providers.Message, 0, len(history))
	for _, msg := range history {
		if strings.HasPrefix(strings.TrimSpace(msg.Content), memoryMessageMarker) {
			dropped++
			continue
		}
		out = append(out, msg)
	}
	if dropped == 0 {
		return history, 0
	}
	return out, dropped
}

// totalContentChars reports the byte length of all message contents, used for
// the "Prompt prefix hashes" debug line.
func totalContentChars(msgs []providers.Message) int {
	n := 0
	for _, m := range msgs {
		n += len(m.Content)
	}
	return n
}
